package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// memoryDocument is one document of the in-memory service.
type memoryDocument struct {
	ID, DocType, Content string
}

// memoryService answers the requests of the simulation from memory and records
// what it was asked. It stands in for http.DefaultTransport, so no request
// leaves the process.
type memoryService struct {
	mu         sync.Mutex
	policy     string
	docs       map[string]memoryDocument
	hosts      map[string]bool
	deletes    []string
	failQuery  bool
	deleteCode map[string]int
	// refuse answers a deletion with its status instead of deleting, when it
	// returns one.
	refuse    func(memoryDocument) int
	listCode  int
	listPages int
	ingests   int
	// onQuery runs when a query arrives.
	onQuery func()
	// onIngest runs when the service has stored a document and not yet answered.
	onIngest func()
	// afterList is a document that another client uploads after the listing, and
	// inFlight answers every duplicate as the service does while it processes it.
	afterList *memoryDocument
	inFlight  bool
}

func newMemoryService(t *testing.T, policy string) *memoryService {
	t.Helper()
	f := &memoryService{policy: policy, docs: map[string]memoryDocument{}, hosts: map[string]bool{}, deleteCode: map[string]int{}}
	original := http.DefaultTransport
	http.DefaultTransport = f
	t.Cleanup(func() { http.DefaultTransport = original })
	return f
}

func (f *memoryService) remaining() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.docs))
	for id := range f.docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// seed adds a document that exists before the run and returns its ID.
func (f *memoryService) seed(content, docType string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := uuid.NewString()
	f.docs[id] = memoryDocument{ID: id, DocType: docType, Content: content}
	return id
}

func (f *memoryService) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	f.serve(rec, req)
	// A canceled request loses the answer, and the service keeps what it stored.
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *memoryService) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts[r.URL.Host] = true
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/health":
		reply(w, 200, map[string]string{"status": "ok", "pinecone": "ok", "neon": "ok", "s3": "ok"})
	case r.Method == http.MethodPost && path == "/ingest" && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/"):
		reply(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported", "message": "type"})
	case r.Method == http.MethodPost && path == "/ingest":
		var in struct{ Content, DocType string }
		in.Content, in.DocType = decodeIngest(r)
		f.ingests++
		if f.policy != "off" {
			for _, d := range f.docs {
				if d.Content == in.Content && f.inFlight {
					reply(w, http.StatusAccepted, map[string]string{"document_id": d.ID, "status": "processing"})
					return
				}
				if d.Content == in.Content {
					reply(w, http.StatusOK, map[string]string{"document_id": d.ID, "status": "already_ingested"})
					return
				}
			}
		}
		id := uuid.NewString()
		f.docs[id] = memoryDocument{ID: id, DocType: in.DocType, Content: in.Content}
		if f.onIngest != nil {
			f.onIngest()
		}
		reply(w, http.StatusAccepted, map[string]string{"document_id": id, "status": "processing"})
	case r.Method == http.MethodGet && path == "/documents":
		f.list(w, r)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/documents/"):
		id := strings.TrimPrefix(path, "/documents/")
		if code := f.deleteCode[id]; code != 0 {
			reply(w, code, map[string]string{"error": "refused", "message": "refused"})
			return
		}
		doc, ok := f.docs[id]
		if !ok {
			reply(w, 404, map[string]string{"error": "not_found", "message": "document not found"})
			return
		}
		if f.refuse != nil {
			if code := f.refuse(doc); code != 0 {
				reply(w, code, map[string]string{"error": "internal", "message": "storage unavailable"})
				return
			}
		}
		delete(f.docs, id)
		f.deletes = append(f.deletes, id)
		reply(w, 200, map[string]any{"deleted": true, "doc_id": id})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/file"):
		reply(w, 404, map[string]string{"error": "not_found", "message": "no file stored"})
	case r.Method == http.MethodPost && path == "/query":
		f.query(w, r)
	default:
		reply(w, 404, map[string]string{"error": "not_found", "message": path})
	}
}

func decodeIngest(r *http.Request) (content, docType string) {
	var in struct {
		Content string `json:"content"`
		DocType string `json:"doc_type"`
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &in)
	return in.Content, in.DocType
}

func (f *memoryService) list(w http.ResponseWriter, r *http.Request) {
	if f.listCode != 0 {
		reply(w, f.listCode, map[string]string{"error": "unauthorized", "message": "invalid or missing credentials"})
		return
	}
	f.listPages++
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	after := r.URL.Query().Get("after")
	ids := make([]string, 0, len(f.docs))
	for id := range f.docs {
		if id > after {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var next any
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
		next = ids[len(ids)-1]
	}
	page := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		page = append(page, map[string]string{"document_id": id})
	}
	if next == nil && f.afterList != nil {
		f.docs[f.afterList.ID] = *f.afterList
	}
	reply(w, 200, map[string]any{"documents": page, "count": len(page), "next_after": next})
}

func (f *memoryService) query(w http.ResponseWriter, r *http.Request) {
	if f.onQuery != nil {
		f.onQuery()
	}
	if f.failQuery {
		reply(w, 500, map[string]string{"error": "internal", "message": "boom"})
		return
	}
	var in struct {
		Filter string `json:"filter_doc_type"`
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &in)
	chunks := []map[string]any{}
	ids := make([]string, 0, len(f.docs))
	for id := range f.docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for i, id := range ids {
		d := f.docs[id]
		if in.Filter == "" || d.DocType == in.Filter {
			chunks = append(chunks, map[string]any{"doc_id": id, "doc_type": d.DocType, "score": 0.9 - float64(i)/100, "text": d.Content})
		}
	}
	reply(w, 200, map[string]any{"answer": "answer", "mode": "GLOBAL", "chunks_used": len(chunks), "scored_chunks": chunks})
}
