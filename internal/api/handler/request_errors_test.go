package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

const (
	unsupportedTypeMessage = "unsupported file type; accepted formats: pdf, docx, doc, pptx, xlsx, txt, md, markdown, html, htm, csv, tsv, eml, odt, ods; text must be UTF-8 or BOM-marked UTF-16"
	notUTF8Text            = "caf\xe9 au lait, a text in Windows-1252"
)

func rawMultipartRequest(contentType, body string) func(*testing.T) *http.Request {
	return func(t *testing.T) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		return r
	}
}

func twoFilesRequest(t *testing.T) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, name := range []string{"first.txt", "second.txt"} {
		part, err := mw.CreateFormFile("file", name)
		require.NoError(t, err)
		_, err = part.Write([]byte(ownedBody))
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func requireAPIError(t *testing.T, rec *httptest.ResponseRecorder, status int, errType, message string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var body APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, APIError{Error: errType, Message: message}, body)
}

func TestUploadRefusalsNameTheCause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request func(*testing.T) *http.Request
		message string
	}{
		{"a repeated file", twoFilesRequest, "file field must be supplied exactly once"},
		{"a form without a boundary", rawMultipartRequest("multipart/form-data", "x"), "Content-Type multipart/form-data requires a boundary parameter"},
		{"a body that is not a form", rawMultipartRequest("multipart/form-data; boundary=xyz", "x"), "request body is not a valid multipart form"},
		{"a file name that is not UTF-8", func(t *testing.T) *http.Request {
			return ownedUploadFile(t, true, "r\xe9sum\xe9.txt", []byte(ownedBody))
		}, "file name must be valid UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ingestInBothModes(t, tc.request, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				requireAPIError(t, rec, http.StatusBadRequest, "validation", tc.message)
				require.Empty(t, accepted)
				require.NotContains(t, rec.Body.String(), "\xe9", "the answer never repeats the file name")
			})
		})
	}
}

func TestUploadWithoutAFilePartKeepsItsMessage(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	require.NoError(t, mw.WriteField("collection", "a"))
	require.NoError(t, mw.Close())
	ingestInBothModes(t, func(t *testing.T) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", bytes.NewReader(body.Bytes()))
		r.Header.Set("Content-Type", mw.FormDataContentType())
		return r
	}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
		requireAPIError(t, rec, http.StatusBadRequest, "validation", "file field is required")
		require.Empty(t, accepted)
	})
}

func TestUploadExtractionRefusalsNameTheCause(t *testing.T) {
	for _, tc := range []struct {
		name, file, message string
	}{
		{"an empty file", "", "file is empty"},
		{"a text that is not UTF-8", notUTF8Text, notUTF8Message(3)},
		{"a binary file", "\x89PNG\r\n\x1a\n\x00\x00", unsupportedTypeMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				return ownedUpload(t, true, []byte(tc.file))
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				require.Equal(t, http.StatusUnsupportedMediaType, rec.Code, rec.Body.String())
				require.JSONEq(t, `{"error":"extraction","message":"`+tc.message+`","code":"unsupported_type"}`, rec.Body.String())
				require.Empty(t, accepted)
			})
		})
	}
}

func notUTF8Message(offset int) string {
	return fmt.Sprintf("text is not valid UTF-8: the first byte that is not valid is at offset %d, counted from 0; convert the file to UTF-8, or to UTF-16 with a byte order mark; a text or table in windows-1252 is also read when the form field encoding names it", offset)
}

func TestUploadOfTextThatIsNotUTF8NamesTheFirstWrongByte(t *testing.T) {
	// Only the Latin-1 letter is wrong, far past the 8 KiB that detection reads.
	for _, tc := range []struct {
		name   string
		file   string
		offset int
	}{
		{"past the first 8 KiB", strings.Repeat("Strasse ", 2000) + "f\xfcr Stra\xdfe", 16001},
		{"in a block of the decoder", strings.Repeat("x", 40000) + "\xe9", 40000},
		{"in a file that a letter cut off", strings.Repeat("x", 9000) + "\xe4\xb8", 9000},
		{"after a byte order mark", "\xef\xbb\xbf" + strings.Repeat("x", 9000) + "\xe9", 9003},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				return ownedUpload(t, true, []byte(tc.file))
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				require.Equal(t, http.StatusUnsupportedMediaType, rec.Code, rec.Body.String())
				require.JSONEq(t, `{"error":"extraction","message":"`+notUTF8Message(tc.offset)+`","code":"unsupported_type"}`, rec.Body.String())
				require.NotContains(t, rec.Body.String(), "Strasse")
				require.Empty(t, accepted)
			})
		})
	}
}

