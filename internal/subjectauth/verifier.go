// Package subjectauth verifies delegated access tokens against local trust data.
package subjectauth

import (
	"context"
	"crypto/rsa"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/credential"
	jose "github.com/go-jose/go-jose/v4"
)

const (
	maxIdentityBytes = 1024 // Matches the grant catalog issuer and subject columns.
	maxClockSkew     = 30 * time.Second
	maxTokenLifetime = 5 * time.Minute

	// A trust change includes one audit record, which the service limits to two
	// seconds, and two more reads of the file.
	trustChangeWait = 3 * time.Second
	trustChangePoll = 10 * time.Millisecond
)

// ErrInvalidCredential indicates that the supplied access token failed verification.
var ErrInvalidCredential = errors.New("invalid subject credential")

// Refusal is the reason why Verify refused a token. The list is fixed and holds
// no value from the token.
type Refusal string

// Verify returns the reason of the first check that fails.
const (
	RefusalMalformed   Refusal = "malformed_token"
	RefusalHeader      Refusal = "invalid_token_header"
	RefusalAlgorithm   Refusal = "algorithm_not_allowed"
	RefusalType        Refusal = "wrong_token_type"
	RefusalSignature   Refusal = "untrusted_signature" // Does not say whether the key ID is a trusted one.
	RefusalClaims      Refusal = "invalid_claims"
	RefusalIssuer      Refusal = "wrong_issuer"
	RefusalAudience    Refusal = "wrong_audience"
	RefusalLifetime    Refusal = "invalid_lifetime"
	RefusalNotYetValid Refusal = "not_yet_valid"
	RefusalExpired     Refusal = "credential_expired"
)

// refusedError wraps ErrInvalidCredential and has the same text, so only a caller
// that asks for the reason learns it.
type refusedError struct{ refusal Refusal }

func (refusedError) Error() string { return ErrInvalidCredential.Error() }

func (refusedError) Unwrap() error { return ErrInvalidCredential }

// RefusalOf returns the reason of an error from Verify. It is empty for an error
// that is not about the token.
func RefusalOf(err error) Refusal {
	refused, _ := errors.AsType[refusedError](err)
	return refused.refusal
}

// ErrAuthorityUnavailable indicates that local trust data cannot be used.
var ErrAuthorityUnavailable = errors.New("subject authority unavailable")

// errTrustChanging indicates that another caller is publishing new trust data,
// so the same check can succeed a moment later.
var errTrustChanging = fmt.Errorf("%w: trust data is changing", ErrAuthorityUnavailable)

// Identity is the verified issuer, foreign subject and exact expiry used to look
// up the internal request principal. It must never be logged or sent to callers.
type Identity struct {
	Issuer    string
	Subject   string
	ExpiresAt time.Time

	keyID      string
	signingKey *rsa.PublicKey
}

// Verifier verifies access tokens for one issuer and one audience. It is safe
// for concurrent use and performs no issuer discovery or network key retrieval.
type Verifier struct {
	issuer, audience string
	trust            trustFile
	now              func() time.Time
}

// NewVerifier validates the authority settings. Trust is loaded at verification
// time so an unavailable or replaced file is reflected at each admission.
func NewVerifier(issuer, audience, path string) (*Verifier, error) {
	return NewVerifierWithObserver(issuer, audience, path, nil)
}

// NewVerifierWithObserver validates the authority settings and reports trust
// file loads, rotations, and availability failures to observer.
func NewVerifierWithObserver(issuer, audience, path string, observer TrustObserver) (*Verifier, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(issuer, "?#") || len(issuer) > maxIdentityBytes {
		return nil, errors.New("AUTHZ_ISSUER must be an HTTPS issuer without credentials, query or fragment")
	}
	if strings.TrimSpace(audience) == "" {
		return nil, errors.New("AUTHZ_AUDIENCE is required")
	}
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("AUTHZ_JWKS_FILE is required")
	}
	return &Verifier{issuer: issuer, audience: audience, trust: trustFile{path: path, observer: observer}, now: time.Now}, nil
}

// ValidateTrust loads and validates the configured local JWKS file without
// verifying a token. Missing, malformed, or expired files return ErrAuthorityUnavailable.
func (v *Verifier) ValidateTrust() error {
	_, err := v.trust.load(v.now)
	return err
}

// Verify authenticates a single compact bearer token. A token that fails a check
// returns an error with a Refusal. The caller checks the returned expiry without
// clock skew immediately before any disclosure.
func (v *Verifier) Verify(token string) (Identity, error) {
	header, _, ok := credential.CompactJWT(token)
	if !ok {
		return Identity{}, refusedError{RefusalMalformed}
	}
	kid, refusal := accessTokenKey(header)
	if refusal != "" {
		return Identity{}, refusedError{refusal}
	}
	jws, err := jose.ParseSignedCompact(token, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		return Identity{}, refusedError{RefusalMalformed}
	}
	trust, err := v.trust.load(v.now)
	if err != nil {
		return Identity{}, err
	}
	key, ok := trust.keys[kid]
	if !ok {
		return Identity{}, refusedError{RefusalSignature}
	}
	payload, err := jws.Verify(key)
	now := v.now()
	if !now.Before(trust.expiresAt) {
		return Identity{}, ErrAuthorityUnavailable
	}
	if err != nil {
		return Identity{}, refusedError{RefusalSignature}
	}
	identity, err := v.verifyClaims(payload, now)
	if err != nil {
		return Identity{}, err
	}
	identity.keyID = kid
	identity.signingKey = key
	return identity, nil
}

