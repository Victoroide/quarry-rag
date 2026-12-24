package ocr

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/stretchr/testify/require"
)

type scanFile struct {
	content []byte
	pages   int
	err     error
}

func (f scanFile) WaitingScan(context.Context, domain.Job) (file []byte, pages int, err error) {
	return f.content, f.pages, f.err
}

// tikaServer answers like Tika 4 and gives a client for it.
func tikaServer(t *testing.T, pages int, answer http.HandlerFunc) *Tika {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	return NewTika(server.URL+"/base/", 5*time.Second, 1, scanFile{content: []byte("%PDF scan"), pages: pages})
}

// tikaPages is the XHTML of Tika 4.3.0 for recognized pages.
func tikaPages(pages ...string) string {
	var body strings.Builder
	for _, page := range pages {
		body.WriteString(`<div class="page"><div class="ocr">` + page + "\n</div>\n\n</div>\n")
	}
	return `<html xmlns="http://www.w3.org/1999/xhtml"><head><meta name="xmpTPg:NPages" content="1" /><title></title></head><body>` + body.String() + `</body></html>`
}

func tikaAnswer(content string, extra map[string]any) http.HandlerFunc {
	return func(rw http.ResponseWriter, _ *http.Request) {
		answer := map[string]any{"Content-Type": "application/pdf", "tk:content": content, "pdf:chars-per-page": []string{"0", "0"}}
		for key, value := range extra {
			answer[key] = value
		}
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(answer)
	}
}

func readScan(t *testing.T, tika *Tika) (string, error) {
	t.Helper()
	return tika.Extract(t.Context(), domain.Job{Document: domain.Document{ID: "doc"}})
}

func TestTikaRequest(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	var got *http.Request
	var body []byte
	tika := tikaServer(t, 2, func(rw http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		tikaAnswer(tikaPages("First &amp; page\n\nof the contract", "Second page &lt;2&gt;"), nil)(rw, r)
	})
	text, err := readScan(t, tika)
	require.NoError(t, err)
	require.Equal(t, "First & page\n\nof the contract"+domain.SlideBreak+"Second page <2>", text)
	require.Equal(t, http.MethodPut, got.Method)
	require.Equal(t, "/base/tika/json/xml", got.URL.Path)
	require.Equal(t, "%PDF scan", string(body))
	require.EqualValues(t, 9, got.ContentLength)
	require.Equal(t, http.Header{"Content-Type": {"application/pdf"}, "Content-Length": {"9"}, "Accept-Encoding": {"identity"}}, got.Header)
	require.Nil(t, tika.client.Transport.(*http.Transport).Proxy)
}

func TestTikaReadsOnlyThePages(t *testing.T) {
	content := strings.Replace(tikaPages("Text of the page", "", "Third page"), "</body>",
		`<ul><li>BOOKMARK</li></ul><div source="attachment" class="embedded" id="note.txt" /><p>ATTACHED secret</p></body>`, 1)
	content = strings.Replace(content, "Third page", `<p>Third</p><div class="embedded" id="image.png"><p>INSIDE</p></div><p>page<br />with lines</p>`, 1)
	text, err := readScan(t, tikaServer(t, 3, tikaAnswer(content, nil)))
	require.NoError(t, err)
	require.Equal(t, "Text of the page"+domain.SlideBreak+domain.SlideBreak+"Third\npage\nwith lines", text)
	sections := domain.SlideSections(text)
	require.Len(t, sections, 2)
	require.Equal(t, 3, sections[1].Page, "an empty page keeps its number")
}

