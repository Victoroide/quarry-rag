package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/stretchr/testify/require"
)

// queryInBothModes serves a query in service mode and in grants mode, and passes
// on how many provider calls the grants mode made.
func queryInBothModes(t *testing.T, request func(*testing.T) *http.Request, check func(*testing.T, *httptest.ResponseRecorder, int)) {
	t.Helper()
	t.Run("service", func(t *testing.T) {
		rec := httptest.NewRecorder()
		validationQueryHandler(10)(rec, request(t))
		check(t, rec, 0)
	})
	t.Run("grants", func(t *testing.T) {
		rig := newGrantRig(t, domain.GrantScopeMembership, nil)
		sent := request(t)
		r, cancel := rig.request(t.Context(), userA1, "", acceptJSON, time.Time{})
		defer cancel()
		rec := httptest.NewRecorder()
		rig.handler.ServeHTTP(rec, sent.WithContext(r.Context()))
		check(t, rec, rig.providerCalls())
	})
}

func TestDamagedJSONTextIsRefused(t *testing.T) {
	const notUTF8 = " must be valid UTF-8"
	long := strings.Repeat("a", 5000)
	for name, tc := range map[string]struct{ fields, message string }{
		"content":                        {`"content":"caf` + "\xe9" + `"`, "content" + notUTF8},
		"content, cut character":         {`"content":"caf` + "\xc3" + `"`, "content" + notUTF8},
		"content, encoded surrogate":     {`"content":"` + "\xed\xa0\x80" + `"`, "content" + notUTF8},
		"content, overlong":              {`"content":"` + "\xc0\xaf" + `"`, "content" + notUTF8},
		"content, late":                  {`"content":"` + long + "\xe9" + long + `"`, "content" + notUTF8},
		"content, after a surrogate":     {`"content":"\ud83d` + long + "\xe9" + `"`, "content" + notUTF8},
		"document type":                  {`"content":"a","doc_type":"` + "\xe9" + `"`, "doc_type" + notUTF8},
		"document type, long":            {`"content":"a","doc_type":"` + strings.Repeat(" ", 5000) + "\xe9" + `"`, "doc_type" + notUTF8},
		"document ID":                    {`"content":"a","document_id":"` + "\xe9" + `"`, "document_id" + notUTF8},
		"document ID, long":              {`"content":"a","document_id":"` + long + "\xe9" + `"`, "document_id" + notUTF8},
		"metadata value":                 {`"content":"a","metadata":{"city":"M` + "\xe1" + `laga"}`, "metadata" + notUTF8},
		"metadata name":                  {`"content":"a","metadata":{"a` + "\xf1" + `o":1}`, "metadata" + notUTF8},
		"metadata, nested name":          {`"content":"a","metadata":{"a":[{"` + "\xe9" + `":1}]}`, "metadata" + notUTF8},
		"metadata, two names become one": {`"content":"a","metadata":{"` + "\xe1" + `":1,"` + "\xe9" + `":2}`, "metadata" + notUTF8},
		"field name":                     {`"content":"a","caf` + "\xe9" + `":1`, "a field name" + notUTF8},
		"syntax error in the same text":  {`"content":"\ud83d` + long + `\q"`, "invalid JSON body"},
	} {
		t.Run("ingest/"+name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedJSON(t, `{`+tc.fields+`}`) }, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, authorized int) {
				requireLimitMessage(t, rec, tc.message)
				require.Empty(t, accepted)
				require.Zero(t, authorized)
			})
		})
	}
	for name, tc := range map[string]struct{ fields, message string }{
		"query":             {`"query":"caf` + "\xe9" + `"`, "query" + notUTF8},
		"filter":            {`"query":"a","filter_doc_type":"` + "\xe9" + `"`, "filter_doc_type" + notUTF8},
		"allowed documents": {`"query":"a","allowed_document_ids":["` + "\xe9" + `"]`, "allowed_document_ids" + notUTF8},
	} {
		t.Run("query/"+name, func(t *testing.T) {
			queryInBothModes(t, func(t *testing.T) *http.Request { return validationJSONRequest(t, "/query", `{`+tc.fields+`}`) }, func(t *testing.T, rec *httptest.ResponseRecorder, calls int) {
				requireLimitMessage(t, rec, tc.message)
				require.Zero(t, calls)
			})
		})
	}
	t.Run("metadata of an upload", func(t *testing.T) {
		ingestInBothModes(t, metadataRequest(true, "", `{"`+"\xe1"+`":1}`), func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
			requireLimitMessage(t, rec, "metadata"+notUTF8)
			require.Empty(t, accepted)
		})
	})
}

