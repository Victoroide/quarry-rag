package llm

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const providerText = "private provider text"

func TestOpenAIErrorObjectInAnAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, object string
		throttled    bool
	}{
		{"rate limit type", `{"message":"` + providerText + `","type":"rate_limit_error"}`, true},
		{"rate limit code", `{"message":"` + providerText + `","type":"tokens","code":"rate_limit_exceeded"}`, true},
		{"slow down", `{"message":"` + providerText + `","type":"rate_limit_error","code":"slow_down"}`, true},
		{"overloaded model", `{"message":"` + providerText + `","type":"service_unavailable_error","code":"server_is_overloaded"}`, true},
		{"overload code alone", `{"code":"server_is_overloaded"}`, true},
		{"server error", `{"message":"` + providerText + `","type":"server_error","code":"server_error"}`, false},
		{"exhausted quota", `{"message":"` + providerText + `","type":"insufficient_quota","code":"insufficient_quota"}`, false},
		{"exhausted credit", `{"message":"` + providerText + `","code":"credit_balance_exhausted"}`, false},
		{"spend limit", `{"message":"` + providerText + `","code":"organization_spend_limit_exceeded"}`, false},
		{"invalid request", `{"message":"` + providerText + `","type":"invalid_request_error","code":"context_length_exceeded"}`, false},
		{"message only", `{"message":"` + providerText + `"}`, false},
		{"text of a rate limit in the message", `{"message":"rate_limit_exceeded ` + providerText + `"}`, false},
		{"status 429 as code", `{"message":"` + providerText + `","type":"None","code":429}`, true},
		{"status 503 as code", `{"message":"` + providerText + `","type":"InternalServerError","param":null,"code":503}`, true},
		{"status 429 as text", `{"message":"` + providerText + `","code":"429"}`, true},
		{"status 500 as code", `{"message":"` + providerText + `","type":"InternalServerError","code":500}`, false},
		{"type with a null code", `{"message":"` + providerText + `","type":"rate_limit_error","code":null}`, true},
		{"type with an empty code", `{"message":"` + providerText + `","type":"rate_limit_error","code":""}`, true},
		{"exhausted quota under a limit type", `{"message":"` + providerText + `","type":"rate_limit_error","code":"insufficient_quota"}`, false},
		{"exhausted credit under a limit type", `{"message":"` + providerText + `","type":"rate_limit_error","code":"credit_balance_exhausted"}`, false},
		{"spend limit under a limit type", `{"message":"` + providerText + `","type":"rate_limit_error","code":"project_spend_limit_exceeded"}`, false},
		{"objects as names", `{"type":{"a":"rate_limit_error"},"code":["429"]}`, false},
		{"name in another case", `{"type":"Rate_Limit_Error"}`, false},
		{"error as text", `"rate_limit_exceeded ` + providerText + `"`, false},
		{"empty object", `{}`, false},
	} {
		check := func(t *testing.T, err error, text string) {
			t.Helper()
			require.Error(t, err)
			require.Equal(t, tc.throttled, errors.Is(err, domain.ErrUpstreamThrottled), "%v", err)
			require.Equal(t, !tc.throttled, errors.Is(err, domain.ErrModelFailed), "%v", err)
			require.NotContains(t, err.Error(), providerText)
			require.NotContains(t, err.Error(), "rate_limit")
			require.True(t, strings.HasPrefix(err.Error(), text), err.Error())
		}
		t.Run(tc.name+"/complete", func(t *testing.T) {
			client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"error":%s}`, tc.object)
			}, "")
			_, err := client.Generate(t.Context(), chatRequest())
			check(t, err, "openai: error object in completion response")
			require.NotContains(t, err.Error(), "invalid completion response")
		})
		t.Run(tc.name+"/stream", func(t *testing.T) {
			client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Half \"}}]}\n\ndata: {\"error\":%s}\n\n", tc.object)
			}, "")
			var delivered strings.Builder
			_, err := client.Stream(t.Context(), chatRequest(), func(text string) error { delivered.WriteString(text); return nil })
			check(t, err, "openai: upstream stream error")
			require.Equal(t, "Half ", delivered.String(), "the text before the error stays delivered")
		})
	}
}

func TestOpenAIErrorObjectBesideAnAnswerIsStillAnError(t *testing.T) {
	client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded"},"choices":[{"index":0,"message":{"content":"answer"},"finish_reason":"stop"}]}`)
	}, "")
	_, err := client.Generate(t.Context(), chatRequest())
	require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
}