// Tika names an attached file in an empty element and writes its text after it, with the pages of an attached PDF.
func TestTikaLeavesOutAttachedFiles(t *testing.T) {
	const (
		attached  = `<div source="attachment" class="embedded" id="other.pdf" />`
		annotated = `<div source="annotationFileAttachment" class="embedded" id="other.pdf" />`
		note      = `<div class="annotation"><div class="annotationContents">note</div></div>`
		pdf       = `<div class="page"><div class="ocr">ATTACHED first</div></div><div class="page"><p>ATTACHED second</p></div>`
	)
	recognized := func(text string) string { return `<div class="ocr">` + text + `</div>` }
	document := `<html><body><div class="page">` + recognized("First page") + `</div><div class="page">` + recognized("Second page") + `</div></body></html>`
	for name, content := range map[string]string{
		"PDF of the document":     strings.Replace(document, "</body>", attached+pdf+attached+"<p>ATTACHED text</p></body>", 1),
		"PDF of a page":           strings.Replace(document, recognized("First page"), annotated+pdf+note+recognized("First page"), 1),
		"text of a page":          strings.Replace(document, recognized("First page"), annotated+"<p>ATTACHED text</p>"+note+recognized("First page"), 1),
		"two pictures of a page":  strings.Replace(document, recognized("Second page"), annotated+recognized("ATTACHED one")+annotated+recognized("ATTACHED two")+note+recognized("Second page"), 1),
		"nothing after the pages": document,
	} {
		t.Run(name, func(t *testing.T) {
			text, err := readScan(t, tikaServer(t, 2, tikaAnswer(content, nil)))
			require.NoError(t, err)
			require.Equal(t, "First page"+domain.SlideBreak+"Second page", text)
		})
	}
}

