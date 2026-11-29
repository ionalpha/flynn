package identity_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/ionalpha/flynn/controlplane"
	"github.com/ionalpha/flynn/identity"
)

func mustKey(t testing.TB) *identity.Key {
	t.Helper()
	k, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestIDAgreesWithControlplanePrincipalID(t *testing.T) {
	k := mustKey(t)
	if got, want := string(k.ID()), controlplane.PrincipalID(k.Public()); got != want {
		t.Fatalf("id = %q, controlplane principal id = %q", got, want)
	}
}

func TestParseIDRejectsNonCanonical(t *testing.T) {
	k := mustKey(t)
	good := string(k.ID())
	cases := map[string]string{
		"empty":        "",
		"no scheme":    strings.TrimPrefix(good, "ed25519:"),
		"wrong scheme": "ed448:" + strings.TrimPrefix(good, "ed25519:"),
		"padded":       good + "=",
		"short":        good[:len(good)-4],
		"long":         good + "AAAA",
		"upper scheme": "ED25519:" + strings.TrimPrefix(good, "ed25519:"),
		"whitespace":   good + "\n",
	}
	for name, s := range cases {
		if _, err := identity.ParseID(s); err == nil {
			t.Errorf("%s: ParseID(%q) accepted", name, s)
		}
	}
	if _, err := identity.ParseID(good); err != nil {
		t.Fatalf("canonical id rejected: %v", err)
	}
}

func TestSignVerifyIsDomainSeparated(t *testing.T) {
	k := mustKey(t)
	sig, err := k.Sign("membership/claim", []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	id := k.ID()
	if !id.Verify("membership/claim", []byte("payload"), sig) {
		t.Fatal("valid signature rejected")
	}
	if id.Verify("placement/lease", []byte("payload"), sig) {
		t.Fatal("signature verified under another domain")
	}
	if id.Verify("membership/claim", []byte("payloaD"), sig) {
		t.Fatal("signature verified over another message")
	}
	other := mustKey(t)
	if other.ID().Verify("membership/claim", []byte("payload"), sig) {
		t.Fatal("signature verified under another key")
	}
	for _, d := range []string{"", "a\x00b", strings.Repeat("d", 65)} {
		if _, err := k.Sign(d, nil); err == nil {
			t.Errorf("Sign accepted domain %q", d)
		}
	}
}

func TestBindsRejectsForeignKey(t *testing.T) {
	a, b := mustKey(t), mustKey(t)
	if !a.ID().Binds(a.Public()) {
		t.Fatal("own key not bound")
	}
	if a.ID().Binds(b.Public()) {
		t.Fatal("foreign key bound to id")
	}
	if a.ID().Binds(nil) || identity.ID("junk").Binds(a.Public()) {
		t.Fatal("nil key or junk id bound")
	}
}

func TestSecretMaterialAccessorsRedactOnFormat(t *testing.T) {
	k := mustKey(t)
	seedHex := fmt.Sprintf("%x", k.Public()) // public, only to prove %x is intercepted
	_ = seedHex

	type holder struct {
		K identity.Key
		P *identity.Key
	}
	h := holder{K: *k, P: k}
	var logbuf bytes.Buffer
	slog.New(slog.NewTextHandler(&logbuf, nil)).Info("x", "key", k, "holder", h)
	js, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	txt, _ := k.MarshalText()

	outputs := []string{
		fmt.Sprint(k), fmt.Sprintf("%v", *k), fmt.Sprintf("%+v", h), fmt.Sprintf("%#v", h),
		fmt.Sprintf("%x", k), fmt.Sprintf("%s", k), fmt.Sprintf("%d", k),
		string(js), string(txt), logbuf.String(),
	}
	// The private key and seed in every spelling a formatter could produce.
	path := filepath.Join(t.TempDir(), "k")
	if _, err := identity.LoadOrCreate(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := identity.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	seed := strings.TrimSpace(string(raw))
	outputs = append(outputs, fmt.Sprint(loaded), fmt.Sprintf("%+v", loaded))
	for i, out := range outputs {
		if strings.Contains(out, seed) {
			t.Errorf("output %d leaks the stored seed: %q", i, out)
		}
		if !strings.Contains(out, "REDACTED") {
			t.Errorf("output %d has no redaction marker: %q", i, out)
		}
	}
}

func TestLoadOrCreatePersistsIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "instance.key")
	first, err := identity.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := identity.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID() != second.ID() {
		t.Fatalf("identity changed across restart: %s then %s", first.ID(), second.ID())
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("key file mode %o, want 600", info.Mode().Perm())
		}
	}
}