func TestUploadOfAPageReadsItsDeclaredEncoding(t *testing.T) {
	older := "<html><head><meta charset=\"ISO-8859-1\"></head><body><p>" + strings.Repeat("Strasse ", 2000) + "f\xfcr Stra\xdfe, caf\xe9</p></body></html>"
	for _, name := range []string{"page.html", "page.HTM"} {
		t.Run("accepted "+name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				return ownedUploadFile(t, true, name, []byte(older))
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
				require.Len(t, accepted, 1)
				require.True(t, strings.HasSuffix(accepted[0].Document.Content, "f\u00fcr Stra\u00dfe, caf\u00e9</p></body></html>"))
				require.NotContains(t, accepted[0].Document.Content, "\uFFFD")
				require.Equal(t, "text", *accepted[0].Document.FileType)
			})
		})
	}
	other := "<meta charset=\"Shift_JIS\"><p>" + strings.Repeat("x", 9000) + "\x93\xfa\x96\x7b</p>"
	for name, want := range map[string]string{
		"page.html": "the page declares the encoding shift_jis, and its byte at offset 9029, counted from 0, cannot be read; pages are read as UTF-8, windows-1252 or ISO 8859-1; convert the page to UTF-8",
		"page.md":   notUTF8Message(9029),
	} {
		t.Run("refused "+name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				return ownedUploadFile(t, true, name, []byte(other))
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				require.Equal(t, http.StatusUnsupportedMediaType, rec.Code, rec.Body.String())
				require.JSONEq(t, `{"error":"extraction","message":"`+want+`","code":"unsupported_type"}`, rec.Body.String())
				require.Empty(t, accepted)
			})
		})
	}
}

func TestUploadOfAPageWithoutADeclarationNamesTheMetaElement(t *testing.T) {
	page := "<!doctype html><title>Preise</title><p>Gr\xf6\xdfe 5 \x80</p>"
	for name, want := range map[string]string{
		"page.html": "text is not valid UTF-8: the first byte that is not valid is at offset 41, counted from 0; convert the page to UTF-8, or declare windows-1252 in a meta element that ends within the first 1,024 bytes",
		"page.txt":  notUTF8Message(41),
	} {
		t.Run(name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				return ownedUploadFile(t, true, name, []byte(page))
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				require.Equal(t, http.StatusUnsupportedMediaType, rec.Code, rec.Body.String())
				require.JSONEq(t, `{"error":"extraction","message":"`+want+`","code":"unsupported_type"}`, rec.Body.String())
				require.Empty(t, accepted)
			})
		})
	}
}

func TestRequestFieldErrorsNameTheField(t *testing.T) {
	for _, tc := range []struct {
		name, body, message string
	}{
		{"a string for a number", `{"query":"a","max_chunks":"3"}`, "max_chunks must be an integer"},
		{"a fraction for an integer", `{"query":"a","max_chunks":1.5}`, "max_chunks must be an integer"},
		{"an object for an integer", `{"query":"a","max_chunks":{}}`, "max_chunks must be an integer"},
		{"a number for a string", `{"query":"a","mode":5}`, "mode must be a string"},
		{"an array for a string", `{"query":"a","collection":[]}`, "collection must be a string"},
		{"a string for a flag", `{"query":"a","include_citations":"yes"}`, "include_citations must be true or false"},
		{"a number in a list of strings", `{"query":"a","allowed_document_ids":[1]}`, "allowed_document_ids must be an array of strings"},
		{"a string for a list", `{"query":"a","allowed_document_ids":"x"}`, "allowed_document_ids must be an array of strings"},
		{"a mode that is not listed", `{"query":"a","answer_mode":"x"}`, "answer_mode must be generated or evidence"},
		{"a number for an answer mode", `{"query":"a","answer_mode":3}`, "answer_mode must be generated or evidence"},
		{"broken JSON", `{"query":`, "invalid JSON body"},
	} {
		t.Run("query "+tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", tc.body))
			requireAPIError(t, rec, http.StatusBadRequest, "validation", tc.message)
		})
	}
	for _, tc := range []struct {
		name, body, message string
	}{
		{"a number for the content", `{"content":5}`, "content must be a string"},
		{"a string for the metadata", `{"content":"` + ownedBody + `","metadata":"s"}`, "metadata must be an object"},
		{"an array for the metadata", `{"content":"` + ownedBody + `","metadata":[1]}`, "metadata must be an object"},
		{"an object for the document ID", `{"content":"` + ownedBody + `","document_id":{}}`, "document_id must be a string"},
		{"broken JSON", `{"content":`, "invalid JSON body"},
	} {
		t.Run("ingest "+tc.name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedJSON(t, tc.body) },
				func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
					requireAPIError(t, rec, http.StatusBadRequest, "validation", tc.message)
					require.Empty(t, accepted)
				})
		})
	}
}