func TestTikaAnswersThatStoreNoText(t *testing.T) {
	timeout := "org.apache.tika.exception.TikaTimeoutException: requested=1500ms SECRET"
	full := tikaPages("Page one of the scan", "Page two of the scan")
	status := func(code int, body string, header ...string) http.HandlerFunc {
		return func(rw http.ResponseWriter, _ *http.Request) {
			for i := 0; i+1 < len(header); i += 2 {
				rw.Header().Set(header[i], header[i+1])
			}
			rw.WriteHeader(code)
			_, _ = io.WriteString(rw, body)
		}
	}
	const own = `{"status":"UNSPECIFIED_CRASH","message":"SECRET words of the document"}`
	for name, tc := range map[string]struct {
		answer                    http.HandlerFunc
		reason                    string
		permanent, away, lastSoon bool
		is                        error
	}{
		"no text":              {answer: tikaAnswer(tikaPages("", " | "), nil), is: ErrNoText, permanent: true},
		"file ended a process": {answer: status(503, own, "Retry-After", "5"), reason: "stopped while it read the file (status 503)", lastSoon: true},
		"gateway":              {answer: status(503, "<html>no healthy upstream SECRET</html>"), reason: "status 503", away: true},
		"bad gateway":          {answer: status(502, own), reason: "status 502", away: true},
		"gateway timeout":      {answer: status(504, ""), reason: "status 504", away: true},
		"busy":                 {answer: status(429, own, "Retry-After", "7"), is: domain.ErrUpstreamThrottled},
		"refused 400":          {answer: status(400, own), reason: "refused the file (status 400)", permanent: true},
		"refused 413":          {answer: status(413, own), reason: "refused the file (status 413)", permanent: true},
		"refused 415":          {answer: status(415, own), reason: "refused the file (status 415)", permanent: true},
		"refused 422":          {answer: status(422, own), reason: "refused the file (status 422)", permanent: true},
		"wrong address":        {answer: status(404, "SECRET"), reason: "answered with status 404"},
		"not allowed":          {answer: status(401, "SECRET"), reason: "answered with status 401"},
		"server error":         {answer: status(500, own), reason: "answered with status 500"},
		"redirect":             {answer: status(302, "", "Location", "/elsewhere"), reason: "answered with status 302"},
		"time, page":           {answer: tikaAnswer(tikaPages("Page one of the scan", ""), map[string]any{"tk:exception:warn": []string{timeout}, "tk:exception:container-exception": "TikaException SECRET"}), reason: "ran out of time; pages without text: 2", lastSoon: true},
		"time, document":       {answer: tikaAnswer(tikaPages("Page one of the scan", ""), map[string]any{"tk:task-deadline-reached": "true"}), reason: "ran out of time; pages without text: 2", lastSoon: true},
		"broken file":          {answer: tikaAnswer("", map[string]any{"tk:exception:container-exception": "TikaException SECRET"}), reason: "reported an error in the file", permanent: true},
		"page not read":        {answer: tikaAnswer(tikaPages("Page one of the scan", ""), map[string]any{"tk:exception:warn": "TikaException SECRET"}), reason: "reported an error in the file; pages without text: 2", permanent: true},
		"time, no text":        {answer: status(200, `{"tk:task-deadline-reached":"true"}`), reason: "ran out of time", lastSoon: true},
		"page not drawn":       {answer: tikaAnswer(full, map[string]any{"tk:rendering:failed-page": "2"}), reason: "reported an error in the file", permanent: true},
		"pages left out":       {answer: tikaAnswer(full, map[string]any{"tk:ocr-warnings": []string{"skipped:max-pages"}}), reason: "reported an error in the file", permanent: true},
		"text cut":             {answer: tikaAnswer(full, map[string]any{"tk:write-limit-reached": true}), reason: "reported an error in the file", permanent: true},
		"a page is missing":    {answer: tikaAnswer(tikaPages("Page one of the scan"), nil), reason: "returned 1 of 2 pages", permanent: true},
		"a page too many":      {answer: tikaAnswer(tikaPages("Page one", "Page two", "Page three"), nil), reason: "returned 3 of 2 pages", permanent: true},
		"cut XHTML":            {answer: tikaAnswer(full[:len(full)-20], nil), reason: "answer is not readable"},
		"deep XHTML":           {answer: tikaAnswer(tikaPages(strings.Repeat("<b>", 70)+"x"+strings.Repeat("</b>", 70), ""), nil), reason: "answer is not readable"},
		"not JSON":             {answer: status(200, "<html>SECRET log in</html>"), reason: "answer is not readable"},
		"cut JSON":             {answer: status(200, `{"tk:content":"<html>`), reason: "answer is not readable"},
		"too much text":        {answer: tikaAnswer(tikaPages(strings.Repeat("word ", 200_001), "x"), nil), is: ErrTextLimit, permanent: true},
		"too large an answer":  {answer: tikaAnswer(full, map[string]any{"other": strings.Repeat("a", 9<<20)}), is: ErrTextLimit, permanent: true},
		"large packed answer": {answer: func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Encoding", "gzip")
			packed, _ := gzip.NewWriterLevel(rw, gzip.BestSpeed)
			_, _ = io.CopyN(packed, zeros{}, 9<<20)
			_ = packed.Close()
		}, reason: "answer is not readable"},
		"large headers": {answer: status(200, "{}", "X-Large", strings.Repeat("a", 70<<10)), reason: "no answer from the text recognition server"},
	} {
		t.Run(name, func(t *testing.T) {
			text, err := readScan(t, tikaServer(t, 2, tc.answer))
			require.Empty(t, text)
			require.Error(t, err)
			if tc.is != nil {
				require.ErrorIs(t, err, tc.is)
			} else {
				require.ErrorContains(t, err, tc.reason)
				require.Contains(t, err.Error(), "ocr: ")
			}
			require.Equal(t, tc.permanent, errors.Is(err, domain.ErrPermanent), "permanent")
			require.Equal(t, tc.away, outage.Away(err), "away")
			require.Equal(t, tc.lastSoon, errors.Is(err, ErrHardScan), "second attempt is the last")
			shown := fmt.Sprintf("%v %+v", err, err)
			require.NotContains(t, shown, "SECRET")
			require.NotContains(t, shown, "127.0.0.1")
		})
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestTikaIsBusyForTheTimeItNames(t *testing.T) {
	for header, want := range map[string]time.Duration{"7": 7 * time.Second, "": 0, "soon": 0} {
		_, err := readScan(t, tikaServer(t, 2, func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Retry-After", header)
			rw.WriteHeader(http.StatusTooManyRequests)
		}))
		require.Equal(t, want, domain.ThrottledWait(err))
	}
}

