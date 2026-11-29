// Package membershiptest is the conformance suite for [membership.Provider]. A new
// provider (gossip, DHT, a registry client) passes it in its own tests with one call
// to [Run]; the suite checks the properties the [membership.Directory] and placement
// rely on, so a provider swap cannot change what the core guarantees.
package membershiptest

import (
	"context"
	"testing"
	"time"

	"github.com/ionalpha/flynn/clock"
	"github.com/ionalpha/flynn/identity"
	"github.com/ionalpha/flynn/membership"
)

// Factory builds a provider that announces exactly the given keys' instances, as the
// provider's own transport would deliver them. A provider that must sign what it
// announces uses the keys to do so.
type Factory func(t *testing.T, present []*identity.Key) membership.Provider

func key(t *testing.T) *identity.Key {
	t.Helper()
	k, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Run executes the conformance suite against providers built by newProvider.
func Run(t *testing.T, newProvider Factory) {
	t.Helper()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	setup := func(t *testing.T) (dir *membership.Directory, enrolled []*identity.Key, stranger *identity.Key, p membership.Provider) {
		operator := key(t)
		a, b, c := key(t), key(t), key(t)
		clk := clock.NewManual(start)
		auth, err := membership.NewAuthority(operator.ID(), clk)
		if err != nil {
			t.Fatal(err)
		}
		signed, err := membership.SignRoster(operator, membership.Roster{
			Version: 1, IssuedAt: clk.Now(),
			Entries: []membership.Entry{{ID: a.ID(), Role: "worker"}, {ID: b.ID(), Role: "worker"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := auth.Apply(signed); err != nil {
			t.Fatal(err)
		}
		p = newProvider(t, []*identity.Key{a, b, c})
		return membership.NewDirectory(auth, p, clk), []*identity.Key{a, b}, c, p
	}

	t.Run("only enrolled instances become members", func(t *testing.T) {
		dir, enrolled, stranger, _ := setup(t)
		got, err := dir.Members(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := map[identity.ID]bool{enrolled[0].ID(): true, enrolled[1].ID(): true}
		if len(got) != len(want) {
			t.Fatalf("members = %d, want %d", len(got), len(want))
		}
		for _, m := range got {
			if m.ID == stranger.ID() || !want[m.ID] {
				t.Fatalf("unenrolled instance %s admitted", m.ID)
			}
			if !m.Verified() || m.Role != "worker" {
				t.Fatalf("member %s: verified=%v role=%q", m.ID, m.Verified(), m.Role)
			}
		}
	})

	t.Run("snapshots are stable and independent", func(t *testing.T) {
		_, _, _, p := setup(t)
		first, err := p.Announcements(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		n := len(first)
		for i := range first {
			first[i].ID = "mutated"
			first[i].PublicKey = nil
		}
		second, err := p.Announcements(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(second) != n {
			t.Fatalf("second snapshot has %d announcements, first had %d", len(second), n)
		}
		for _, a := range second {
			if a.ID == "mutated" || a.PublicKey == nil {
				t.Fatal("mutating a returned snapshot changed the provider's state")
			}
		}
	})

	t.Run("cancelled context is an error, not an empty list", func(t *testing.T) {
		_, _, _, p := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if anns, err := p.Announcements(ctx); err == nil {
			t.Fatalf("cancelled context returned %d announcements and no error", len(anns))
		}
	})
}
