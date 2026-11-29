package identity

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/ionalpha/flynn/ids"
	"github.com/ionalpha/flynn/internal/fsatomic"
)

// redacted is what every formatting path of a [Key] prints.
const redacted = "identity.Key{REDACTED}"

// Key is an instance's private identity: the signing half of an Ed25519 pair. It
// exposes signing and the public id, never the seed. That is deliberate: a type that
// can hand out its seed will eventually be handed to a logger, so the only way to use
// the secret is to ask the key to sign.
//
// The formatting methods use value receivers so that both a Key and a *Key print the
// placeholder, including when embedded in a larger struct printed with %+v.
type Key struct {
	priv ed25519.PrivateKey
}

// Generate creates a fresh key. Entropy comes from package ids, the one sanctioned
// randomness source, so a deterministic source reproduces the key under replay.
func Generate() (*Key, error) {
	tok, err := ids.Token()
	if err != nil {
		return nil, fmt.Errorf("identity: generate: %w", err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return nil, errors.New("identity: generate: malformed entropy")
	}
	return FromSeed(seed)
}

// FromSeed rebuilds a key from its 32-byte seed. A seed of the wrong length is
// rejected instead of truncated or padded, so a corrupt stored value fails closed
// rather than yielding a usable key nobody enrolled.
func FromSeed(seed []byte) (*Key, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("identity: seed must be %d bytes, got %d", ed25519.SeedSize, len(seed))
	}
	return &Key{priv: ed25519.NewKeyFromSeed(seed)}, nil
}

// Public returns the public key.
func (k *Key) Public() ed25519.PublicKey {
	pub, _ := k.priv.Public().(ed25519.PublicKey)
	return pub
}

// ID returns the instance id this key owns.
func (k *Key) ID() ID { return IDOf(k.Public()) }

// Sign signs msg in a signing domain. The domain names the protocol the signature is
// for (for example "membership/claim"); [ID.Verify] must be given the same one, so a
// signature made for one purpose is useless for another.
func (k *Key) Sign(domain string, msg []byte) ([]byte, error) {
	signed, err := domainMessage(domain, msg)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(k.priv, signed), nil
}

// seed is the private seed, used only to persist the key in [LoadOrCreate]. It is
// unexported on purpose: widening it is a deliberate act that review will see.
func (k *Key) seed() []byte { return k.priv.Seed() }

// String implements [fmt.Stringer] without exposing key material.
func (Key) String() string { return redacted }

// GoString implements [fmt.GoStringer] so %#v does not print the key bytes.
func (Key) GoString() string { return redacted }

// Format implements [fmt.Formatter], so every verb (%v, %+v, %s, %x, %d) prints the
// placeholder. Without it %x would print the private key in hex.
func (Key) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// MarshalText implements [encoding.TextMarshaler] with the placeholder.
func (Key) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// MarshalJSON implements [json.Marshaler] with the placeholder.
func (Key) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// LogValue implements [slog.LogValuer] with the placeholder.
func (Key) LogValue() slog.Value { return slog.StringValue(redacted) }

// keyFileMode is the mode a key file is created with and must still have when read.
const keyFileMode os.FileMode = 0o600

// ErrKeyFile is returned when a key file exists but cannot be trusted: wrong owner,
// readable by others, not a regular file, or unparseable. [LoadOrCreate] never answers
// it by minting a new key, because a new key is a new identity: tokens and enrolment
// issued to the old one would silently stop verifying, and a tampered file would be
// replaced by an attacker-chosen state.
var ErrKeyFile = errors.New("identity: key file is not trustworthy")

// LoadOrCreate returns the instance's persistent key stored at path, creating it on
// first use. The file holds the seed and is owner-only: it must be a regular file,
// owned by the current user, with no group or world permission bits. A file that
// fails any check is an error ([ErrKeyFile]), never a reason to regenerate.
//
// The caller holds the process's single-instance lock while calling it. Two processes
// racing on first use would each write a key and one would lose; the instance lock
// that already guards the data directory is the serialisation point, and a second
// lock here would only duplicate it.
func LoadOrCreate(path string) (*Key, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		return loadKey(path, info)
	case errors.Is(err, os.ErrNotExist):
		return createKey(path)
	default:
		return nil, fmt.Errorf("identity: stat key file: %w", err)
	}
}

func loadKey(path string, info os.FileInfo) (*Key, error) {
	if err := CheckOwnedFile(path, info, 0o077); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyFile, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("identity: read key file: %w", err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("%w: undecodable seed", ErrKeyFile)
	}
	k, err := FromSeed(seed)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyFile, err)
	}
	return k, nil
}

func createKey(path string) (*Key, error) {
	k, err := Generate()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("identity: create key directory: %w", err)
	}
	enc := base64.RawURLEncoding.EncodeToString(k.seed()) + "\n"
	if err := fsatomic.WriteFile(path, []byte(enc), keyFileMode); err != nil {
		return nil, fmt.Errorf("identity: persist key: %w", err)
	}
	return k, nil
}

