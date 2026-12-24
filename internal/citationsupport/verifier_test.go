package citationsupport

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/stretchr/testify/require"
)

func TestVerifierBatchCalibrationAndAbstention(t *testing.T) {
	c := testCalibration()
	set := testCalibration().Pairs[0]
	set.EvidenceMode = Set
	for i := range set.HeldOut {
		row := &set.HeldOut[i]
		doc := row.Documents[0]
		row.Documents = []string{doc + "-joint-a", doc + "-joint-b"}
		row.EvidenceCount = 2
		row.Prediction.EvidenceLanguages = []string{"en", "en"}
	}
	c.Pairs = append(c.Pairs, set)
	batch := Batch{Pairs: []Pair{
		{Claim: "保管期間は十年です", Body: "Files must be kept for a decade."},
		{Claim: "保管期間は十年です", Body: "Files must be kept for two years."},
		{Claim: "保管期間は十年です", Body: "Files must not be kept for a decade."},
		{Claim: "保管期間は十年です", Body: "Files can be kept for a decade in the first archive."},
		{Claim: "保管期間は十年です", Body: "The first archive has a mandatory policy."},
	}, Claims: [][]int{{0}, {1}, {2}, {3, 4}, {4}, {0, 4}}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer operator-token", r.Header.Get("Authorization"))
		require.Equal(t, http.MethodPost, r.Method)
		var req verifierRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, verifierRequest{Model: testModel, Batch: batch}, req)
		require.NoError(t, json.NewEncoder(w).Encode(verifierResponse{Model: testModel, Results: []Prediction{
			{ClaimLanguage: "ja", EvidenceLanguages: []string{"en"}, Scores: &Scores{Supported: .98, Contradicted: .01, Insufficient: .01}},
			{ClaimLanguage: "ja", EvidenceLanguages: []string{"en"}, Scores: &Scores{Supported: .01, Contradicted: .98, Insufficient: .01}},
			{ClaimLanguage: "ja", EvidenceLanguages: []string{"en"}, Scores: &Scores{Supported: .01, Contradicted: .98, Insufficient: .01}},
			{ClaimLanguage: "ja", EvidenceLanguages: []string{"en", "en"}, Scores: &Scores{Supported: .97, Contradicted: .02, Insufficient: .01}},
			{ClaimLanguage: "ja", EvidenceLanguages: []string{"en"}, Scores: &Scores{Supported: .01, Contradicted: .01, Insufficient: .98}},
			{ClaimLanguage: "ja", EvidenceLanguages: []string{"en", "de"}, Scores: &Scores{Supported: .98, Contradicted: .01, Insufficient: .01}},
		}}))
	}))
	defer server.Close()
	v, err := newVerifier(testModel, server.URL, "operator-token", &c, 1, server.Client().Transport)
	require.NoError(t, err)
	statuses, err := v.Verify(t.Context(), batch)
	require.NoError(t, err)
	require.Equal(t, []Status{Supported, Contradicted, Contradicted, Supported, Insufficient, Unchecked}, statuses)
}

func TestVerifierAbstainsOnSpecialLanguageTags(t *testing.T) {
	scores := &Scores{Supported: .98, Contradicted: .01, Insufficient: .01}
	thresholds := Scores{Supported: .85, Contradicted: .85, Insufficient: .85}
	for _, tag := range []string{"und", "und-Latn", "mul", "mul-Latn", "zxx", "zxx-Latn", "mis", "mis-Latn", "x-test"} {
		for _, key := range []profileKey{{tag, "en-GB", Single}, {"ja", tag, Single}} {
			result := &Prediction{ClaimLanguage: key.claimLanguage, EvidenceLanguages: []string{key.sourceLanguage}, Scores: scores}
			_, status := assessPrediction(map[profileKey]Scores{key: thresholds}, result, 1)
			require.Equal(t, Unchecked, status, "profile: %+v", key)
		}
	}
	key := profileKey{"ja", "en-GB", Single}
	result := &Prediction{ClaimLanguage: "ja", EvidenceLanguages: []string{"en-GB"}, Scores: scores}
	_, status := assessPrediction(map[profileKey]Scores{key: thresholds}, result, 1)
	require.Equal(t, Supported, status)
}