func logLevels(t *testing.T, logs *bytes.Buffer) (levels []string) {
	t.Helper()
	for line := range bytes.Lines(logs.Bytes()) {
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record))
		levels = append(levels, record["level"].(string))
	}
	return levels
}

func TestCallerMistakesAreNotLoggedAsErrors(t *testing.T) {
	t.Run("an upload that is refused", func(t *testing.T) {
		logs := captureLeveledLogs(t)
		rec := httptest.NewRecorder()
		validationIngestHandler(&validationAcceptStore{})(rec, ownedUpload(t, true, []byte(notUTF8Text)))
		require.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
		require.Equal(t, []string{"INFO"}, logLevels(t, logs))
	})
	t.Run("a service failure", func(t *testing.T) {
		logs := captureLeveledLogs(t)
		rec := httptest.NewRecorder()
		writeExtractionError(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", http.NoBody), errors.New("child failed"))
		require.Equal(t, []string{"ERROR"}, logLevels(t, logs))
	})
	for _, tc := range []struct {
		name   string
		err    error
		status int
		level  string
	}{
		{"an expired credential", pipeline.ErrCredentialExpired, http.StatusUnauthorized, "INFO"},
		{"a denied read", domain.ErrReadDenied, http.StatusForbidden, "INFO"},
		{"a missing document set", domain.ErrDocumentSetNotFound, http.StatusNotFound, "INFO"},
		{"a query over the embedding limit", embeddinginput.ErrInputLimit, http.StatusBadRequest, "INFO"},
		{"an input over the model budget", pipeline.ErrSynthesisInputTooLarge, http.StatusRequestEntityTooLarge, "INFO"},
		{"a model failure", domain.ErrModelFailed, http.StatusBadGateway, "ERROR"},
		{"an unknown failure", errors.New("broken"), http.StatusInternalServerError, "ERROR"},
		{"a timeout", context.DeadlineExceeded, http.StatusGatewayTimeout, "ERROR"},
	} {
		t.Run("query "+tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			rec := httptest.NewRecorder()
			writeQueryError(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/query", http.NoBody), tc.err)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, []string{tc.level}, logLevels(t, logs))
		})
	}
}

func TestAStreamThatIsRefusedAfterItStartedIsNotLoggedAsAnError(t *testing.T) {
	for _, tc := range []struct {
		err   error
		level string
	}{{pipeline.ErrCredentialExpired, "INFO"}, {domain.ErrReadDenied, "INFO"}, {domain.ErrModelFailed, "ERROR"}} {
		logs := captureLeveledLogs(t)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/query", http.NoBody)
		stream := &queryStream{w: httptest.NewRecorder(), r: r, qc: &pipeline.QueryContext{}, started: true}
		stream.finish(t.Context(), tc.err)
		require.Equal(t, []string{tc.level}, logLevels(t, logs), tc.err)
	}
}

func TestUTF16TextWithAByteOrderMarkIsAccepted(t *testing.T) {
	text := []byte("\xff\xfe")
	for _, b := range []byte(ownedBody) {
		text = append(text, b, 0)
	}
	ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedUpload(t, true, text) },
		func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			require.Len(t, accepted, 1)
		})
}