// CheckTrust confirms that an identity returned by Verify was signed by a key
// still present in the current trust file. Call it after the principal lookup.
func (v *Verifier) CheckTrust(identity Identity) error {
	trust, err := v.trust.load(v.now)
	if err != nil {
		return err
	}
	key := trust.keys[identity.keyID]
	if identity.signingKey == nil || key == nil || !identity.signingKey.Equal(key) {
		return ErrInvalidCredential
	}
	return nil
}

// RecheckTrust is CheckTrust for a request that is already running. While
// another caller publishes new trust data, it waits for the result for a limited
// time, so replacing the file does not interrupt a request whose key stays in it.
// A check that becomes the publisher itself also takes the time of its own audit
// record.
func (v *Verifier) RecheckTrust(ctx context.Context, identity Identity) error {
	err := v.CheckTrust(identity)
	if !errors.Is(err, errTrustChanging) {
		return err
	}
	limit := time.NewTimer(trustChangeWait)
	defer limit.Stop()
	poll := time.NewTicker(trustChangePoll)
	defer poll.Stop()
	for errors.Is(err, errTrustChanging) {
		select {
		case <-ctx.Done():
			return err
		case <-limit.C:
			return err
		case <-poll.C:
			err = v.CheckTrust(identity)
		}
	}
	return err
}

// accessTokenKey returns the key ID of an acceptable header, or a refusal.
func accessTokenKey(raw []byte) (string, Refusal) {
	var fields map[string]jsontext.Value
	if err := credential.DecodeObject(raw, &fields); err != nil {
		return "", RefusalMalformed
	}
	for name := range fields {
		switch lower := strings.ToLower(name); lower {
		case "jwk", "jku", "x5u", "x5c", "x5t", "x5t#s256", "crit", "b64":
			return "", RefusalHeader
		case "typ", "alg", "kid":
			if name != lower {
				return "", RefusalHeader
			}
		}
	}
	typ := stringValue(fields["typ"])
	kid := stringValue(fields["kid"])
	switch {
	case kid == "":
		return "", RefusalHeader
	case stringValue(fields["alg"]) != string(jose.RS256):
		return "", RefusalAlgorithm
	case !strings.EqualFold(typ, "at+jwt") && !strings.EqualFold(typ, "application/at+jwt"):
		return "", RefusalType
	}
	return kid, ""
}

func (v *Verifier) verifyClaims(raw []byte, now time.Time) (Identity, error) {
	var fields map[string]jsontext.Value
	if err := credential.DecodeObject(raw, &fields); err != nil {
		return Identity{}, refusedError{RefusalClaims}
	}
	for name := range fields {
		switch lower := strings.ToLower(name); lower {
		case "iss", "sub", "aud", "client_id", "jti", "iat", "exp", "nbf":
			if name != lower {
				return Identity{}, refusedError{RefusalClaims}
			}
		}
	}
	issuer, subject := stringValue(fields["iss"]), stringValue(fields["sub"])
	switch {
	case issuer != v.issuer:
		return Identity{}, refusedError{RefusalIssuer}
	case !matchesAudience(fields["aud"], v.audience):
		return Identity{}, refusedError{RefusalAudience}
	case subject == "" || len(subject) > maxIdentityBytes || strings.ContainsRune(subject, 0) ||
		stringValue(fields["client_id"]) == "" || stringValue(fields["jti"]) == "":
		return Identity{}, refusedError{RefusalClaims}
	}
	issued, hasIssue := credential.NumericDate(fields["iat"])
	expires, hasExpiry := credential.NumericDate(fields["exp"])
	switch {
	case !hasIssue || !hasExpiry:
		return Identity{}, refusedError{RefusalClaims}
	case !expires.After(issued) || expires.Sub(issued) > maxTokenLifetime:
		return Identity{}, refusedError{RefusalLifetime}
	case issued.After(now.Add(maxClockSkew)):
		return Identity{}, refusedError{RefusalNotYetValid}
	case !now.Before(expires.Add(maxClockSkew)):
		return Identity{}, refusedError{RefusalExpired}
	}
	if value, exists := fields["nbf"]; exists {
		notBefore, ok := credential.NumericDate(value)
		switch {
		case !ok:
			return Identity{}, refusedError{RefusalClaims}
		case notBefore.After(now.Add(maxClockSkew)):
			return Identity{}, refusedError{RefusalNotYetValid}
		case !notBefore.Before(expires):
			return Identity{}, refusedError{RefusalLifetime}
		}
	}
	return Identity{Issuer: issuer, Subject: subject, ExpiresAt: expires}, nil
}

func matchesAudience(raw jsontext.Value, expected string) bool {
	if raw.Kind() == '"' {
		return stringValue(raw) == expected
	}
	var audience []string
	return json.Unmarshal(raw, &audience) == nil && len(audience) == 1 && audience[0] == expected
}

func stringValue(raw jsontext.Value) string {
	var value string
	if raw.Kind() != '"' || json.Unmarshal(raw, &value) != nil || strings.TrimSpace(value) == "" {
		return ""
	}
	return value
}
