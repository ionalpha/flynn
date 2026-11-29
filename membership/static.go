package membership

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ionalpha/flynn/clock"
	"github.com/ionalpha/flynn/identity"
)

// Static is the zero-config [Provider]: a fixed list of instance ids. It does no
// networking. Role, labels and addresses are not here; they come from the roster, so
// the list says who is expected to answer and nothing about what they may do. Because
// the ids are self-certifying, the key each announces is derived from the id itself.
type Static struct {
	anns []Announcement
}

// NewStatic builds a Static provider for ids. An id that is not canonical is an error.
func NewStatic(ids ...identity.ID) (*Static, error) {
	s := &Static{}
	for _, id := range ids {
		a, err := localAnnouncement(id)
		if err != nil {
			return nil, err
		}
		s.anns = append(s.anns, a)
	}
	return s, nil
}

func localAnnouncement(id identity.ID) (Announcement, error) {
	pub, err := id.PublicKey()
	if err != nil {
		return Announcement{}, err
	}
	return Announcement{ID: id, PublicKey: pub, local: true}, nil
}

// Announcements returns the configured ids, honouring cancellation.
func (s *Static) Announcements(ctx context.Context) ([]Announcement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]Announcement(nil), s.anns...), nil
}

// maxMemberFileBytes caps a host-owned membership or roster file.
const maxMemberFileBytes = MaxRosterBytes

// ErrUntrustedFile is returned for a host-owned file that fails the owner, mode or
// type check, or that is too large. Its contents are not read.
var ErrUntrustedFile = errors.New("membership: file is not trustworthy")

// StaticFile is a [Provider] over a host-owned file of instance ids, one per line,
// with `#` comments. It reads the file on every call, so an edit takes effect on the
// next call and a file that has become untrustworthy stops being believed at once.
//
// The file must be a regular file owned by the current user and writable by no one
// else; see [identity.CheckOwnedFile]. A violation is an error, not an empty list.
// Swapping this provider for another cannot widen who is a member: it supplies ids,
// and the [Authority] still decides which of them are enrolled.
type StaticFile struct {
	path string
}

// NewStaticFile returns a provider that reads path.
func NewStaticFile(path string) *StaticFile { return &StaticFile{path: path} }

// Announcements reads and checks the file.
func (f *StaticFile) Announcements(ctx context.Context) ([]Announcement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := readHostFile(f.path)
	if err != nil {
		return nil, err
	}
	var out []Announcement
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(out) == MaxEntries {
			return nil, fmt.Errorf("membership: %s lists more than %d members", f.path, MaxEntries)
		}
		a, err := localAnnouncement(identity.ID(line))
		if err != nil {
			return nil, fmt.Errorf("membership: %s: %w", f.path, err)
		}
		out = append(out, a)
	}
	return out, sc.Err()
}

// LoadRosterFile reads a [SignedRoster] from a host-owned JSON file under the same
// checks as [StaticFile]. The signature is still verified by [Authority.Apply]; the
// file checks stop a world-writable path from being swapped for a replay or a
// truncation.
func LoadRosterFile(path string) (SignedRoster, error) {
	data, err := readHostFile(path)
	if err != nil {
		return SignedRoster{}, err
	}
	var s SignedRoster
	if err := json.Unmarshal(data, &s); err != nil {
		return SignedRoster{}, fmt.Errorf("%w: %w", ErrInvalidRoster, err)
	}
	return s, nil
}

func readHostFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := identity.CheckOwnedFile(path, info, 0o022); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUntrustedFile, err)
	}
	if info.Size() > maxMemberFileBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUntrustedFile, path, maxMemberFileBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Read one byte past the cap so a file that grew after the stat is still caught.
	data, err := io.ReadAll(io.LimitReader(f, maxMemberFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMemberFileBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUntrustedFile, path, maxMemberFileBytes)
	}
	return data, nil
}

// Standalone returns the n=1 membership: a [Directory] whose only member is self. The
// instance is its own operator, its roster enrols only itself, and the provider is a
// fixed list of one, so there is nothing to listen on or dial and no other instance
// can be admitted. The roster has no expiry, because no remote party's authority is
// being aged out.
func Standalone(self *identity.Key, clk clock.Clock) (*Directory, error) {
	auth, err := NewAuthority(self.ID(), clk)
	if err != nil {
		return nil, err
	}
	auth.noExpiry = true
	signed, err := SignRoster(self, Roster{
		Version:  1,
		IssuedAt: clk.Now(),
		Entries:  []Entry{{ID: self.ID(), Role: "standalone"}},
	})
	if err != nil {
		return nil, err
	}
	if err := auth.Apply(signed); err != nil {
		return nil, err
	}
	src, err := NewStatic(self.ID())
	if err != nil {
		return nil, err
	}
	return NewDirectory(auth, src, clk), nil
}
