package membership

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/ionalpha/flynn/clock"
	"github.com/ionalpha/flynn/identity"
	"github.com/ionalpha/flynn/instance"
	"github.com/ionalpha/flynn/resource"
)

const (
	// AnnouncementDomain is the signing domain of an [Announcement].
	AnnouncementDomain = "membership/announcement"

	// MaxAnnouncementAge is how old a network announcement may be and still count.
	MaxAnnouncementAge = 2 * time.Minute

	maxSuperseded    = 16
	maxRejections    = 256
	maxAnnouncements = 4 * MaxEntries
)

// Announcement is what a provider reports for one peer: a claim to be an instance.
// It carries nothing a placement decision may rely on until the [Directory] has
// checked it. Addr and Labels are the peer's own description of itself and are
// informational only; the [Directory] discards them in favour of the roster entry.
type Announcement struct {
	ID        identity.ID       `json:"id"`
	PublicKey ed25519.PublicKey `json:"publicKey"`
	Addr      string            `json:"addr,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	// Incarnation is random per process start and Seq increases within it. Together
	// they let a verifier tell a restart (a new incarnation, the old one gone) from a
	// clone (two incarnations alive at once).
	Incarnation string    `json:"incarnation,omitempty"`
	Seq         uint64    `json:"seq,omitempty"`
	IssuedAt    time.Time `json:"issuedAt"`
	// Sig signs the other fields under [AnnouncementDomain]. It is required of an
	// announcement that crossed a network.
	Sig []byte `json:"sig,omitempty"`

	// local marks an announcement built inside this package from host-owned
	// configuration, which needs no signature. It is unexported so a provider written
	// elsewhere cannot set it.
	local bool
}

func (a Announcement) payload() ([]byte, error) {
	a.Sig = nil
	return json.Marshal(a)
}

// SignAnnouncement fills in a's id and key from k and signs it. A provider that
// carries announcements over a network calls it on the sender's side.
func SignAnnouncement(k *identity.Key, a Announcement) (Announcement, error) {
	a.ID, a.PublicKey, a.Sig = k.ID(), k.Public(), nil
	p, err := a.payload()
	if err != nil {
		return Announcement{}, err
	}
	a.Sig, err = k.Sign(AnnouncementDomain, p)
	return a, err
}

// Provider is the discovery port: the source of announcements about who is answering.
// A static list, a gossip protocol and a DHT all satisfy it, and none of them is
// trusted: the [Directory] verifies everything a provider returns.
//
// An implementation returns a snapshot it will not mutate afterwards, honours ctx
// cancellation by returning its error, and returns an error rather than a partial
// list it cannot vouch for. membershiptest.Run checks these.
type Provider interface {
	Announcements(ctx context.Context) ([]Announcement, error)
}

// Member is an instance the [Directory] has verified: enrolled, unrevoked and
// presenting the key its id names. Role, Labels and Addr are the operator's. The
// zero Member is not verified, and the verified mark cannot be set outside this
// package, so a consumer can refuse a Member that did not come from a Directory.
type Member struct {
	ID        identity.ID
	PublicKey ed25519.PublicKey
	Addr      string
	Role      string
	Labels    map[string]string

	verified bool
}

// Verified reports whether the Member came from a [Directory].
func (m Member) Verified() bool { return m.verified }

// Reasons recorded for an announcement the [Directory] dropped.
const (
	ReasonKeyMismatch = "id does not match the presented key"
	ReasonBadSig      = "signature missing or invalid"
	ReasonStale       = "announcement outside the freshness window"
	ReasonNotEnrolled = "not enrolled in the current roster"
	ReasonDuplicate   = "id claimed by concurrent incarnations"
	ReasonQuarantined = "id quarantined after a duplicate claim"
	ReasonReplay      = "sequence number went backwards"
	ReasonMalformed   = "missing incarnation"
	ReasonOverflow    = "too many announcements in one snapshot"
)

// Rejection records one dropped announcement. ID is untrusted text from the peer.
type Rejection struct {
	ID     string
	Reason string
}

// ErrNotAdmitted is returned by [Directory.AdmitHeartbeat] for a record that does
// not belong to a currently admitted instance.
var ErrNotAdmitted = errors.New("membership: instance is not admitted")

// Directory verifies a [Provider]'s announcements against an [Authority] and returns
// the members that pass. It is safe for concurrent use.
//
// A cloned data directory or image carries the same key, so two processes then claim
// one id. They cannot be told apart by signature, but they can be told apart by
// behaviour: a restart replaces its incarnation, while a clone leaves the original
// alive, so an incarnation seen again after another has superseded it, or two
// incarnations in one snapshot, mean the id is in two places. The Directory then
// quarantines the id and admits neither claimant. The quarantine lasts until
// [Directory.Release] is called; the operator's remedy is to revoke the id and enrol a
// fresh key on the clone, since the cloned key can no longer be trusted to be unique.
type Directory struct {
	auth *Authority
	src  Provider
	clk  clock.Clock

	mu          sync.Mutex
	tracks      map[identity.ID]*track
	quarantined map[identity.ID]struct{}
	rejections  []Rejection
}

type track struct {
	cur        string
	seq        uint64
	superseded map[string]struct{}
}

// NewDirectory builds a Directory over a provider and the authority that decides who
// is enrolled.
func NewDirectory(auth *Authority, src Provider, clk clock.Clock) *Directory {
	return &Directory{
		auth: auth, src: src, clk: clk,
		tracks:      map[identity.ID]*track{},
		quarantined: map[identity.ID]struct{}{},
	}
}

// Authority returns the authority the Directory checks enrolment against.
func (d *Directory) Authority() *Authority { return d.auth }

// Members returns the verified members, ordered by id. An error from the provider
// returns no members: a source that cannot vouch for its answer admits nobody.
func (d *Directory) Members(ctx context.Context) ([]Member, error) {
	anns, err := d.src.Announcements(ctx)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rejections = d.rejections[:0]
	now := d.clk.Now()

	if len(anns) > maxAnnouncements {
		d.rejectLocked("", ReasonOverflow)
		anns = anns[:maxAnnouncements]
	}

	byID := map[identity.ID][]Announcement{}
	for _, a := range anns {
		if !d.checkLocked(a, now) {
			continue
		}
		byID[a.ID] = append(byID[a.ID], a)
	}

	var out []Member
	for id, group := range byID {
		if d.concurrentLocked(id, group) {
			for range group {
				d.rejectLocked(string(id), ReasonDuplicate)
			}
			continue
		}
		best := group[0]
		for _, a := range group[1:] {
			if a.Seq > best.Seq {
				best = a
			}
		}
		if !d.trackLocked(best) {
			continue
		}
		entry, ok := d.auth.Lookup(id)
		if !ok {
			d.rejectLocked(string(id), ReasonNotEnrolled)
			continue
		}
		out = append(out, Member{
			ID: id, PublicKey: best.PublicKey,
			Addr: entry.Addr, Role: entry.Role, Labels: entry.clone().Labels,
			verified: true,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// checkLocked runs the per-announcement checks that do not depend on other
// announcements. A failure is recorded and the announcement dropped.
func (d *Directory) checkLocked(a Announcement, now time.Time) bool {
	if !a.ID.Binds(a.PublicKey) {
		d.rejectLocked(string(a.ID), ReasonKeyMismatch)
		return false
	}
	if _, q := d.quarantined[a.ID]; q {
		d.rejectLocked(string(a.ID), ReasonQuarantined)
		return false
	}
	// Enrolment is checked before any signature work or per-id state, so an
	// unenrolled id costs a map lookup and is never remembered: spraying random ids
	// can neither burn CPU on signatures nor grow the incarnation table.
	if _, ok := d.auth.Lookup(a.ID); !ok {
		d.rejectLocked(string(a.ID), ReasonNotEnrolled)
		return false
	}
	if a.local {
		return true
	}
	payload, err := a.payload()
	if err != nil || !a.ID.Verify(AnnouncementDomain, payload, a.Sig) {
		d.rejectLocked(string(a.ID), ReasonBadSig)
		return false
	}
	if age := now.Sub(a.IssuedAt); age > MaxAnnouncementAge || -age > instance.MaxClockSkew {
		d.rejectLocked(string(a.ID), ReasonStale)
		return false
	}
	if a.Incarnation == "" {
		d.rejectLocked(string(a.ID), ReasonMalformed)
		return false
	}
	return true
}

// concurrentLocked reports, and records, that one id appears under two incarnations
// in a single snapshot.
func (d *Directory) concurrentLocked(id identity.ID, group []Announcement) bool {
	first := group[0]
	if first.local {
		return false
	}
	for _, a := range group[1:] {
		if a.Incarnation != first.Incarnation {
			d.quarantined[id] = struct{}{}
			return true
		}
	}
	return false
}

// trackLocked applies the incarnation and sequence rules across snapshots.
func (d *Directory) trackLocked(a Announcement) bool {
	if a.local {
		return true
	}
	t := d.tracks[a.ID]
	switch {
	case t == nil:
		d.tracks[a.ID] = &track{cur: a.Incarnation, seq: a.Seq, superseded: map[string]struct{}{}}
	case t.cur == a.Incarnation:
		if a.Seq < t.seq {
			d.rejectLocked(string(a.ID), ReasonReplay)
			return false
		}
		t.seq = a.Seq
	default:
		if _, old := t.superseded[a.Incarnation]; old {
			d.quarantined[a.ID] = struct{}{}
			d.rejectLocked(string(a.ID), ReasonDuplicate)
			return false
		}
		if len(t.superseded) >= maxSuperseded {
			// The oldest history is forgotten rather than refusing restarts; a clone of
			// a long-gone incarnation is then caught by the snapshot rule instead.
			t.superseded = map[string]struct{}{}
		}
		t.superseded[t.cur] = struct{}{}
		t.cur, t.seq = a.Incarnation, a.Seq
	}
	return true
}

func (d *Directory) rejectLocked(id, reason string) {
	if len(d.rejections) < maxRejections {
		d.rejections = append(d.rejections, Rejection{ID: id, Reason: reason})
	}
}

// Rejections returns why announcements were dropped by the latest [Directory.Members]
// call, bounded to a fixed number. It is for audit and diagnosis, not for decisions.
func (d *Directory) Rejections() []Rejection {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Rejection(nil), d.rejections...)
}

// Quarantined lists the ids held out after a duplicate claim.
func (d *Directory) Quarantined() []identity.ID {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]identity.ID, 0, len(d.quarantined))
	for id := range d.quarantined {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Release lifts the quarantine on id. It is the operator's explicit act, taken after
// the clone has been dealt with; nothing a peer sends can call it.
func (d *Directory) Release(id identity.ID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.quarantined, id)
	delete(d.tracks, id)
}

// AdmitHeartbeat is the admission rule for an Instance record write: it returns
// [ErrNotAdmitted] unless rec is an Instance named by an id that is enrolled in the
// current roster and not quarantined. A host installs it on the store that holds
// Instance records, so a revoked instance's heartbeat stops landing within the
// revocation bound described in the package documentation, and its record then goes
// stale and reads unreachable.
//
// The check is on the record's name only. That the writer is the holder of that id's
// key is the store's authentication, which this package does not provide.
func (d *Directory) AdmitHeartbeat(rec resource.Resource) error {
	if rec.Kind != instance.Kind {
		return ErrNotAdmitted
	}
	id := identity.ID(rec.Name)
	if _, err := identity.ParseID(rec.Name); err != nil {
		return ErrNotAdmitted
	}
	d.mu.Lock()
	_, q := d.quarantined[id]
	d.mu.Unlock()
	if q {
		return ErrNotAdmitted
	}
	if _, ok := d.auth.Lookup(id); !ok {
		return ErrNotAdmitted
	}
	return nil
}
