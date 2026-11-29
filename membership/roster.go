// Package membership answers one question for placement: which instances are members
// of this deployment, and may they be believed. It defines the [Provider] port through
// which a deployment learns who is answering (a static list today; gossip or a DHT
// later, behind the same port) and the [Directory] that turns that untrusted answer
// into verified [Member]s.
//
// # Design rule: membership says who answers and grants nothing
//
// A provider reports announcements, and an announcement is only a claim. Authority
// comes from the [Roster], a record of enrolled instance ids signed by the operator's
// key and applied through an [Authority] that trusts exactly one operator id. The
// [Directory] admits an announcement only when all of these hold:
//
//   - the id and the key it presents are the same key ([identity.ID.Binds]);
//   - for an announcement that crossed a network, its signature verifies against that
//     key and is fresh;
//   - the id is enrolled in the current, unexpired roster and not revoked;
//   - the id is not claimed by two concurrent processes (a clone), see [Directory].
//
// What a member is (its role and labels) and where it is dialled come from the roster
// entry, never from the announcement, so an instance cannot describe itself into work
// meant for another. Swapping a provider therefore cannot widen the enrolled set: the
// roster is applied outside the provider and every provider's output passes through
// the same [Directory].
//
// # Revocation bound
//
// A revocation is a new roster version that lists the id under Revoked or drops its
// entry. It takes effect on a node when that node applies the roster ([Authority.Apply]),
// which a host does on a refresh interval of its choosing. The bound is explicit:
// a roster older than [DefaultMaxRosterAge] (or the age set with [WithMaxRosterAge])
// since its IssuedAt is expired and the [Directory] admits nobody, so a node that
// cannot reach fresh rosters stops placing after that age instead of trusting a stale
// enrolment indefinitely. A revoked instance is therefore refused within one refresh
// interval of the operator publishing, and never later than the roster age bound.
//
// # Networking
//
// This package opens no listener and dials nothing. Standalone (n=1) membership is a
// roster and a provider both containing only the instance itself.
package membership

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ionalpha/flynn/clock"
	"github.com/ionalpha/flynn/identity"
	"github.com/ionalpha/flynn/instance"
)

const (
	// RosterDomain is the signing domain of a [SignedRoster].
	RosterDomain = "membership/roster"

	// MaxEntries caps the enrolled members of one roster.
	MaxEntries = 4096
	// MaxLabels caps the labels on one entry.
	MaxLabels = 32
	// MaxFieldLen caps the byte length of an address, role, label key or label value.
	MaxFieldLen = 256
	// MaxRosterBytes caps the encoded size of a roster read from a file or the wire.
	MaxRosterBytes = 4 << 20

	// DefaultMaxRosterAge is how long after its IssuedAt a roster stays usable.
	DefaultMaxRosterAge = 5 * time.Minute
)