// An escaped surrogate without its pair is valid JSON. Clients that cut a text at
// a fixed length send it, so it becomes U+FFFD wherever a text is accepted.
func TestUnpairedSurrogateIsReplaced(t *testing.T) {
	const window = jsonWindowBytes
	for sent, want := range map[string]string{
		`cut \ud83d`:         "cut \ufffd",
		`\udce9 cut`:         "\ufffd cut",
		`\ud83d\uD83D\ude00`: "\ufffd😀",
		`\ude00\ud83d`:       "\ufffd\ufffd",
		strings.Repeat("a", window-4) + `\ud83d` + strings.Repeat("b", window): strings.Repeat("a", window-4) + "\ufffd" + strings.Repeat("b", window),
	} {
		accepted := func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, metadata map[string]any) {
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			require.Len(t, accepted, 1)
			for name, value := range metadata {
				require.Equal(t, value, accepted[0].Document.Metadata[name])
			}
		}
		metadata := `{"note":"` + sent + `","` + sent + `":[{"` + sent + `":"` + sent + `"}]}`
		stored := map[string]any{"note": want, want: []any{map[string]any{want: want}}}
		ingestInBothModes(t, func(t *testing.T) *http.Request {
			return ownedJSON(t, `{"content":"`+sent+`","metadata":`+metadata+`}`)
		}, func(t *testing.T, rec *httptest.ResponseRecorder, requests []domain.AcceptRequest, _ int) {
			accepted(t, rec, requests, stored)
			require.Equal(t, want, requests[0].Document.Content)
		})
		ingestInBothModes(t, metadataRequest(true, "", metadata), func(t *testing.T, rec *httptest.ResponseRecorder, requests []domain.AcceptRequest, _ int) {
			accepted(t, rec, requests, stored)
		})
	}
	ingestInBothModes(t, func(t *testing.T) *http.Request {
		return ownedJSON(t, `{"content":"a","doc_type":"cut \ud83d","collection":"\udce9 cut"}`)
	}, func(t *testing.T, rec *httptest.ResponseRecorder, requests []domain.AcceptRequest, _ int) {
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Equal(t, "cut \ufffd", requests[0].DocType)
		require.Equal(t, "\ufffd cut", requests[0].Collection)
	})
	for _, field := range []string{"query", "filter_doc_type", "collection"} {
		body := `{"answer_mode":"evidence","query":"archive","` + field + `":"cut \ud83d"}`
		if field == "query" {
			body = `{"answer_mode":"evidence","query":"archive \ud83d"}`
		}
		queryInBothModes(t, func(t *testing.T) *http.Request { return validationJSONRequest(t, "/query", body) }, func(t *testing.T, rec *httptest.ResponseRecorder, _ int) {
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", field, rec.Body.String())
		})
	}
}

// A refused request leaves no audit event, like every other invalid request.
func TestRefusedJSONRequestIsNotAudited(t *testing.T) {
	for _, tc := range []struct{ address, text string }{{"", "\xe9"}, {"?collection=x", "a"}} {
		audit := &auditMock{}
		rec := newOwnedHarness(t, WithIngestAudit(audit)).serve(validationJSONRequest(t, "/ingest"+tc.address, `{"content":"`+tc.text+`"}`))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, audit.events)

		rig := newGrantRigWith(t, domain.GrantScopeMembership, nil, nil, nil, WithQueryAudit(audit))
		sent := validationJSONRequest(t, "/query"+tc.address, `{"query":"`+tc.text+`"}`)
		r, cancel := rig.request(t.Context(), userA1, "", acceptJSON, time.Time{})
		rec = httptest.NewRecorder()
		rig.handler.ServeHTTP(rec, sent.WithContext(r.Context()))
		cancel()
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, audit.events)
	}
}

func TestFixtureRouteFollowsTheJSONRules(t *testing.T) {
	for _, tc := range []struct{ address, text, message string }{
		{"", "\xe9", "content must be valid UTF-8"},
		{"?document_id=", "a", "document_id must be sent in the JSON body"},
	} {
		store := &validationAcceptStore{}
		r := validationJSONRequest(t, "/evaluation/fixtures"+tc.address, `{"content":"`+tc.text+`"}`)
		r.Header.Set(evaluation.ReceiptHeader, "receipt")
		rec := httptest.NewRecorder()
		EvaluationFixtureIngestHandler(nil, store)(rec, r)
		requireLimitMessage(t, rec, tc.message)
		require.Empty(t, store.accepted)
	}
}

