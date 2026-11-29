package membership

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ionalpha/flynn/clock"
	"github.com/ionalpha/flynn/identity"
	"github.com/ionalpha/flynn/ids"
)

const (
	// TokenDomain is the signing domain of an enrolment token.
	TokenDomain = "membership/enroll-token"
	// ProofDomain is the signing domain of the key-possession proof presented with a
	// token.
	ProofDomain = "membership/enroll-proof"

	// MaxTokenTTL is the longest an enrolment token may live. The used-token record
	// is memory only, so a token must not outlive the window in which a restart of the
	// redeeming process could forget it was spent.
	MaxTokenTTL = time.Hour
)

// Enrolment errors.
var (
	// ErrTokenExpired is a token past its expiry.
	ErrTokenExpired = errors.New("membership: enrolment token expired")
	// ErrTokenSpent is a token that has already been redeemed.
	ErrTokenSpent = errors.New("membership: enrolment token already used")
	// ErrTokenInvalid is a token that is malformed, not signed by the operator, bound
	// to a different key, or presented without proof of that key.
	ErrTokenInvalid = errors.New("membership: enrolment token invalid")
)

// token is the signed body of an enrolment token.
type token struct {
	Nonce     string      `json:"nonce"`
	Bound     identity.ID `json:"bound"`
	ExpiresAt time.Time   `json:"expiresAt"`
}

// Token is an operator-signed, single-use permission for one key to enrol. It is
// bound to the instance id it was issued for, so a copy stolen in transit is useless
// to anyone who does not hold that key.
type Token struct {
	Payload []byte `json:"payload"`
	Sig     []byte `json:"sig"`
}

// IssueToken signs a token that lets the holder of bound enrol until now+ttl. A ttl
// above [MaxTokenTTL] is refused.
func IssueToken(operator *identity.Key, bound identity.ID, ttl time.Duration, clk clock.Clock) (Token, error) {
	if ttl <= 0 || ttl > MaxTokenTTL {
		return Token{}, fmt.Errorf("membership: token ttl must be in (0, %s]", MaxTokenTTL)
	}
	if _, err := identity.ParseID(string(bound)); err != nil {
		return Token{}, err
	}
	nonce, err := ids.Token()
	if err != nil {
		return Token{}, err
	}
	payload, err := json.Marshal(token{Nonce: nonce, Bound: bound, ExpiresAt: clk.Now().Add(ttl)})
	if err != nil {
		return Token{}, err
	}
	sig, err := operator.Sign(TokenDomain, payload)
	if err != nil {
		return Token{}, err
	}
	return Token{Payload: payload, Sig: sig}, nil
}

// Prove is the enrolling instance's half: it signs the token with its own key, which
// shows that whoever presents the token holds the key the token is bound to.
func Prove(k *identity.Key, t Token) ([]byte, error) {
	return k.Sign(ProofDomain, t.Payload)
}

// Enroller is the operator side of enrolment. It remembers spent tokens until they
// expire. It is safe for concurrent use.
type Enroller struct {
	operator identity.ID
	clk      clock.Clock

	mu   sync.Mutex
	used map[string]time.Time
}

// NewEnroller returns an Enroller that accepts tokens signed by operator.
func NewEnroller(operator identity.ID, clk clock.Clock) *Enroller {
	return &Enroller{operator: operator, clk: clk, used: map[string]time.Time{}}
}

// Redeem checks a token presented by id with proof and, if it is valid, spends it and
// returns id, which the operator may then add to the next roster. Every check runs
// before the token is spent, so a failed attempt (a stolen token without the key)
// cannot burn the legitimate holder's token. Redemption itself grants nothing: the
// instance is a member only once a roster naming it is applied.
func (e *Enroller) Redeem(t Token, id identity.ID, proof []byte) (identity.ID, error) {
	if !e.operator.Verify(TokenDomain, t.Payload, t.Sig) {
		return "", ErrTokenInvalid
	}
	var body token
	if err := json.Unmarshal(t.Payload, &body); err != nil || body.Nonce == "" {
		return "", ErrTokenInvalid
	}
	if body.Bound != id || !id.Verify(ProofDomain, t.Payload, proof) {
		return "", ErrTokenInvalid
	}
	now := e.clk.Now()
	if now.After(body.ExpiresAt) {
		return "", ErrTokenExpired
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	for n, exp := range e.used {
		if now.After(exp) {
			delete(e.used, n)
		}
	}
	if _, spent := e.used[body.Nonce]; spent {
		return "", ErrTokenSpent
	}
	e.used[body.Nonce] = body.ExpiresAt
	return id, nil
}