// Entry is one enrolled instance as the operator describes it. Everything here is
// operator-supplied: it is what placement selects on and where a transport dials.
type Entry struct {
	ID     identity.ID       `json:"id"`
	Addr   string            `json:"addr,omitempty"`
	Role   string            `json:"role,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

func (e Entry) clone() Entry {
	if e.Labels != nil {
		labels := make(map[string]string, len(e.Labels))
		for k, v := range e.Labels {
			labels[k] = v
		}
		e.Labels = labels
	}
	return e
}

// Roster is the operator's statement of who is enrolled. Version only increases; a
// node refuses a roster whose version is not higher than the one it holds, so an old
// roster (from before a revocation) cannot be replayed to bring a member back.
type Roster struct {
	Version  uint64        `json:"version"`
	IssuedAt time.Time     `json:"issuedAt"`
	Entries  []Entry       `json:"entries"`
	Revoked  []identity.ID `json:"revoked,omitempty"`
}

// SignedRoster is a [Roster] with the operator's signature over its exact encoded
// bytes. The bytes are kept verbatim, so verification never depends on re-encoding.
type SignedRoster struct {
	Operator identity.ID `json:"operator"`
	Payload  []byte      `json:"payload"`
	Sig      []byte      `json:"sig"`
}

// Errors returned for a roster that cannot be applied.
var (
	// ErrInvalidRoster covers a malformed, oversized or self-contradictory roster.
	ErrInvalidRoster = errors.New("membership: invalid roster")
	// ErrUntrustedRoster is a roster not signed by the operator this node trusts.
	ErrUntrustedRoster = errors.New("membership: roster not signed by the trusted operator")
	// ErrRosterRollback is a roster whose version is not newer than the one held.
	ErrRosterRollback = errors.New("membership: roster version is not newer than the one held")
)

func (r Roster) validate() error {
	if len(r.Entries) > MaxEntries || len(r.Revoked) > MaxEntries {
		return fmt.Errorf("%w: more than %d entries", ErrInvalidRoster, MaxEntries)
	}
	seen := make(map[identity.ID]struct{}, len(r.Entries))
	for _, e := range r.Entries {
		if _, err := identity.ParseID(string(e.ID)); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRoster, err)
		}
		if _, dup := seen[e.ID]; dup {
			return fmt.Errorf("%w: duplicate id %s", ErrInvalidRoster, e.ID)
		}
		seen[e.ID] = struct{}{}
		if len(e.Addr) > MaxFieldLen || len(e.Role) > MaxFieldLen || len(e.Labels) > MaxLabels {
			return fmt.Errorf("%w: entry %s exceeds a size cap", ErrInvalidRoster, e.ID)
		}
		for k, v := range e.Labels {
			if k == "" || len(k) > MaxFieldLen || len(v) > MaxFieldLen {
				return fmt.Errorf("%w: entry %s has an invalid label", ErrInvalidRoster, e.ID)
			}
		}
	}
	for _, id := range r.Revoked {
		if _, err := identity.ParseID(string(id)); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRoster, err)
		}
		if _, enrolled := seen[id]; enrolled {
			return fmt.Errorf("%w: %s is both enrolled and revoked", ErrInvalidRoster, id)
		}
	}
	return nil
}

// SignRoster signs r with the operator's key.
func SignRoster(operator *identity.Key, r Roster) (SignedRoster, error) {
	if err := r.validate(); err != nil {
		return SignedRoster{}, err
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return SignedRoster{}, err
	}
	sig, err := operator.Sign(RosterDomain, payload)
	if err != nil {
		return SignedRoster{}, err
	}
	return SignedRoster{Operator: operator.ID(), Payload: payload, Sig: sig}, nil
}

// AuthorityOption configures an [Authority].
type AuthorityOption func(*Authority)

// WithMaxRosterAge sets how long a roster stays usable after its IssuedAt. A
// non-positive age keeps the default, so an unset option never disables expiry.
func WithMaxRosterAge(d time.Duration) AuthorityOption {
	return func(a *Authority) {
		if d > 0 {
			a.maxAge = d
		}
	}
}

// Authority holds the current verified roster. It trusts exactly one operator id,
// fixed at construction, and is the only source of enrolment: nothing a provider or a
// peer sends reaches it. It is safe for concurrent use.
type Authority struct {
	operator identity.ID
	clk      clock.Clock
	maxAge   time.Duration
	noExpiry bool

	mu      sync.RWMutex
	version uint64
	issued  time.Time
	entries map[identity.ID]Entry
}

// NewAuthority returns an Authority that accepts rosters signed by operator. It holds
// no members until a roster is applied.
func NewAuthority(operator identity.ID, clk clock.Clock, opts ...AuthorityOption) (*Authority, error) {
	if _, err := identity.ParseID(string(operator)); err != nil {
		return nil, fmt.Errorf("membership: operator: %w", err)
	}
	a := &Authority{operator: operator, clk: clk, maxAge: DefaultMaxRosterAge}
	for _, o := range opts {
		o(a)
	}
	return a, nil
}

// Apply verifies s against the trusted operator and, if it is newer than the held
// roster, replaces it. A roster dated further ahead than [instance.MaxClockSkew] is
// refused: its expiry could not be trusted. Nothing changes on error.
func (a *Authority) Apply(s SignedRoster) error {
	if s.Operator != a.operator || !a.operator.Verify(RosterDomain, s.Payload, s.Sig) {
		return ErrUntrustedRoster
	}
	if len(s.Payload) > MaxRosterBytes {
		return fmt.Errorf("%w: payload exceeds %d bytes", ErrInvalidRoster, MaxRosterBytes)
	}
	var r Roster
	dec := json.NewDecoder(bytes.NewReader(s.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRoster, err)
	}
	if err := r.validate(); err != nil {
		return err
	}
	if r.IssuedAt.Sub(a.clk.Now()) > instance.MaxClockSkew {
		return fmt.Errorf("%w: issued in the future", ErrInvalidRoster)
	}
	entries := make(map[identity.ID]Entry, len(r.Entries))
	for _, e := range r.Entries {
		entries[e.ID] = e.clone()
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Version <= a.version {
		return ErrRosterRollback
	}
	a.version, a.issued, a.entries = r.Version, r.IssuedAt, entries
	return nil
}

// Version is the version of the held roster, 0 before any is applied. Peers that
// present a version older than this have not seen the latest revocations.
func (a *Authority) Version() uint64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.version
}

// Lookup returns the enrolment of id. It reports false when no roster is held, the
// roster has expired, or the id is revoked or was never enrolled. The returned entry
// is a copy.
func (a *Authority) Lookup(id identity.ID) (Entry, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.version == 0 || a.expiredLocked() {
		return Entry{}, false
	}
	e, ok := a.entries[id]
	if !ok {
		return Entry{}, false
	}
	return e.clone(), true
}

func (a *Authority) expiredLocked() bool {
	if a.noExpiry {
		return false
	}
	return a.clk.Now().Sub(a.issued) > a.maxAge
}