// Text that only looks damaged stays as it was sent.
func TestWholeJSONTextIsAccepted(t *testing.T) {
	for sent, want := range map[string]string{
		"caf\u00e9":           "café",
		`caf\u00e9`:           "café",
		"\ufffd":              "\ufffd",
		`\ufffd`:              "\ufffd",
		`\ud83d\ude00`:        "😀",
		`\\ud83d`:             `\ud83d`,
		"\uffff\U0010ffff":    "\uffff\U0010ffff",
		`\ud7ff\ue000`:        "\ud7ff\ue000",
		`a\u0000` + "\u00e9a": "aéa",
	} {
		ingestInBothModes(t, func(t *testing.T) *http.Request {
			return ownedJSON(t, `{"content":"`+sent+`","metadata":{"note":"`+strings.ReplaceAll(sent, `\u0000`, "")+`"}}`)
		}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			require.Equal(t, want, accepted[0].Document.Content)
			require.Equal(t, want, accepted[0].Document.Metadata["note"])
		})
	}
}

// The bytes of the body decide, not the charset that its type names.
func TestJSONCharsetHasNoEffect(t *testing.T) {
	for _, contentType := range []string{
		"application/json", "Application/JSON; Charset=UTF-8", `application/json; charset="utf-8"`, "application/json; charset=utf8", "application/json; version=1",
		"application/json; charset=us-ascii", "application/json; charset=ISO-8859-1", `application/json; charset=""`,
	} {
		for text, whole := range map[string]bool{"a": true, "caf\u00e9": true, "caf\xe9": false} {
			t.Run(fmt.Sprintf("%s/%q", contentType, text), func(t *testing.T) {
				typed := func(r *http.Request) *http.Request {
					r.Header.Set("Content-Type", contentType)
					return r
				}
				check := func(t *testing.T, rec *httptest.ResponseRecorder, field string) {
					if whole {
						require.Less(t, rec.Code, 300, rec.Body.String())
						return
					}
					requireLimitMessage(t, rec, field+" must be valid UTF-8")
				}
				ingestInBothModes(t, func(t *testing.T) *http.Request { return typed(ownedJSON(t, `{"content":"`+text+`"}`)) }, func(t *testing.T, rec *httptest.ResponseRecorder, _ []domain.AcceptRequest, _ int) {
					check(t, rec, "content")
				})
				queryInBothModes(t, func(t *testing.T) *http.Request {
					return typed(validationJSONRequest(t, "/query", `{"query":"`+text+`","answer_mode":"evidence"}`))
				}, func(t *testing.T, rec *httptest.ResponseRecorder, _ int) { check(t, rec, "query") })
			})
		}
	}
}

func TestBodyFieldInTheAddressIsRefused(t *testing.T) {
	type address struct{ query, field string }
	// Every field of the body, whatever its value, and nothing else.
	addresses := func(body any) []address {
		all := []address{
			{"", ""}, {"trace=1&utm_source=mail", ""}, {"content_hint=1", ""}, {"a=1;b=2", ""}, {"a=%zz", ""}, {"%zz=1", ""},
		}
		for field := range reflect.TypeOf(body).Fields() {
			name := jsonName(field)
			all = append(all, address{name + "=1", name}, address{"trace=1&" + name, name}, address{name + "=%zz", name},
				address{fmt.Sprintf("%%%02x%s=", name[0], name[1:]), name},
				address{strings.ToUpper(name) + "=1", ""})
		}
		return all
	}
	check := func(t *testing.T, rec *httptest.ResponseRecorder, field string, used int) {
		if field == "" {
			require.Less(t, rec.Code, 300, rec.Body.String())
			return
		}
		requireLimitMessage(t, rec, field+" must be sent in the JSON body")
		require.Zero(t, used)
	}
	for _, tc := range addresses(IngestRequest{}) {
		t.Run("ingest/"+tc.query, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				return validationJSONRequest(t, "/ingest?"+tc.query, `{"content":"a"}`)
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, authorized int) {
				check(t, rec, tc.field, len(accepted)+authorized)
			})
		})
	}
	for _, tc := range addresses(QueryRequest{}) {
		t.Run("query/"+tc.query, func(t *testing.T) {
			queryInBothModes(t, func(t *testing.T) *http.Request {
				return validationJSONRequest(t, "/query?"+tc.query, `{"query":"archive","answer_mode":"evidence"}`)
			}, func(t *testing.T, rec *httptest.ResponseRecorder, calls int) { check(t, rec, tc.field, calls) })
		})
	}
}

func TestShortTextFileIsAccepted(t *testing.T) {
	for _, text := range []string{"a", "ok", "ok, done.", "\xef\xbb\xbfok", "\xff\xfeo\x00k\x00", " 7 \n"} {
		ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedUpload(t, true, []byte(text)) }, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
			require.Equal(t, http.StatusAccepted, rec.Code, "%q: %s", text, rec.Body.String())
			require.Len(t, accepted, 1)
		})
	}
}
