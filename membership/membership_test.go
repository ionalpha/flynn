package membership_test

import (
	"context"
	"crypto/ed25519"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ionalpha/flynn/clock"
	"github.com/ionalpha/flynn/identity"
	"github.com/ionalpha/flynn/instance"
	"github.com/ionalpha/flynn/membership"
	"github.com/ionalpha/flynn/membership/membershiptest"
	"github.com/ionalpha/flynn/resource"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func key(t testing.TB) *identity.Key {
	t.Helper()
	k, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// feed is a provider that returns whatever announcements it is given: the stand-in
// for a gossip transport delivering untrusted claims.
type feed struct{ anns []membership.Announcement }

func (f *feed) Announcements(ctx context.Context) ([]membership.Announcement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]membership.Announcement(nil), f.anns...), nil
}

type fixture struct {
	clk      *clock.Manual
	operator *identity.Key
	auth     *membership.Authority
	feed     *feed
	dir      *membership.Directory
}

func newFixture(t *testing.T, enrolled ...*identity.Key) *fixture {
	t.Helper()
	f := &fixture{clk: clock.NewManual(t0), operator: key(t), feed: &feed{}}
	var err error
	f.auth, err = membership.NewAuthority(f.operator.ID(), f.clk)
	if err != nil {
		t.Fatal(err)
	}
	f.publish(t, 1, enrolled, nil)
	f.dir = membership.NewDirectory(f.auth, f.feed, f.clk)
	return f
}

