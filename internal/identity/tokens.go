package identity

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/JosephkPaul/agent-governance/internal/ids"
)

// TokenLifetime bounds how long a stolen access token is useful.
const TokenLifetime = 15 * time.Minute

// Claims is the content of an agent access token.
type Claims struct {
	jwt.RegisteredClaims
	KeyID string `json:"key_id"` // the agent key the token was issued for
	// OnBehalfOf names the person the agent says it works for. The platform
	// records it but does not verify it.
	OnBehalfOf string `json:"on_behalf_of,omitempty"`
}

// Tokens signs and checks agent access tokens.
type Tokens struct {
	key    ed25519.PrivateKey
	issuer string
	parser *jwt.Parser
}

// NewTokens returns a token issuer for the gateway at the given public URL,
// which is both the issuer and the only accepted audience.
func NewTokens(key ed25519.PrivateKey, gatewayURL string) *Tokens {
	return &Tokens{key: key, issuer: gatewayURL, parser: jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(gatewayURL), jwt.WithAudience(gatewayURL),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(30*time.Second),
	)}
}

// Issue returns a signed token for an agent.
func (t *Tokens) Issue(agentID, keyID, onBehalfOf string) (string, error) {
	now := time.Now()
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: t.issuer, Subject: agentID, Audience: jwt.ClaimStrings{t.issuer}, ID: ids.New("jti"),
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(TokenLifetime)),
		},
		KeyID: keyID, OnBehalfOf: onBehalfOf,
	}
	return jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(t.key)
}

// Verify checks a token's signature, issuer, audience, and lifetime. The
// caller must still check that the agent and the key are in good standing.
func (t *Tokens) Verify(raw string) (Claims, error) {
	var c Claims
	_, err := t.parser.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) { return t.key.Public(), nil })
	if err != nil {
		return Claims{}, fmt.Errorf("access token: %w", err)
	}
	if c.Subject == "" || c.KeyID == "" || c.IssuedAt == nil {
		return Claims{}, errors.New("access token: a required claim is missing")
	}
	return c, nil
}
