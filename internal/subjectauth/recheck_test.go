package subjectauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

func recheckFixture(t *testing.T) (verifier *Verifier, identity Identity, path string, signing, next jose.JSONWebKey) {
	t.Helper()
	verifier, key, path := newFixtureVerifier(t)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	identity, err = verifier.Verify(fixtureToken(t, key, `{"alg":"RS256","typ":"at+jwt","kid":"first"}`, fixtureClaims(t, nil)))
	require.NoError(t, err)
	return verifier, identity, path, jose.JSONWebKey{Key: key.Public(), KeyID: "first"}, jose.JSONWebKey{Key: other.Public(), KeyID: "second"}
}

func TestRecheckTrustWaitsForATrustChange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		overlap bool
		want    error
	}{
		{name: "rotation with overlap", overlap: true},
		{name: "key removed", want: ErrInvalidCredential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier, identity, path, signing, next := recheckFixture(t)
			events, blockNext, release := observeTrustFixture(t, verifier)
			keys := []jose.JSONWebKey{next}
			if tc.overlap {
				keys = append(keys, signing)
			}
			replaceTrust(t, path, trustFixture(t, fixtureTime.Add(time.Hour), keys...))
			blockNext()
			change := startTrustCall(verifier.ValidateTrust)
			requireTrustEvent(t, events, "allow", "trust_rotated")

			require.ErrorIs(t, verifier.CheckTrust(identity), ErrAuthorityUnavailable, "a new request is not admitted meanwhile")
			running := startTrustCall(func() error { return verifier.RecheckTrust(t.Context(), identity) })
			select {
			case err := <-running:
				t.Fatalf("the check did not wait: %v", err)
			case <-time.After(5 * trustChangePoll):
			}
			release <- nil
			require.NoError(t, awaitTrustResult(t, change))
			require.ErrorIs(t, awaitTrustResult(t, running), tc.want)
		})
	}
}

func TestRecheckTrustWaitIsLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		verifier, identity, path, signing, next := recheckFixture(t)
		events, blockNext, release := observeTrustFixture(t, verifier)
		replaceTrust(t, path, trustFixture(t, fixtureTime.Add(time.Hour), signing, next))
		blockNext()
		change := startTrustCall(verifier.ValidateTrust)
		requireTrustEvent(t, events, "allow", "trust_rotated")

		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second+trustChangePoll/2)
		defer cancel()
		require.ErrorIs(t, verifier.RecheckTrust(ctx, identity), ErrAuthorityUnavailable)
		require.Equal(t, time.Second+trustChangePoll/2, time.Since(start), "the request ends the wait")

		start = time.Now()
		require.ErrorIs(t, verifier.RecheckTrust(t.Context(), identity), ErrAuthorityUnavailable)
		require.Equal(t, 3*time.Second, time.Since(start))

		release <- errors.New("audit unavailable")
		require.ErrorIs(t, awaitTrustResult(t, change), ErrAuthorityUnavailable)
	})
}

func TestRecheckTrustDoesNotWaitForAMissingFile(t *testing.T) {
	verifier, identity, path, _, _ := recheckFixture(t)
	require.NoError(t, os.Remove(path))
	start := time.Now()
	require.ErrorIs(t, verifier.RecheckTrust(t.Context(), identity), ErrAuthorityUnavailable)
	require.Less(t, time.Since(start), trustChangeWait)
}