func TestVerifierRejectsInvalidTrafficAndDoesNotRedirect(t *testing.T) {
	c := testCalibration()
	var redirects atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirects.Add(1) }))
	defer destination.Close()
	for _, tc := range []struct {
		name   string
		send   func(http.ResponseWriter, *http.Request)
		status int // zero for a reply that cannot be used
	}{
		{"unavailable", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, http.StatusServiceUnavailable},
		{"wrong token", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "private reply", http.StatusUnauthorized)
		}, http.StatusUnauthorized},
		{"success without content", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, http.StatusNoContent},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
		}, http.StatusTemporaryRedirect},
		{"oversize", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat(" ", MaxBatchBytes+1))
		}, 0},
		{"incomplete", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "{")
		}, 0},
		{"trailing value", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}{}") }, 0},
		{"wrong model", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"model":"other","results":[{}]}`)
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(tc.send))
			defer server.Close()
			v, err := newVerifier(testModel, server.URL, "", &c, 1, nil)
			require.NoError(t, err)
			_, err = v.Verify(t.Context(), Batch{Pairs: []Pair{{Claim: "事実", Body: "Fact"}}, Claims: [][]int{{0}}})
			if tc.status == 0 {
				require.ErrorIs(t, err, ErrInvalidReply)
				return
			}
			var status *StatusError
			require.ErrorAs(t, err, &status)
			require.Equal(t, tc.status, status.Code)
			require.NotErrorIs(t, err, ErrInvalidReply)
			require.NotContains(t, err.Error(), "private")
		})
	}
	require.Zero(t, redirects.Load())
}

func TestVerifierReportsDeadlineInsideReply(t *testing.T) {
	c := testCalibration()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "{")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	v, err := newVerifier(testModel, server.URL, "", &c, 1, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err = v.Verify(ctx, Batch{Pairs: []Pair{{Claim: "事実", Body: "Fact"}}, Claims: [][]int{{0}}})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestVerifierWithoutConnectionKeepsAddressPrivate(t *testing.T) {
	c := testCalibration()
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	v, err := newVerifier(testModel, server.URL, "", &c, 1, nil)
	require.NoError(t, err)
	_, err = v.Verify(t.Context(), Batch{Pairs: []Pair{{Claim: "事実", Body: "Fact"}}, Claims: [][]int{{0}}})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrInvalidReply)
	require.NotContains(t, err.Error(), "127.0.0.1")
}

func TestVerifierCancelsRequest(t *testing.T) {
	c := testCalibration()
	started, ended := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
		close(ended)
	}))
	defer server.Close()
	v, err := newVerifier(testModel, server.URL, "", &c, 1, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errs := make(chan error, 1)
	go func() {
		_, err := v.Verify(ctx, Batch{Pairs: []Pair{{Claim: "事実", Body: "Fact"}}, Claims: [][]int{{0}}})
		errs <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("verifier did not receive the request")
	}
	cancel()
	require.ErrorIs(t, <-errs, context.Canceled)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("verifier request survived cancellation")
	}
}

func TestVerifierWithoutCalibrationDoesNotSendData(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	v, err := New(testModel, server.URL, "", "", 1)
	require.NoError(t, err)
	statuses, err := v.Verify(t.Context(), Batch{Pairs: []Pair{{Claim: "Statement", Body: "Evidence"}}, Claims: [][]int{{0}}})
	require.ErrorIs(t, err, ErrNotCalibrated)
	require.Equal(t, []Status{Unchecked}, statuses)
	require.Zero(t, calls.Load())
}

func TestVerifierCountsItsCalls(t *testing.T) {
	const valid = `{"model":"` + testModel + `","results":[{"claim_language":"ja","evidence_languages":["en"],"scores":null}]}`
	for _, tt := range []struct {
		name       string
		calibrated bool
		status     int
		body, want string
	}{
		{"completed", true, http.StatusOK, valid, `quarry_model_calls_total{purpose="citation_check",model="configured",result="completed"} 1`},
		{"busy", true, http.StatusTooManyRequests, `{}`, `quarry_model_calls_total{purpose="citation_check",model="configured",result="throttled"} 1`},
		{"refused", true, http.StatusBadRequest, `{}`, `quarry_model_calls_total{purpose="citation_check",model="configured",result="rejected"} 1`},
		{"broken", true, http.StatusInternalServerError, `{}`, `quarry_model_calls_total{purpose="citation_check",model="configured",result="failed"} 1`},
		{"nothing sent", false, http.StatusOK, valid, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			c := testCalibration()
			calibration := &c
			if !tt.calibrated {
				calibration = nil
			}
			v, err := newVerifier(testModel, server.URL, "", calibration, 1, nil)
			require.NoError(t, err)
			service := metrics.NewService(nil)
			_, err = v.Verify(metrics.WithService(t.Context(), service), Batch{Pairs: []Pair{{Claim: "事実", Body: "Fact"}}, Claims: [][]int{{0}}})
			require.Equal(t, tt.name != "completed", err != nil, "%v", err)
			var text strings.Builder
			require.NoError(t, service.Registry.WriteText(&text))
			samples := ""
			for line := range strings.Lines(text.String()) {
				if strings.HasPrefix(line, "quarry_model_") {
					samples += strings.TrimSpace(line)
				}
			}
			require.Equal(t, tt.want, samples)
		})
	}
}