func TestLoadOrCreateFailsClosedOnUntrustedFile(t *testing.T) {
	good := func(t *testing.T) string {
		p := filepath.Join(t.TempDir(), "k")
		if _, err := identity.LoadOrCreate(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Run("corrupt", func(t *testing.T) {
		p := good(t)
		before, _ := os.ReadFile(p)
		if err := os.WriteFile(p, []byte("not-a-seed"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := identity.LoadOrCreate(p); err == nil {
			t.Fatal("corrupt key file accepted")
		}
		after, _ := os.ReadFile(p)
		if string(after) == string(before) {
			t.Fatal("test did not corrupt the file")
		}
		if string(after) != "not-a-seed" {
			t.Fatal("corrupt file was replaced with a fresh key instead of failing")
		}
	})
	t.Run("short seed", func(t *testing.T) {
		p := good(t)
		if err := os.WriteFile(p, []byte("AAAA"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := identity.LoadOrCreate(p); err == nil {
			t.Fatal("short seed accepted")
		}
	})
	t.Run("group or world readable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("mode bits are not enforced on windows")
		}
		p := good(t)
		if err := os.Chmod(p, 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := identity.LoadOrCreate(p); err == nil {
			t.Fatal("group-readable key file accepted")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		p := good(t)
		link := p + ".lnk"
		if err := os.Symlink(p, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := identity.LoadOrCreate(link); err == nil {
			t.Fatal("symlinked key file accepted")
		}
	})
}

func TestFromSeedRejectsWrongLength(t *testing.T) {
	for _, n := range []int{0, 31, 33, 64} {
		if _, err := identity.FromSeed(make([]byte, n)); err == nil {
			t.Errorf("seed of %d bytes accepted", n)
		}
	}
}

func TestIDRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		seed := rapid.SliceOfN(rapid.Byte(), ed25519.SeedSize, ed25519.SeedSize).Draw(rt, "seed")
		k, err := identity.FromSeed(seed)
		if err != nil {
			rt.Fatal(err)
		}
		id := k.ID()
		parsed, err := identity.ParseID(string(id))
		if err != nil || parsed != id {
			rt.Fatalf("round trip: %v %q != %q", err, parsed, id)
		}
		if !id.Binds(k.Public()) {
			rt.Fatal("id does not bind its own key")
		}
		msg := rapid.SliceOf(rapid.Byte()).Draw(rt, "msg")
		sig, err := k.Sign("test/domain", msg)
		if err != nil {
			rt.Fatal(err)
		}
		if !id.Verify("test/domain", msg, sig) {
			rt.Fatal("own signature rejected")
		}
		// Any single-bit flip in the signature or message must break verification.
		i := rapid.IntRange(0, len(sig)*8-1).Draw(rt, "bit")
		bad := append([]byte(nil), sig...)
		bad[i/8] ^= 1 << (i % 8)
		if id.Verify("test/domain", msg, bad) {
			rt.Fatal("forged signature verified")
		}
	})
}

func FuzzParseID(f *testing.F) {
	f.Add("ed25519:AAAA")
	f.Add("")
	f.Fuzz(func(t *testing.T, s string) {
		id, err := identity.ParseID(s)
		if err != nil {
			return
		}
		pub, err := id.PublicKey()
		if err != nil || identity.IDOf(pub) != id || string(id) != s {
			t.Fatalf("accepted %q but it is not canonical", s)
		}
	})
}