func TestOpenAIRefusalAndContentFilter(t *testing.T) {
	complete := func(message, finish string) string {
		return fmt.Sprintf(`{"choices":[{"index":0,"message":%s,"finish_reason":%q}]}`, message, finish)
	}
	stream := func(finish string, deltas ...string) string {
		var body strings.Builder
		for _, delta := range deltas {
			fmt.Fprintf(&body, "data: {\"choices\":[{\"index\":0,\"delta\":%s}]}\n\n", delta)
		}
		fmt.Fprintf(&body, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", finish)
		return body.String()
	}
	refusal := `"refusal":"` + providerText + `"`
	for _, tc := range []struct {
		name, complete, stream string
		text                   string
		stop                   StopReason
	}{
		{"refusal without text", complete(`{"content":null,`+refusal+`}`, "stop"), stream("stop", `{"refusal":"`+providerText+`"}`), "", StopRefused},
		{"refusal in pieces", complete(`{"content":"",`+refusal+`}`, "stop"), stream("stop", `{"refusal":"private "}`, `{"refusal":"provider text"}`), "", StopRefused},
		{"refusal with text", complete(`{"content":"answer",`+refusal+`}`, "stop"), stream("stop", `{"content":"answer"}`, `{"refusal":"`+providerText+`"}`), "answer", StopEndTurn},
		{"refusal with blank text", complete(`{"content":"\n",`+refusal+`}`, "stop"), stream("stop", `{"content":"\n"}`, `{"refusal":"`+providerText+`"}`), "\n", StopRefused},
		{"refusal that is false", complete(`{"content":"answer","refusal":false}`, "stop"), stream("stop", `{"content":"answer","refusal":false}`), "answer", StopEndTurn},
		{"refusal that is an object", complete(`{"content":"answer","refusal":{}}`, "stop"), stream("stop", `{"content":"answer","refusal":{}}`), "answer", StopEndTurn},
		{"refusal that is a list", complete(`{"content":"","refusal":[]}`, "stop"), stream("stop", `{"refusal":[]}`), "", StopEndTurn},
		{"no refusal", complete(`{"content":null,"refusal":null}`, "stop"), stream("stop", `{"content":null,"refusal":null}`), "", StopEndTurn},
		{"empty refusal", complete(`{"content":"","refusal":""}`, "stop"), stream("stop", `{"refusal":""}`), "", StopEndTurn},
		{"content filter without text", complete(`{"content":null}`, "content_filter"), stream("content_filter"), "", StopFiltered},
		{"content filter with a refusal", complete(`{"content":null,`+refusal+`}`, "content_filter"), stream("content_filter", `{"refusal":"`+providerText+`"}`), "", StopFiltered},
		{"content filter with text", complete(`{"content":"part"}`, "content_filter"), stream("content_filter", `{"content":"part"}`), "part", StopFiltered},
		{"limit with a refusal", complete(`{"content":null,`+refusal+`}`, "length"), stream("length", `{"refusal":"`+providerText+`"}`), "", StopMaxTokens},
	} {
		t.Run(tc.name+"/complete", func(t *testing.T) {
			client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, tc.complete)
			}, "")
			out, err := client.Generate(t.Context(), chatRequest())
			require.NoError(t, err)
			require.Equal(t, tc.text, out.Text)
			require.Equal(t, tc.stop, out.StopReason)
		})
		t.Run(tc.name+"/stream", func(t *testing.T) {
			client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, tc.stream)
			}, "")
			var delivered strings.Builder
			out, err := client.Stream(t.Context(), chatRequest(), func(text string) error { delivered.WriteString(text); return nil })
			require.NoError(t, err)
			require.Equal(t, tc.text, out.Text)
			require.Equal(t, tc.text, delivered.String(), "the text of a refusal is never delivered")
			require.Equal(t, tc.stop, out.StopReason)
		})
	}
}
