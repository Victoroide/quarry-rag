package domain

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDispatchExternalWriterRunsDirectlyWithoutEnrollment(t *testing.T) {
	require.False(t, HasExternalWriterDispatch(t.Context()))
	calls := 0
	target := ExternalWriterTarget{Provider: ExternalWriterProviderS3}
	failure := errors.New("provider failure")
	err := DispatchExternalWriter(t.Context(), target, func(context.Context) (ExternalWriterReply, error) {
		calls++
		return ExternalWriterReply{Outcome: ExternalWriterAcknowledged}, failure
	})
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1, calls)
	value, err := DispatchExternalWriterResult(t.Context(), target, func(context.Context) (string, ExternalWriterReply, error) {
		return "result", ExternalWriterReply{}, nil
	})
	require.NoError(t, err)
	require.Equal(t, "result", value)
}

func TestDispatchExternalWriterPassesTargetAndTransfersResult(t *testing.T) {
	var seen ExternalWriterTarget
	var reply ExternalWriterReply
	ctx := WithExternalWriterDispatch(t.Context(), func(ctx context.Context, target ExternalWriterTarget, attempt ExternalWriterAttempt) error {
		seen = target
		var err error
		reply, err = attempt(ctx)
		return err
	})
	require.True(t, HasExternalWriterDispatch(ctx))
	target := ExternalWriterTarget{Provider: ExternalWriterProviderPinecone, Namespace: "tenant"}
	value, err := DispatchExternalWriterResult(ctx, target, func(context.Context) (int, ExternalWriterReply, error) {
		return 42, ExternalWriterReply{Outcome: ExternalWriterAcknowledged, RequestLSN: 9, HasLSN: true}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 42, value)
	require.Equal(t, target, seen)
	require.Equal(t, ExternalWriterReply{Outcome: ExternalWriterAcknowledged, RequestLSN: 9, HasLSN: true}, reply)
}

func TestValidWriterRequestID(t *testing.T) {
	for id, want := range map[string]bool{
		"":                      false,
		"4442587FB7D0A2F9":      true,
		"a":                     true,
		"Z9":                    true,
		"with-hyphen":           false,
		"with space":            false,
		"new\nline":             false,
		"trailing\n":            false,
		"é":                     false,
		"١٢":                    false,
		string(make([]byte, 3)): false,
	} {
		require.Equal(t, want, ValidWriterRequestID(id), "%q", id)
	}
	long := make([]byte, 64)
	for i := range long {
		long[i] = 'A'
	}
	require.True(t, ValidWriterRequestID(string(long)))
	require.False(t, ValidWriterRequestID(string(long)+"A"))
}

// FuzzValidWriterRequestID keeps the pattern that guards the journal column in
// step with its definition: one to 64 ASCII letters or digits.
func FuzzValidWriterRequestID(f *testing.F) {
	for _, seed := range []string{"", "ABC123", "a-b", "x\n", "é", "0123456789012345678901234567890123456789012345678901234567890123"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, id string) {
		want := len(id) >= 1 && len(id) <= 64
		for i := 0; i < len(id); i++ {
			c := id[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
				want = false
			}
		}
		require.Equal(t, want, ValidWriterRequestID(id))
	})
}
