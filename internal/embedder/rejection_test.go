package embedder

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
)

func TestBedrockEmbeddingRejections(t *testing.T) {
	t.Setenv("EMBEDDING_INPUT_PROFILE", "")
	profile := testInputProfile(t, `{"provider":"bedrock","model":"amazon.titan-embed-text-v2:0","revision":"0","max_characters":600}`,
		embeddinginput.Target{Provider: "bedrock", Model: "amazon.titan-embed-text-v2:0"})
	const private = "private provider detail"
	for _, tc := range []struct {
		status   int
		code     string
		message  string
		rejected bool
		// throttled is true for a limit that passes, which ingestion waits for.
		throttled bool
		// profileCause is what a profile turns the provider error into, if anything.
		profileCause error
	}{
		{400, "ValidationException", private, true, false, nil},
		{400, "ValidationException", "Too many input tokens. Max input tokens: 4", true, false, domain.ErrEmbeddingModelLimit},
		{401, "UnrecognizedClientException", private, true, false, nil},
		{403, "AccessDeniedException", private, true, false, domain.ErrEmbeddingDenied},
		{403, "", private, true, false, nil},
		{404, "ResourceNotFoundException", private, true, false, nil},
		{400, "ServiceQuotaExceededException", private, false, true, nil},
		{400, "ThrottlingException", private, false, true, nil},
		{400, "Throttling", private, false, true, nil},
		{429, "ThrottlingException", private, false, true, nil},
		{408, "ModelTimeoutException", private, false, false, nil},
		{409, "ConflictException", private, false, false, nil},
		{424, "ModelErrorException", private, false, false, nil},
		{500, "InternalServerException", private, false, false, nil},
		{503, "ServiceUnavailableException", private, false, true, nil},
		{429, "ModelNotReadyException", private, false, true, nil},
		{429, "TooManyRequestsException", private, false, true, nil},
		{429, "", private, false, true, nil},
		{503, "", private, false, true, nil},
	} {
		for _, withProfile := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%s/profile=%t", tc.status, tc.code, withProfile), func(t *testing.T) {
				var calls atomic.Int32
				e := bedrockTestEmbedder(t, func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tc.code != "" {
						w.Header().Set("X-Amzn-Errortype", tc.code)
					}
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprintf(w, `{"message":%q}`, tc.message)
				})
				if withProfile {
					e.profile = profile
				}
				_, err := e.Embed(t.Context(), "sample")
				require.Error(t, err)
				require.Equal(t, int32(1), calls.Load())
				require.Equal(t, tc.rejected, errors.Is(err, domain.ErrEmbeddingRejected), "%v", err)
				require.Equal(t, tc.rejected, errors.Is(err, domain.ErrModelRejected), "%v", err)
				require.Equal(t, tc.throttled, errors.Is(err, domain.ErrUpstreamThrottled), "%v", err)
				require.Equal(t, !tc.rejected && !tc.throttled, errors.Is(err, domain.ErrModelFailed), "%v", err)
				require.NotErrorIs(t, err, domain.ErrEmbeddingInputRefused, "Bedrock decides by its error code")
				if withProfile && tc.profileCause != nil {
					// The profile hides the provider's response, and the mark does not bring it back.
					require.ErrorIs(t, err, tc.profileCause)
					require.NotContains(t, err.Error(), tc.message)
					var apiErr smithy.APIError
					require.False(t, errors.As(err, &apiErr), "%v", err)
					return
				}
				var apiErr smithy.APIError
				require.True(t, errors.As(err, &apiErr), "the SDK error stays reachable: %v", err)
				if tc.code != "" {
					require.Equal(t, tc.code, apiErr.ErrorCode())
				}
				require.NotContains(t, err.Error(), "model provider rejected")
				var operation *smithy.OperationError
				require.ErrorAs(t, err, &operation)
				require.Equal(t, "embedder: invoke model: "+operation.Error(), err.Error(), "the marks do not change the reason of a document")
			})
		}
	}
}