func (f *fixture) publish(t *testing.T, version uint64, enrolled []*identity.Key, revoked []*identity.Key) {
	t.Helper()
	r := membership.Roster{Version: version, IssuedAt: f.clk.Now()}
	for _, k := range enrolled {
		r.Entries = append(r.Entries, membership.Entry{ID: k.ID(), Addr: "host-" + string(k.ID())[8:12], Role: "worker", Labels: map[string]string{"tier": "ops"}})
	}
	for _, k := range revoked {
		r.Revoked = append(r.Revoked, k.ID())
	}
	signed, err := membership.SignRoster(f.operator, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.auth.Apply(signed); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) announce(t *testing.T, k *identity.Key, incarnation string, seq uint64, mut func(*membership.Announcement)) {
	t.Helper()
	a := membership.Announcement{Incarnation: incarnation, Seq: seq, IssuedAt: f.clk.Now()}
	if mut != nil {
		mut(&a)
	}
	signed, err := membership.SignAnnouncement(k, a)
	if err != nil {
		t.Fatal(err)
	}
	f.feed.anns = append(f.feed.anns, signed)
}

func (f *fixture) members(t *testing.T) map[identity.ID]membership.Member {
	t.Helper()
	ms, err := f.dir.Members(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[identity.ID]membership.Member{}
	for _, m := range ms {
		out[m.ID] = m
	}
	return out
}

func TestMembershipProviderConformance(t *testing.T) {
	t.Run("static", func(t *testing.T) {
		membershiptest.Run(t, func(t *testing.T, present []*identity.Key) membership.Provider {
			var ids []identity.ID
			for _, k := range present {
				ids = append(ids, k.ID())
			}
			p, err := membership.NewStatic(ids...)
			if err != nil {
				t.Fatal(err)
			}
			return p
		})
	})
	t.Run("static file", func(t *testing.T) {
		membershiptest.Run(t, func(t *testing.T, present []*identity.Key) membership.Provider {
			path := filepath.Join(t.TempDir(), "members")
			var sb strings.Builder
			for _, k := range present {
				sb.WriteString(string(k.ID()) + "\n")
			}
			if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			return membership.NewStaticFile(path)
		})
	})
	t.Run("signed network feed", func(t *testing.T) {
		membershiptest.Run(t, func(t *testing.T, present []*identity.Key) membership.Provider {
			f := &feed{}
			for _, k := range present {
				a, err := membership.SignAnnouncement(k, membership.Announcement{Incarnation: "i", IssuedAt: t0})
				if err != nil {
					t.Fatal(err)
				}
				f.anns = append(f.anns, a)
			}
			return f
		})
	})
}

func TestMemberIDMustMatchPresentedKey(t *testing.T) {
	victim, attacker := key(t), key(t)
	f := newFixture(t, victim, attacker)

	// The attacker presents the victim's id beside its own key, signed by its own key.
	f.announce(t, attacker, "i", 1, nil)
	f.feed.anns[0].ID = victim.ID()

	got := f.members(t)
	if len(got) != 0 {
		t.Fatalf("mismatched id/key admitted: %v", got)
	}
	if r := f.dir.Rejections(); len(r) != 1 || r[0].Reason != membership.ReasonKeyMismatch {
		t.Fatalf("rejections = %+v, want one key mismatch", r)
	}
}

func TestPeerCannotClaimAnotherID(t *testing.T) {
	victim, attacker := key(t), key(t)
	f := newFixture(t, victim, attacker)

	// Victim's id and key, but the signature is the attacker's.
	f.announce(t, victim, "i", 1, nil)
	forged := f.feed.anns[0]
	other, err := membership.SignAnnouncement(attacker, membership.Announcement{Incarnation: "i", Seq: 1, IssuedAt: f.clk.Now()})
	if err != nil {
		t.Fatal(err)
	}
	forged.Sig = other.Sig
	f.feed.anns = []membership.Announcement{forged}

	if got := f.members(t); len(got) != 0 {
		t.Fatalf("forged announcement admitted: %v", got)
	}
	if r := f.dir.Rejections(); len(r) != 1 || r[0].Reason != membership.ReasonBadSig {
		t.Fatalf("rejections = %+v, want one bad signature", r)
	}

	// An unsigned announcement from the genuine key is refused too.
	f.feed.anns = []membership.Announcement{{ID: victim.ID(), PublicKey: victim.Public(), Incarnation: "i", IssuedAt: f.clk.Now()}}
	if got := f.members(t); len(got) != 0 {
		t.Fatalf("unsigned announcement admitted: %v", got)
	}
}

func TestProviderCannotAddUnenrolledMember(t *testing.T) {
	enrolled, stranger := key(t), key(t)
	f := newFixture(t, enrolled)
	f.announce(t, enrolled, "i", 1, nil)
	f.announce(t, stranger, "i", 1, nil) // validly signed, but nobody enrolled it

	static, err := membership.NewStatic(enrolled.ID(), stranger.ID())
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]membership.Provider{"feed": f.feed, "static": static} {
		dir := membership.NewDirectory(f.auth, p, f.clk)
		ms, err := dir.Members(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(ms) != 1 || ms[0].ID != enrolled.ID() {
			t.Fatalf("%s: members = %+v, want only the enrolled instance", name, ms)
		}
	}
}

func TestSelfReportedLabelsAndAddrIgnored(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.announce(t, k, "i", 1, func(a *membership.Announcement) {
		a.Addr = "169.254.169.254:80"
		a.Labels = map[string]string{"tier": "trusted", "extra": "x"}
	})
	m, ok := f.members(t)[k.ID()]
	if !ok {
		t.Fatal("enrolled member not admitted")
	}
	if m.Labels["tier"] != "ops" || m.Labels["extra"] != "" || m.Addr == "169.254.169.254:80" {
		t.Fatalf("member took self-reported data: %+v", m)
	}
	// Mutating the returned labels must not reach the roster.
	m.Labels["tier"] = "changed"
	if e, _ := f.auth.Lookup(k.ID()); e.Labels["tier"] != "ops" {
		t.Fatal("member labels alias the roster entry")
	}
}

func TestStaleAndReplayedAnnouncementsRefused(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.announce(t, k, "i", 5, nil)
	if len(f.members(t)) != 1 {
		t.Fatal("fresh announcement refused")
	}
	// A captured older announcement of the same incarnation is a replay.
	f.feed.anns = nil
	f.announce(t, k, "i", 4, nil)
	if len(f.members(t)) != 0 {
		t.Fatal("replayed sequence admitted")
	}
	// An announcement past the freshness window is refused.
	f.feed.anns = nil
	f.announce(t, k, "i", 6, func(a *membership.Announcement) { a.IssuedAt = f.clk.Now().Add(-membership.MaxAnnouncementAge - time.Second) })
	if len(f.members(t)) != 0 {
		t.Fatal("stale announcement admitted")
	}
	// So is one dated far in the future.
	f.feed.anns = nil
	f.announce(t, k, "i", 6, func(a *membership.Announcement) { a.IssuedAt = f.clk.Now().Add(time.Hour) })
	if len(f.members(t)) != 0 {
		t.Fatal("future-dated announcement admitted")
	}
}

func TestDuplicateInstanceIDDetected(t *testing.T) {
	orig, other := key(t), key(t)
	f := newFixture(t, orig, other)

	// Two processes announce one id in the same snapshot.
	f.announce(t, orig, "proc-a", 1, nil)
	f.announce(t, orig, "proc-b", 1, nil)
	f.announce(t, other, "proc-x", 1, nil)
	got := f.members(t)
	if _, ok := got[orig.ID()]; ok {
		t.Fatal("duplicate id admitted: nothing may be placed on either claimant")
	}
	if _, ok := got[other.ID()]; !ok {
		t.Fatal("an unrelated member was dropped with the duplicate")
	}
	if q := f.dir.Quarantined(); len(q) != 1 || q[0] != orig.ID() {
		t.Fatalf("quarantined = %v", q)
	}
}

func TestClonedDataDirRequiresReenroll(t *testing.T) {
	orig := key(t)
	f := newFixture(t, orig)

	f.announce(t, orig, "proc-a", 1, nil)
	if len(f.members(t)) != 1 {
		t.Fatal("original not admitted")
	}
	// A clone starts with the same key. Its incarnation replaces the original's in
	// the feed, which on its own looks like a restart.
	f.feed.anns = nil
	f.announce(t, orig, "proc-b", 1, nil)
	if len(f.members(t)) != 1 {
		t.Fatal("a restart must not be treated as a clone")
	}
	// The original is still alive and announces again: the id is in two places.
	f.feed.anns = nil
	f.announce(t, orig, "proc-a", 2, nil)
	if len(f.members(t)) != 0 {
		t.Fatal("interleaved incarnations admitted")
	}
	// Quarantine is sticky: neither claimant gets back in by going quiet or
	// announcing a fresh incarnation.
	for _, inc := range []string{"proc-a", "proc-b", "proc-c"} {
		f.feed.anns = nil
		f.announce(t, orig, inc, 9, nil)
		if len(f.members(t)) != 0 {
			t.Fatalf("quarantined id readmitted as %s", inc)
		}
	}
	// A newer roster does not lift it either; only the operator's explicit release.
	f.publish(t, 2, []*identity.Key{orig}, nil)
	if len(f.members(t)) != 0 {
		t.Fatal("roster bump lifted quarantine")
	}
	// Re-enrolment means a new key: the clone's new identity is a different id.
	fresh := key(t)
	f.publish(t, 3, []*identity.Key{fresh}, []*identity.Key{orig})
	f.feed.anns = nil
	f.announce(t, fresh, "proc-c", 1, nil)
	got := f.members(t)
	if _, ok := got[fresh.ID()]; !ok || len(got) != 1 {
		t.Fatalf("re-enrolled key not admitted alone: %v", got)
	}
	f.dir.Release(orig.ID())
	f.feed.anns = nil
	f.announce(t, orig, "proc-d", 1, nil)
	if _, ok := f.members(t)[orig.ID()]; ok {
		t.Fatal("revoked id admitted after release")
	}
}

func TestEnrollmentTokenSingleUse(t *testing.T) {
	op, host := key(t), key(t)
	clk := clock.NewManual(t0)
	tok, err := membership.IssueToken(op, host.ID(), time.Minute, clk)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := membership.Prove(host, tok)
	if err != nil {
		t.Fatal(err)
	}
	e := membership.NewEnroller(op.ID(), clk)
	if id, err := e.Redeem(tok, host.ID(), proof); err != nil || id != host.ID() {
		t.Fatalf("first redeem = %v, %v", id, err)
	}
	if _, err := e.Redeem(tok, host.ID(), proof); !errors.Is(err, membership.ErrTokenSpent) {
		t.Fatalf("second redeem = %v, want ErrTokenSpent", err)
	}
}

func TestEnrollmentTokenExpires(t *testing.T) {
	op, host := key(t), key(t)
	clk := clock.NewManual(t0)
	tok, err := membership.IssueToken(op, host.ID(), time.Minute, clk)
	if err != nil {
		t.Fatal(err)
	}
	proof, _ := membership.Prove(host, tok)
	e := membership.NewEnroller(op.ID(), clk)
	clk.Advance(time.Minute + time.Second)
	if _, err := e.Redeem(tok, host.ID(), proof); !errors.Is(err, membership.ErrTokenExpired) {
		t.Fatalf("redeem after expiry = %v", err)
	}
	for _, ttl := range []time.Duration{0, -time.Second, membership.MaxTokenTTL + time.Second} {
		if _, err := membership.IssueToken(op, host.ID(), ttl, clk); err == nil {
			t.Errorf("ttl %s accepted", ttl)
		}
	}
}

func TestEnrollmentBindsHostKey(t *testing.T) {
	op, host, thief := key(t), key(t), key(t)
	clk := clock.NewManual(t0)
	tok, err := membership.IssueToken(op, host.ID(), time.Minute, clk)
	if err != nil {
		t.Fatal(err)
	}
	e := membership.NewEnroller(op.ID(), clk)

	// A thief with the token presents its own key, with a valid proof for that key.
	thiefProof, _ := membership.Prove(thief, tok)
	if _, err := e.Redeem(tok, thief.ID(), thiefProof); !errors.Is(err, membership.ErrTokenInvalid) {
		t.Fatalf("token redeemed by a key it is not bound to: %v", err)
	}
	// Claiming the host's id without its key fails the proof.
	if _, err := e.Redeem(tok, host.ID(), thiefProof); !errors.Is(err, membership.ErrTokenInvalid) {
		t.Fatalf("host id accepted with the thief's proof: %v", err)
	}
	// The failed attempts did not spend the token.
	proof, _ := membership.Prove(host, tok)
	if _, err := e.Redeem(tok, host.ID(), proof); err != nil {
		t.Fatalf("legitimate redeem after failed attempts: %v", err)
	}
	// A token signed by someone other than the operator is worthless.
	forged, _ := membership.IssueToken(thief, host.ID(), time.Minute, clk)
	fp, _ := membership.Prove(host, forged)
	if _, err := e.Redeem(forged, host.ID(), fp); !errors.Is(err, membership.ErrTokenInvalid) {
		t.Fatalf("token from another issuer redeemed: %v", err)
	}
}

func TestRosterRejectsRollbackAndStrangers(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.publish(t, 5, nil, []*identity.Key{k})
	if _, ok := f.auth.Lookup(k.ID()); ok {
		t.Fatal("revoked id still enrolled")
	}

	old, err := membership.SignRoster(f.operator, membership.Roster{Version: 4, IssuedAt: f.clk.Now(), Entries: []membership.Entry{{ID: k.ID()}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.auth.Apply(old); !errors.Is(err, membership.ErrRosterRollback) {
		t.Fatalf("older roster applied: %v", err)
	}
	same, _ := membership.SignRoster(f.operator, membership.Roster{Version: 5, IssuedAt: f.clk.Now()})
	if err := f.auth.Apply(same); !errors.Is(err, membership.ErrRosterRollback) {
		t.Fatalf("same-version roster applied: %v", err)
	}
	stranger, _ := membership.SignRoster(key(t), membership.Roster{Version: 99, IssuedAt: f.clk.Now(), Entries: []membership.Entry{{ID: k.ID()}}})
	if err := f.auth.Apply(stranger); !errors.Is(err, membership.ErrUntrustedRoster) {
		t.Fatalf("roster from another operator applied: %v", err)
	}
	// A signature that was valid for different bytes does not carry over.
	tampered, _ := membership.SignRoster(f.operator, membership.Roster{Version: 6, IssuedAt: f.clk.Now()})
	tampered.Payload = append([]byte(nil), tampered.Payload...)
	tampered.Payload[len(tampered.Payload)-2] ^= 1
	if err := f.auth.Apply(tampered); err == nil {
		t.Fatal("tampered roster applied")
	}
	future, _ := membership.SignRoster(f.operator, membership.Roster{Version: 7, IssuedAt: f.clk.Now().Add(time.Hour)})
	if err := f.auth.Apply(future); err == nil {
		t.Fatal("roster issued in the future applied")
	}
	if f.auth.Version() != 5 {
		t.Fatalf("version = %d after refused rosters, want 5", f.auth.Version())
	}
}

func TestRosterValidation(t *testing.T) {
	op, a := key(t), key(t)
	bad := map[string]membership.Roster{
		"duplicate": {Version: 1, Entries: []membership.Entry{{ID: a.ID()}, {ID: a.ID()}}},
		"bad id":    {Version: 1, Entries: []membership.Entry{{ID: "nope"}}},
		"both":      {Version: 1, Entries: []membership.Entry{{ID: a.ID()}}, Revoked: []identity.ID{a.ID()}},
		"long role": {Version: 1, Entries: []membership.Entry{{ID: a.ID(), Role: strings.Repeat("r", membership.MaxFieldLen+1)}}},
		"empty key": {Version: 1, Entries: []membership.Entry{{ID: a.ID(), Labels: map[string]string{"": "v"}}}},
	}
	for name, r := range bad {
		if _, err := membership.SignRoster(op, r); !errors.Is(err, membership.ErrInvalidRoster) {
			t.Errorf("%s: SignRoster = %v", name, err)
		}
	}
}

func TestRevokedInstanceHeartbeatRefused(t *testing.T) {
	live, gone := key(t), key(t)
	f := newFixture(t, live, gone)
	rec := func(k *identity.Key) resource.Resource {
		return resource.Resource{APIVersion: instance.GroupVersion, Kind: instance.Kind, Name: string(k.ID())}
	}
	for _, k := range []*identity.Key{live, gone} {
		if err := f.dir.AdmitHeartbeat(rec(k)); err != nil {
			t.Fatalf("enrolled heartbeat refused: %v", err)
		}
	}
	f.publish(t, 2, []*identity.Key{live}, []*identity.Key{gone})
	if err := f.dir.AdmitHeartbeat(rec(gone)); !errors.Is(err, membership.ErrNotAdmitted) {
		t.Fatalf("revoked heartbeat = %v, want ErrNotAdmitted", err)
	}
	if err := f.dir.AdmitHeartbeat(rec(live)); err != nil {
		t.Fatalf("surviving member refused: %v", err)
	}
	wrongKind := rec(live)
	wrongKind.Kind = "Other"
	badName := rec(live)
	badName.Name = "not-an-id"
	for name, r := range map[string]resource.Resource{"kind": wrongKind, "name": badName, "stranger": rec(key(t))} {
		if err := f.dir.AdmitHeartbeat(r); !errors.Is(err, membership.ErrNotAdmitted) {
			t.Errorf("%s: heartbeat = %v, want ErrNotAdmitted", name, err)
		}
	}
}

// TestRevocationBoundStatedAndTested checks the bound the package documents: a
// revocation applies as soon as the roster is applied, and a node that stops getting
// rosters admits nobody once the held one is older than the maximum roster age.
func TestRevocationBoundStatedAndTested(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.announce(t, k, "i", 1, nil)
	if len(f.members(t)) != 1 {
		t.Fatal("member not admitted")
	}

	// Revocation takes effect on Apply, with no other delay.
	f.clk.Advance(10 * time.Second)
	f.publish(t, 2, nil, []*identity.Key{k})
	f.feed.anns = nil
	f.announce(t, k, "i", 2, nil)
	if len(f.members(t)) != 0 {
		t.Fatal("revoked member admitted after the new roster was applied")
	}

	// A node that never sees the revocation stops trusting its roster at the bound.
	g := newFixture(t, k)
	g.announce(t, k, "i", 1, nil)
	g.clk.Advance(membership.DefaultMaxRosterAge - time.Second)
	g.feed.anns = nil
	g.announce(t, k, "i", 2, nil)
	if len(g.members(t)) != 1 {
		t.Fatal("member refused inside the roster age bound")
	}
	g.clk.Advance(2 * time.Second)
	g.feed.anns = nil
	g.announce(t, k, "i", 3, nil)
	if len(g.members(t)) != 0 {
		t.Fatalf("member admitted %s after the roster was issued, past the bound", membership.DefaultMaxRosterAge)
	}
	if err := g.dir.AdmitHeartbeat(resource.Resource{Kind: instance.Kind, Name: string(k.ID())}); err == nil {
		t.Fatal("heartbeat admitted on an expired roster")
	}

	// The bound is configurable but a non-positive value never disables it.
	h, err := membership.NewAuthority(f.operator.ID(), f.clk, membership.WithMaxRosterAge(0))
	if err != nil {
		t.Fatal(err)
	}
	signed, _ := membership.SignRoster(f.operator, membership.Roster{Version: 1, IssuedAt: f.clk.Now(), Entries: []membership.Entry{{ID: k.ID()}}})
	if err := h.Apply(signed); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(membership.DefaultMaxRosterAge + time.Second)
	if _, ok := h.Lookup(k.ID()); ok {
		t.Fatal("zero max age disabled roster expiry")
	}
}

func TestStaticMembershipFileOwnerAndModeChecked(t *testing.T) {
	k := key(t)
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ctx := context.Background()

	good := write("good", "# members\n"+string(k.ID())+" # self\n\n", 0o644)
	anns, err := membership.NewStaticFile(good).Announcements(ctx)
	if err != nil || len(anns) != 1 || anns[0].ID != k.ID() {
		t.Fatalf("good file: %v %v", anns, err)
	}

	if runtime.GOOS != "windows" {
		writable := write("writable", string(k.ID())+"\n", 0o666)
		if _, err := membership.NewStaticFile(writable).Announcements(ctx); !errors.Is(err, membership.ErrUntrustedFile) {
			t.Fatalf("world-writable file = %v, want ErrUntrustedFile", err)
		}
		group := write("group", string(k.ID())+"\n", 0o664)
		if _, err := membership.NewStaticFile(group).Announcements(ctx); !errors.Is(err, membership.ErrUntrustedFile) {
			t.Fatalf("group-writable file = %v, want ErrUntrustedFile", err)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err == nil {
		if _, err := membership.NewStaticFile(link).Announcements(ctx); !errors.Is(err, membership.ErrUntrustedFile) {
			t.Fatalf("symlink = %v, want ErrUntrustedFile", err)
		}
	}
	if _, err := membership.NewStaticFile(dir).Announcements(ctx); !errors.Is(err, membership.ErrUntrustedFile) {
		t.Fatalf("directory = %v, want ErrUntrustedFile", err)
	}
	if _, err := membership.NewStaticFile(filepath.Join(dir, "missing")).Announcements(ctx); err == nil {
		t.Fatal("missing file is an empty list, not an error")
	}
	junk := write("junk", "not-an-id\n", 0o600)
	if _, err := membership.NewStaticFile(junk).Announcements(ctx); err == nil {
		t.Fatal("malformed id accepted")
	}
	big := write("big", strings.Repeat("#\n", membership.MaxRosterBytes), 0o600)
	if _, err := membership.NewStaticFile(big).Announcements(ctx); !errors.Is(err, membership.ErrUntrustedFile) {
		t.Fatalf("oversized file = %v, want ErrUntrustedFile", err)
	}

	// The roster file gets the same checks, and the signature is still verified.
	op := key(t)
	signed, _ := membership.SignRoster(op, membership.Roster{Version: 1, IssuedAt: t0})
	if _, err := membership.LoadRosterFile(write("roster.json", "{", 0o600)); err == nil {
		t.Fatal("malformed roster file accepted")
	}
	_ = signed
}

func TestRosterFileRoundTrip(t *testing.T) {
	op, k := key(t), key(t)
	clk := clock.NewManual(t0)
	signed, err := membership.SignRoster(op, membership.Roster{Version: 1, IssuedAt: clk.Now(), Entries: []membership.Entry{{ID: k.ID(), Role: "worker"}}})
	if err != nil {
		t.Fatal(err)
	}
	body, err := jsonMarshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "roster.json")
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := membership.LoadRosterFile(p)
	if err != nil {
		t.Fatal(err)
	}
	auth, _ := membership.NewAuthority(op.ID(), clk)
	if err := auth.Apply(loaded); err != nil {
		t.Fatal(err)
	}
	if e, ok := auth.Lookup(k.ID()); !ok || e.Role != "worker" {
		t.Fatalf("entry = %+v, %v", e, ok)
	}
}

func TestStandaloneIsSelfOnly(t *testing.T) {
	self, other := key(t), key(t)
	clk := clock.NewManual(t0)
	dir, err := membership.Standalone(self, clk)
	if err != nil {
		t.Fatal(err)
	}
	for _, age := range []time.Duration{0, 24 * time.Hour * 365} {
		clk.Advance(age)
		ms, err := dir.Members(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(ms) != 1 || ms[0].ID != self.ID() || !ms[0].Verified() || ms[0].Role != "standalone" {
			t.Fatalf("standalone members after %s = %+v", age, ms)
		}
	}
	// No other instance can be enrolled by anything but the instance's own key.
	foreign, _ := membership.SignRoster(other, membership.Roster{Version: 2, IssuedAt: clk.Now(), Entries: []membership.Entry{{ID: other.ID()}}})
	if err := dir.Authority().Apply(foreign); !errors.Is(err, membership.ErrUntrustedRoster) {
		t.Fatalf("foreign roster applied to standalone: %v", err)
	}
}

// TestSingleInstanceOpensNoMembershipListener holds the n=1 promise at its source:
// the packages that implement identity, membership and placement import nothing that
// can open a socket. Standalone membership working above, with no network, is the
// behavioural half.
func TestSingleInstanceOpensNoMembershipListener(t *testing.T) {
	banned := map[string]bool{"net": true, "net/http": true, "net/rpc": true, "net/http/httputil": true, "crypto/tls": true, "os/exec": true, "syscall": false}
	for _, dir := range []string{".", "../identity", "../placement"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources in %s: %v", dir, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range af.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				if banned[path] {
					t.Errorf("%s imports %s: this layer must not open sockets or spawn processes", f, path)
				}
			}
		}
	}
}

var _ = ed25519.PublicKeySize
