// Package identity gives a flynn instance a transport-agnostic, self-certifying
// identity: an Ed25519 key pair whose public half is the instance id. Anyone holding
// the id can verify a signature from that instance without contacting it, resolving
// anything, or trusting the channel the signature arrived on, so the same identity
// survives a change of transport (HTTP, QUIC, a message bus) or topology (hub, mesh).
//
// The id format is the principal id the control plane already uses
// (`ed25519:<unpadded base64url public key>`), so a record naming an instance by id
// and a delegation chain naming a principal by id agree on who is meant. The
// instance's public [instance] record is named by its id, which is the whole tie
// between the two: the record's name is a key, so a claim about the record can be
// checked against the key that signs it.
//
// # What an id proves
//
// An id proves possession of a key and nothing else. Whether the holder may take part
// in anything is a separate decision made from an operator-signed record of enrolled
// ids (package membership). A valid signature from an unknown id is a stranger
// speaking, not a member.
//
// # Secret material
//
// [Key] keeps its seed unexported and offers signing, not a seed accessor. Every
// formatting path (fmt verbs, JSON, text, slog) prints a fixed placeholder, so a
// struct that embeds a Key cannot carry the seed into a log line or a response body.
package identity

import (
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// idPrefix is the scheme of an instance id. It matches the control plane's principal
// id so the two name the same key identically.
const idPrefix = "ed25519:"

// ErrInvalidID is returned for a string that is not a canonical instance id.
var ErrInvalidID = errors.New("identity: invalid instance id")

// ID is an instance's self-certifying identifier: the scheme prefix and its Ed25519
// public key. Because the id is the key, two ids are equal exactly when they name the
// same key, and a verifier needs nothing but the id to check a signature.
type ID string

// IDOf renders a public key as an instance id. A key of the wrong length yields the
// empty id, which [ParseID] and [ID.PublicKey] reject, so a malformed key can never
// become a plausible-looking id.
func IDOf(pub ed25519.PublicKey) ID {
	if len(pub) != ed25519.PublicKeySize {
		return ""
	}
	return ID(idPrefix + base64.RawURLEncoding.EncodeToString(pub))
}

// ParseID validates s as an instance id. Only the canonical spelling is accepted
// (exact prefix, unpadded base64url with no stray trailing bits, exactly 32 bytes),
// so one key has one id string and ids can be compared and used as map keys without
// normalising them first.
func ParseID(s string) (ID, error) {
	id := ID(s)
	if _, err := id.PublicKey(); err != nil {
		return "", err
	}
	return id, nil
}

// PublicKey returns the key the id names, or [ErrInvalidID] when the id is not
// canonical.
func (id ID) PublicKey() (ed25519.PublicKey, error) {
	rest, ok := strings.CutPrefix(string(id), idPrefix)
	if !ok {
		return nil, fmt.Errorf("%w: missing %q scheme", ErrInvalidID, idPrefix)
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(rest)
	// The decoder skips CR and LF, so a re-encode comparison is what makes the
	// spelling canonical.
	if err != nil || len(raw) != ed25519.PublicKeySize || base64.RawURLEncoding.EncodeToString(raw) != rest {
		return nil, fmt.Errorf("%w: not a %d-byte unpadded base64url key", ErrInvalidID, ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// Binds reports whether pub is the key the id names. A record that presents an id
// together with a key is only as good as this check: without it a peer could present
// its own key beside someone else's id.
func (id ID) Binds(pub ed25519.PublicKey) bool {
	want, err := id.PublicKey()
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(want, pub) == 1
}

// Verify reports whether sig is a signature by the id's key over msg in the given
// signing domain (see [Key.Sign]). It never contacts the instance. An invalid id, an
// invalid domain or a bad signature all report false.
func (id ID) Verify(domain string, msg, sig []byte) bool {
	pub, err := id.PublicKey()
	if err != nil {
		return false
	}
	signed, err := domainMessage(domain, msg)
	if err != nil {
		return false
	}
	return len(sig) == ed25519.SignatureSize && ed25519.Verify(pub, signed, sig)
}

// signatureContext prefixes every signed message, so a signature made here cannot be
// replayed as a signature in another protocol that happens to use the same key.
const signatureContext = "flynn/identity/v1"

// maxDomainLen bounds a signing domain name.
const maxDomainLen = 64

// domainMessage builds the exact bytes that are signed: a fixed context, the caller's
// domain and the message, NUL separated. Separating the domain means a signature over
// a membership claim is never a valid signature over a lease request, even for
// identical payload bytes. A domain containing NUL would blur that boundary and is
// refused.
func domainMessage(domain string, msg []byte) ([]byte, error) {
	if domain == "" || len(domain) > maxDomainLen || strings.ContainsRune(domain, 0) {
		return nil, errors.New("identity: signing domain must be 1-64 bytes without NUL")
	}
	out := make([]byte, 0, len(signatureContext)+len(domain)+len(msg)+2)
	out = append(out, signatureContext...)
	out = append(out, 0)
	out = append(out, domain...)
	out = append(out, 0)
	return append(out, msg...), nil
}