func TestTikaConnectionThatEnds(t *testing.T) {
	t.Run("nothing listens", func(t *testing.T) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		tika := NewTika("http://"+address, time.Second, 1, scanFile{content: []byte("x"), pages: 1})
		_, err = readScan(t, tika)
		require.True(t, outage.Away(err))
		require.NotContains(t, err.Error(), address)
		require.True(t, outage.Away(tika.Check(t.Context())))
	})
	t.Run("cut before and in the answer", func(t *testing.T) {
		for _, begun := range []bool{false, true} {
			_, err := readScan(t, tikaServer(t, 1, func(rw http.ResponseWriter, _ *http.Request) {
				if begun {
					rw.Header().Set("Content-Length", "1000")
					_, _ = io.WriteString(rw, `{"tk:content":"`)
					rw.(http.Flusher).Flush()
				}
				connection, _, hijackErr := rw.(http.Hijacker).Hijack()
				if hijackErr == nil {
					_ = connection.Close()
				}
			}))
			require.True(t, outage.Away(err), "begun: %v, %v", begun, err)
			require.NotErrorIs(t, err, domain.ErrPermanent)
		}
	})
	t.Run("hangs", func(t *testing.T) {
		stop := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-stop
		}))
		t.Cleanup(func() { close(stop); server.Close() })
		tika := NewTika(server.URL, 100*time.Millisecond, 1, scanFile{content: []byte("x"), pages: 1})
		_, err := readScan(t, tika)
		require.ErrorContains(t, err, "did not answer within OCR_TIMEOUT")
		require.True(t, outage.Away(err), "the check of the server decides")
		require.ErrorIs(t, err, ErrHardScan)
	})
	t.Run("the service stops", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		tika := tikaServer(t, 1, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // Only then does the server notice that the client has gone.
			cancel()
			<-r.Context().Done()
		})
		_, err := tika.Extract(ctx, domain.Job{})
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, outage.Away(err))
	})
}

func TestTikaFollowsNoRedirect(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	tika := tikaServer(t, 1, func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, other.URL, http.StatusTemporaryRedirect)
	})
	_, err := readScan(t, tika)
	require.ErrorContains(t, err, "status 307")
	require.NoError(t, tika.Check(t.Context()), "any answer shows that a server is there")
	require.Zero(t, elsewhere.Load())
}

func TestTikaCheck(t *testing.T) {
	var path string
	tika := tikaServer(t, 1, func(rw http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		_, _ = io.WriteString(rw, "Apache Tika 4.3.0")
	})
	require.NoError(t, tika.Check(t.Context()))
	require.Equal(t, "GET /base/version", path)

	require.True(t, outage.Away(tikaServer(t, 1, func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(503) }).Check(t.Context())))

	sent := make(chan int64, 1)
	endless := tikaServer(t, 1, func(rw http.ResponseWriter, _ *http.Request) {
		n, _ := io.CopyN(rw, zeros{}, 64<<20)
		sent <- n
	})
	require.NoError(t, endless.Check(t.Context()))
	require.Less(t, <-sent, int64(64<<20), "it stops reading")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTikaCheckHasATimeLimitOfItsOwn(t *testing.T) {
	tika := NewTika("http://127.0.0.1:1", time.Hour, 1, scanFile{content: []byte("x"), pages: 1})
	var left time.Duration
	tika.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		deadline, _ := r.Context().Deadline()
		left = time.Until(deadline)
		return nil, io.ErrUnexpectedEOF
	})
	require.Error(t, tika.Check(t.Context()))
	require.InDelta(t, 5*time.Second, left, float64(time.Second))
	_, err := readScan(t, tika)
	require.Error(t, err)
	require.InDelta(t, time.Hour, left, float64(time.Second))
}

func TestTikaWithoutTheFile(t *testing.T) {
	for _, want := range []error{domain.Permanent(domain.ErrScanMissing), domain.ErrJobNotOwned} {
		tika := NewTika("http://127.0.0.1:1", time.Second, 1, scanFile{err: want})
		_, err := readScan(t, tika)
		require.ErrorIs(t, err, want)
		require.False(t, outage.Away(err))
	}
}
