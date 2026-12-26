package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func buildDiagrams(root string) (result []diagram, err error) {
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rootFS.Close()) }()
	dirs, err := repositoryDirs(root, 3, directoryDescriptions)
	if err != nil {
		return nil, err
	}
	ds := []diagram{architecture(), dataModel(), operationsModel(), repositoryTree(dirs)}
	for i := range ds {
		d := &ds[i]
		path := filepath.Join("docs", "diagrams", "src", d.Name+".json")
		b, err := rootFS.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read placement %s: %w", path, err)
		}
		p, err := decodePlacement(b)
		if err != nil {
			return nil, fmt.Errorf("decode placement %s: %w", path, err)
		}
		d.W = p.Width
		d.H = p.Height
		d.Groups = p.Groups
		for j := range d.Nodes {
			n := &d.Nodes[j]
			pos, ok := p.Nodes[n.ID]
			if !ok {
				return nil, fmt.Errorf("%s has no placement for %s", d.Name, n.ID)
			}
			n.Box = pos
			if d.Name == "system-architecture" {
				n.Column = fmt.Sprint(math.Round((pos.X - 16) / 208))
				n.Row = fmt.Sprint(math.Round((pos.Y - 260) / 96))
				if pos.Y < 260 {
					n.Row = "entry"
				}
			}
			delete(p.Nodes, n.ID)
		}
		if len(p.Nodes) != 0 {
			return nil, fmt.Errorf("%s has obsolete placements: %v", d.Name, p.Nodes)
		}
	}
	return ds, nil
}

func architecture() diagram {
	d := diagram{Name: "system-architecture", Title: "Quarry service architecture", MaxW: 840, MaxH: 760,
		Description: "Quarry service architecture. The Go client and local stdio MCP server call the HTTP API. An optional MCP endpoint serves POST /mcp on a listener of its own and sends each tool call through the HTTP router with the credentials of its caller. Public probes serve GET /health, GET /livez and GET /readyz. Token-protected routes serve ingestion, queries and document operations, and the router also serves the token-protected GET /deletion-mode, which reads the deletion mode recorded in PostgreSQL. Ingestion normally extracts binary uploads in a sandbox, decodes text uploads in process, optionally saves originals in S3, and accepts documents and durable jobs in PostgreSQL. The ingestion processor claims a job, chunks text, embeds with Bedrock Titan V2, persists vectors in Pinecone, then completes the job and saves chunks in PostgreSQL. Queries decompose, route LOCAL or GLOBAL with Bedrock embeddings, retrieve scoped visible evidence from Pinecone, and synthesize with Bedrock Converse. A representative ingestion span flows through OpenTelemetry to optional OTLP and LangSmith exporters. Document handlers serve GET /documents, POST /documents/search, GET /documents/{doc_id}, GET /documents/{doc_id}/file, GET /documents/{doc_id}/text, PATCH /documents/{doc_id} and DELETE /documents/{doc_id}."}
	add := func(id, title string, lines ...string) {
		d.Nodes = append(d.Nodes, node{ID: id, Title: title, Lines: lines})
	}
	add("client", "API clients", "Go · MCP stdio or HTTP")
	add("router", "HTTP router", "ID · metrics · logs · auth", "GET /deletion-mode")
	add("probes", "Public probes", "GET /health", "GET /livez", "GET /readyz")
	add("documents", "Document handlers", "GET /", "POST /search", "GET /{doc_id}", "GET /{doc_id}/file", "GET /{doc_id}/text", "PATCH /{doc_id}", "DELETE /{doc_id}")
	d.Nodes[len(d.Nodes)-1].Prefix = "/documents"
	add("ingest", "IngestHandler", "POST /ingest")
	add("sandbox", "Extraction sandbox", "Binary uploads · isolation")
	add("s3", "Amazon S3", "Original files (optional)")
	add("postgres", "PostgreSQL", "Metadata · chunks · jobs")
	add("job", "ingest_jobs", "Durable queue")
	add("worker", "Ingestion processor", "Lease · retry · complete")
	add("chunk", "ChunkStage", "Text windows")
	add("embed", "EmbedStage", "Chunk embeddings")
	add("bedrock-ingest", "Bedrock embeddings", "Titan Text V2")
	add("persist", "PersistStage", "Default namespace")
	add("pinecone", "Pinecone", "Vector index")
	add("query", "QueryHandler", "POST /query")
	add("decompose", "DecomposeStage", "Multiple needs")
	add("route", "RoutingStage", "Embed · LOCAL / GLOBAL")
	add("retrieve", "RetrievalStage", "Scoped Pinecone search")
	add("synth", "SynthesisStage", "Grounded answer")
	add("converse", "Bedrock Converse", "Answer synthesis")
	add("tracing", "Trace export", "OpenTelemetry · OTLP", "LangSmith (optional)")
	add("evaluation", "Evaluation fixtures", "POST /", "GET /{doc_id}", "DELETE /{doc_id}")
	d.Nodes[len(d.Nodes)-1].Prefix = "/evaluation/fixtures"
	d.Description += " Opt-in fixture handlers accept, inspect and delete receipt-qualified documents."
	e := func(id, from, to string, points ...point) {
		d.Edges = append(d.Edges, edge{ID: id, From: from, To: to, Points: points})
	}

	e("client-router", "client", "router", point{200, 152}, point{224, 152})
	e("router-probes", "router", "probes", point{408, 152}, point{432, 152})
	e("router-documents", "router", "documents", point{368, 114}, point{368, 42}, point{732, 42}, point{732, 54})
	e("router-ingest", "router", "ingest", point{260, 190}, point{260, 240}, point{108, 240}, point{108, 260})
	e("router-query", "router", "query", point{316, 190}, point{316, 228}, point{524, 228}, point{524, 260})
	e("ingest-sandbox", "ingest", "sandbox", point{200, 288}, point{224, 288})
	e("ingest-s3", "ingest", "s3", point{108, 316}, point{108, 452})
	e("ingest-postgres", "ingest", "postgres", point{200, 300}, point{212, 300}, point{212, 468}, point{224, 468})
	e("evaluation-postgres", "evaluation", "postgres", point{316, 442}, point{316, 452})
	e("postgres-job", "postgres", "job", point{260, 508}, point{260, 528}, point{108, 528}, point{108, 548})
	e("job-worker", "job", "worker", point{200, 576}, point{224, 576})
	e("worker-postgres", "worker", "postgres", point{316, 548}, point{316, 508})
	e("worker-chunk", "worker", "chunk", point{316, 604}, point{316, 644})
	e("chunk-embed", "chunk", "embed", point{408, 672}, point{432, 672})
	e("embed-bedrock", "embed", "bedrock-ingest", point{524, 644}, point{524, 604})
	e("embed-persist", "embed", "persist", point{616, 672}, point{640, 672})
	e("persist-pinecone", "persist", "pinecone", point{732, 644}, point{732, 604})
	e("query-decompose", "query", "decompose", point{616, 288}, point{640, 288})
	e("decompose-route", "decompose", "route", point{684, 316}, point{684, 336}, point{420, 336}, point{420, 480}, point{432, 480})
	e("route-bedrock", "route", "bedrock-ingest", point{524, 508}, point{524, 548})
	e("route-retrieve", "route", "retrieve", point{616, 480}, point{640, 480})
	e("retrieve-pinecone", "retrieve", "pinecone", point{732, 508}, point{732, 548})
	e("retrieve-synth", "retrieve", "synth", point{732, 452}, point{732, 412})
	e("synth-converse", "synth", "converse", point{640, 384}, point{616, 384})
	e("worker-tracing", "worker", "tracing", point{280, 604}, point{280, 624}, point{108, 624}, point{108, 634})
	schedule(&d,
		[]string{"client-router", "router-ingest", "ingest-sandbox", "ingest-s3", "ingest-postgres", "postgres-job", "job-worker", "worker-chunk", "chunk-embed", "embed-bedrock", "embed-persist", "persist-pinecone", "worker-postgres"},
		[]string{"client-router", "router-query", "query-decompose", "decompose-route", "route-bedrock", "route-retrieve", "retrieve-pinecone", "retrieve-synth", "synth-converse"},
	)
	return d
}

const (
	schemaRowHeight = 18
	// schemaDivider is the line between the name of a table and the text of its first column.
	schemaDivider = 32
)

func schemaColumnBaseline(index int) float64 {
	return 48 + float64(index)*schemaRowHeight
}

func dataModel() diagram {
	d := diagram{Name: "database-schema", Title: "PostgreSQL document lifecycle", MaxW: 840, MaxH: 1330,
		Description: "PostgreSQL document lifecycle data model. The documents table holds an incarnation UUID. The chunks, document_fingerprints, ingest_jobs and document_pdf_extractions tables reference documents.id with cascading deletion. The source_uploads table journals original-file uploads and references documents.id with cascading deletion once acceptance links an upload. The waiting_scans table keeps the files of scans until their text is recognized and references documents.id with cascading deletion, and removed_scans notes the size of each removed file. The evaluation_fixtures table keeps receipt-qualified UUID reservations, and its active_document_id reference to documents.id restricts deletion until cleanup completes. PK denotes primary key and FK denotes foreign key. SQL types appear beside every column."}
	d.Nodes = []node{
		{ID: "documents", Title: "documents", Columns: []column{
			{"id", "UUID", "PK", ""}, {"content", "TEXT", "", ""}, {"metadata", "JSONB", "", ""}, {"status", "TEXT", "", ""}, {"chunk_count", "INTEGER", "", ""}, {"created_at", "TIMESTAMPTZ", "", ""}, {"file_name", "TEXT", "", ""}, {"file_type", "TEXT", "", ""}, {"s3_key", "TEXT", "", ""}, {"content_preview", "TEXT", "", ""}, {"doc_type", "TEXT", "", ""}, {"fingerprint", "TEXT", "", ""}, {"last_error", "TEXT", "", ""}, {"updated_at", "TIMESTAMPTZ", "", ""}, {"completed_at", "TIMESTAMPTZ", "", ""}, {"collection", "TEXT", "", ""}, {"text_source", "TEXT", "", ""}, {"content_dedup", "TEXT", "", ""},
			{"incarnation", "UUID", "", ""}, {"index_visibility", "TEXT", "", ""}, {"index_visibility_observed_at", "TIMESTAMPTZ", "", ""}, {"scoped_vectors", "BOOLEAN", "", ""},
			{"vector_attempt", "UUID", "", ""}, {"vector_incarnation_required", "BOOLEAN", "", ""},
			{"vector_mutation_deletes", "BOOLEAN", "", ""},
			{"vector_delete_uncertain", "BOOLEAN", "", ""},
			{"vector_mutation_pending", "BOOLEAN", "", ""}, {"vector_mutation_uncertain", "BOOLEAN", "", ""},
			{"vector_mutation_claim", "UUID", "", ""}, {"vector_mutation_until", "TIMESTAMPTZ", "", ""},
			{"untagged_since", "XID8", "", ""},
			{"text_extraction_version", "INTEGER", "", ""}, {"extraction_version", "INTEGER", "", ""},
			{"table_rows", "INTEGER", "", ""}, {"embedded_name", "TEXT", "", ""}}},
		{ID: "chunks", Title: "chunks", Columns: []column{{"id", "UUID", "PK", ""}, {"document_id", "UUID", "FK", "documents.id"}, {"chunk_index", "INTEGER", "", ""}, {"text", "TEXT", "", ""}, {"token_count", "INTEGER", "", ""}, {"created_at", "TIMESTAMPTZ", "", ""}, {"source_line_boundaries", "INTEGER[]", "", ""}, {"table_row_first", "INTEGER", "", ""}, {"table_row_last", "INTEGER", "", ""}, {"sheet_line", "TEXT", "", ""}, {"sheet_line_chunk", "INTEGER", "", ""}}},
		{ID: "document_fingerprints", Title: "document_fingerprints", Columns: []column{{"fingerprint", "TEXT", "PK", ""}, {"document_id", "UUID", "FK", "documents.id"}, {"created_at", "TIMESTAMPTZ", "", ""}}},
		{ID: "ingest_jobs", Title: "ingest_jobs", Columns: []column{{"document_id", "UUID", "PK/FK", "documents.id"}, {"state", "TEXT", "", ""}, {"attempts", "INTEGER", "", ""}, {"lease_owner", "TEXT", "", ""}, {"lease_until", "TIMESTAMPTZ", "", ""}, {"next_attempt_at", "TIMESTAMPTZ", "", ""}, {"last_error", "TEXT", "", ""}, {"created_at", "TIMESTAMPTZ", "", ""}, {"updated_at", "TIMESTAMPTZ", "", ""}, {"pdf_required", "BOOLEAN", "", ""}, {"pdf_claim_attempt", "INTEGER", "", ""}, {"lease_token", "UUID", "", ""}, {"layout_claim_attempt", "INTEGER", "", ""}}},
		{ID: "document_pdf_extractions", Title: "document_pdf_extractions", Columns: []column{{"document_id", "UUID", "PK/FK", "documents.id"}, {"profile", "TEXT", "", ""}, {"manifest", "JSONB", "", ""}, {"coverage", "TEXT", "", ""}, {"page_results", "JSONB", "", ""}, {"window_id", "UUID", "", ""}, {"started_at", "TIMESTAMPTZ", "", ""}, {"start_bound_at", "TIMESTAMPTZ", "", ""}, {"accepted_at", "TIMESTAMPTZ", "", ""}, {"manifest_extraction_version", "INTEGER", "", ""}}},
		{ID: "evaluation_fixtures", Title: "evaluation_fixtures", Columns: []column{
			{"document_id", "UUID", "PK", ""}, {"receipt", "UUID", "", ""}, {"incarnation", "UUID", "", ""}, {"active_document_id", "UUID", "FK", "documents.id"}, {"vector_identity", "TEXT", "", ""}}},
		{ID: "source_uploads", Title: "source_uploads", Columns: []column{
			{"id", "UUID", "PK", ""}, {"document_id", "UUID", "", ""}, {"collection", "TEXT", "", ""}, {"bucket", "TEXT", "", ""}, {"object_key", "TEXT", "", ""}, {"state", "TEXT", "", ""}, {"version_id", "TEXT", "", ""}, {"acknowledged_at", "TIMESTAMPTZ", "", ""}, {"write_state", "TEXT", "", ""}, {"created_at", "TIMESTAMPTZ", "", ""}, {"expires_at", "TIMESTAMPTZ", "", ""}, {"linked_document_id", "UUID", "FK", "documents.id"}, {"linked_at", "TIMESTAMPTZ", "", ""}, {"claim", "UUID", "", ""}, {"claim_until", "TIMESTAMPTZ", "", ""}, {"claimed_at", "TIMESTAMPTZ", "", ""}, {"checks", "INTEGER", "", ""}, {"last_checked_at", "TIMESTAMPTZ", "", ""}, {"next_check_at", "TIMESTAMPTZ", "", ""}, {"reason", "TEXT", "", ""}}},
		{ID: "waiting_scans", Title: "waiting_scans", Columns: []column{
			{"id", "UUID", "PK", ""}, {"document_id", "UUID", "FK", "documents.id"}, {"tenant_id", "UUID", "", ""}, {"pages", "INTEGER", "", ""}, {"stored_at", "TIMESTAMPTZ", "", ""}, {"started_at", "TIMESTAMPTZ", "", ""}, {"content", "BYTEA", "", ""}}},
		{ID: "removed_scans", Title: "removed_scans", Columns: []column{
			{"size", "BIGINT", "", ""}, {"tenant_id", "UUID", "", ""}, {"accepted", "BOOLEAN", "", ""}, {"started_at", "TIMESTAMPTZ", "", ""}, {"removed_at", "TIMESTAMPTZ", "", ""}}},
	}
	for _, v := range []struct {
		id, to, card  string
		x, sourceY, y float64
	}{
		{"documents-chunks", "chunks", "0..n", 462, 126, 138},
		{"documents-fingerprints", "document_fingerprints", "0..n", 450, 138, 381},
		{"documents-jobs", "ingest_jobs", "0..1", 438, 150, 462},
		{"documents-uploads", "source_uploads", "0..1", 426, 162, 939},
		{"documents-scans", "waiting_scans", "0..1", 390, 174, 1164},
	} {
		l := &label{Text: v.card, X: 489, Y: v.y - 14, Size: edgeLabelSize, Kind: "muted", Owner: v.id}
		d.Edges = append(d.Edges, edge{ID: v.id, From: "documents", To: v.to, Label: l, Points: []point{{356, v.sourceY}, {v.x, v.sourceY}, {v.x, v.y}, {494, v.y}}})
	}
	// These tables are below documents, so their lines return to the same column.
	for _, v := range []struct {
		id, to        string
		x, sourceY, y float64
	}{
		{"documents-evaluation", "evaluation_fixtures", 378, 186, 1074},
		{"documents-pdf-extractions", "document_pdf_extractions", 366, 198, 795},
	} {
		l := &label{Text: "0..1", X: 415, Y: v.y - 14, Size: edgeLabelSize, Kind: "muted", Owner: v.id}
		d.Edges = append(d.Edges, edge{ID: v.id, From: "documents", To: v.to, Label: l, Points: []point{{356, v.sourceY}, {v.x, v.sourceY}, {v.x, v.y}, {356, v.y}}})
	}
	schedule(&d, []string{"documents-chunks", "documents-fingerprints", "documents-jobs", "documents-pdf-extractions", "documents-evaluation", "documents-uploads", "documents-scans"})
	d.Labels = []label{{Text: "PK: primary key · FK: foreign key · 0..n: zero or more · 0..1: zero or one.", X: 16, Y: 1307, Size: sublabelSize, Kind: "muted"}}
	return d
}

func operationsModel() diagram {
	d := diagram{Name: "database-operations", Title: "PostgreSQL storage operations", MaxW: 840, MaxH: 1480,
		Description: "PostgreSQL storage operations data model. The document_deletions table stores receipts keyed by public document UUID independently of the live row, and document_deletion_activation stores the singleton activation timestamp. The vector_generations table records each vector target and its embedding profile, vector_generation_documents holds the per-document write ledger of a generation and references vector_generations.name, and vector_state records the active generation, the writer freeze, the maintenance writer barrier setting and any pending active cleanup reservation with its vector IDs and sender UUID. The vector_writer_operations table records maintenance reservations with the sender, process identity, pinned vector target, generation, provider dispatch state and release state, and vector_writer_operation_attempts records every provider request of a reservation with its namespace, outcome and request evidence and references vector_writer_operations.operation_id. The hosted_vector_manifests and hosted_vector_cleanups tables record write intents and retired vector tombstones independently of live document rows, so deletion and UUID reuse cannot drop pending vector cleanup, and hosted_vector_cleanups references hosted_vector_manifests.revision_id. Each documents row has a 0..1 hosted_vector_revisions row whose document_id foreign key references documents.id with cascading deletion and whose active_revision_id references hosted_vector_manifests.revision_id. PK denotes primary key and FK denotes foreign key. SQL types appear beside every column."}
	d.Nodes = []node{
		{ID: "documents-ref", Title: "documents.id", Lines: []string{"Document lifecycle"}},
		{ID: "document_deletions", Title: "document_deletions", Columns: []column{
			{"document_id", "UUID", "PK", ""}, {"incarnation", "UUID", "", ""}, {"kind", "TEXT", "", ""}, {"source_key", "TEXT", "", ""}, {"source_bucket", "TEXT", "", ""}, {"vector_mode", "TEXT", "", ""}, {"vector_index", "TEXT", "", ""}, {"vector_namespace", "TEXT", "", ""}, {"memory_owner", "UUID", "", ""}, {"step", "INTEGER", "", ""}, {"held", "BOOLEAN", "", ""}, {"finalized", "BOOLEAN", "", ""}, {"claim", "UUID", "", ""}, {"claim_until", "TIMESTAMPTZ", "", ""}}},
		{ID: "document_deletion_activation", Title: "document_deletion_activation", Columns: []column{{"singleton", "BOOLEAN", "PK", ""}, {"activated_at", "TIMESTAMPTZ", "", ""}}},
		{ID: "vector_generations", Title: "vector_generations", Columns: []column{
			{"name", "TEXT", "PK", ""}, {"store", "TEXT", "", ""}, {"target", "TEXT", "", ""}, {"host", "TEXT", "", ""}, {"profile", "JSONB", "", ""}, {"profile_hash", "TEXT", "", ""}, {"profile_origin", "TEXT", "", ""}, {"state", "TEXT", "", ""}, {"corpus_digest", "TEXT", "", ""}, {"verification", "JSONB", "", ""}, {"verified_at", "TIMESTAMPTZ", "", ""}, {"ever_active", "BOOLEAN", "", ""}, {"pending_write", "BOOLEAN", "", ""}, {"pending_write_id", "UUID", "", ""}, {"created_at", "TIMESTAMPTZ", "", ""}, {"updated_at", "TIMESTAMPTZ", "", ""}}},
		{ID: "vector_generation_documents", Title: "vector_generation_documents", Columns: []column{
			{"generation", "TEXT", "FK", "vector_generations.name"}, {"document_id", "UUID", "", ""}, {"source_revision", "TEXT", "", ""}, {"incarnation", "UUID", "", ""}, {"chunk_ids", "TEXT[]", "", ""}, {"complete", "BOOLEAN", "", ""}, {"copied", "INTEGER", "", ""}, {"embedded", "INTEGER", "", ""}, {"checkpointed_at", "TIMESTAMPTZ", "", ""}}},
		{ID: "vector_state", Title: "vector_state", Columns: []column{{"singleton", "BOOLEAN", "PK", ""}, {"active_generation", "TEXT", "", ""}, {"active_profile_hash", "TEXT", "", ""}, {"frozen", "BOOLEAN", "", ""}, {"frozen_at", "TIMESTAMPTZ", "", ""}, {"freeze_generation", "TEXT", "", ""}, {"legacy_store", "TEXT", "", ""}, {"legacy_target", "TEXT", "", ""}, {"legacy_host", "TEXT", "", ""}, {"active_cleanup_ids", "TEXT[]", "", ""}, {"active_cleanup_reservation", "UUID", "", ""}, {"active_cleanup_sender", "UUID", "", ""}, {"writer_operations_enabled", "BOOLEAN", "", ""}}},
		{ID: "vector_writer_operations", Title: "vector_writer_operations", Columns: []column{
			{"operation_id", "UUID", "PK", ""}, {"sender_id", "UUID", "", ""}, {"writer_role", "NAME", "", ""},
			{"generation", "TEXT", "", ""}, {"kind", "TEXT", "", ""}, {"started_at", "TIMESTAMPTZ", "", ""},
			{"target_reference", "TEXT", "", ""}, {"pending_provider", "BOOLEAN", "", ""},
			{"process_host", "TEXT", "", ""}, {"process_id", "INTEGER", "", ""}, {"process_started_at", "TIMESTAMPTZ", "", ""},
			{"vector_store", "TEXT", "", ""}, {"vector_target", "TEXT", "", ""}, {"vector_host", "TEXT", "", ""},
			{"released_at", "TIMESTAMPTZ", "", ""}, {"sql_unconfirmed", "BOOLEAN", "", ""}}},
		{ID: "vector_writer_operation_attempts", Title: "vector_writer_operation_attempts", Columns: []column{
			{"operation_id", "UUID", "FK", "vector_writer_operations.operation_id"}, {"attempt_seq", "INTEGER", "", ""}, {"provider", "TEXT", "", ""},
			{"namespace", "TEXT", "", ""}, {"started_at", "TIMESTAMPTZ", "", ""}, {"outcome", "TEXT", "", ""},
			{"replied_at", "TIMESTAMPTZ", "", ""}, {"request_lsn", "NUMERIC(20,0)", "", ""}, {"request_id", "TEXT", "", ""}}},
		{ID: "hosted_vector_manifests", Title: "hosted_vector_manifests", Columns: []column{
			{"revision_id", "UUID", "PK", ""}, {"document_id", "UUID", "", ""}, {"incarnation", "UUID", "", ""}, {"attempt", "INTEGER", "", ""}, {"lease_token", "UUID", "", ""}, {"collection", "TEXT", "", ""}, {"vector_namespace", "TEXT", "", ""}, {"id_prefix", "TEXT", "", ""}, {"vector_ids", "TEXT[]", "", ""}, {"chunk_ids", "UUID[]", "", ""}, {"state", "TEXT", "", ""}, {"created_at", "TIMESTAMPTZ", "", ""}, {"activated_at", "TIMESTAMPTZ", "", ""}, {"retired_at", "TIMESTAMPTZ", "", ""}}},
		{ID: "hosted_vector_revisions", Title: "hosted_vector_revisions", Columns: []column{
			{"document_id", "UUID", "PK/FK", "documents.id"}, {"incarnation", "UUID", "", ""}, {"active_revision_id", "UUID", "FK", "hosted_vector_manifests.revision_id"}, {"updated_at", "TIMESTAMPTZ", "", ""}}},
		{ID: "hosted_vector_cleanups", Title: "hosted_vector_cleanups", Columns: []column{
			{"revision_id", "UUID", "PK/FK", "hosted_vector_manifests.revision_id"}, {"document_id", "UUID", "", ""}, {"incarnation", "UUID", "", ""}, {"collection", "TEXT", "", ""}, {"vector_namespace", "TEXT", "", ""}, {"id_prefix", "TEXT", "", ""}, {"vector_ids", "TEXT[]", "", ""}, {"next_offset", "INTEGER", "", ""}, {"state", "TEXT", "", ""}, {"attempts", "INTEGER", "", ""}, {"convergence_checks", "INTEGER", "", ""}, {"last_error", "TEXT", "", ""}, {"lease_owner", "TEXT", "", ""}, {"lease_token", "UUID", "", ""}, {"lease_until", "TIMESTAMPTZ", "", ""}, {"next_attempt_at", "TIMESTAMPTZ", "", ""}, {"retired_at", "TIMESTAMPTZ", "", ""}, {"reason", "TEXT", "", ""}}},
	}
	l := &label{Text: "0..1", X: 479, Y: 554, Size: edgeLabelSize, Kind: "muted", Owner: "documents-hosted-vector-revisions"}
	d.Edges = append(d.Edges, edge{ID: "documents-hosted-vector-revisions", From: "documents-ref", To: "hosted_vector_revisions", Label: l, Points: []point{{484, 106}, {428, 106}, {428, 568}, {484, 568}}})
	d.Labels = []label{{Text: "PK: primary key · FK: foreign key · 0..1: zero or one.", X: 16, Y: 1456, Size: sublabelSize, Kind: "muted"}}
	return d
}

func repositoryTree(dirs []string) diagram {
	d := diagram{Name: "repository-layout", Title: "Repository layout", MaxW: 840, MaxH: 1060}
	for _, path := range dirs {
		n := node{ID: path, Title: filepath.Base(path) + "/", Lines: []string{directoryDescriptions[path]}, Borderless: true}
		flow := []string{"cmd/server", "internal/api", "internal/pipeline", "internal/retriever", "internal/llm", "internal/store"}
		if i := slices.Index(flow, path); i >= 0 {
			// Each directory starts lighting as the previous one starts to fade.
			n.Times = []float64{0.2 + float64(i)*(highlightFade+highlightHold)}
		}
		d.Nodes = append(d.Nodes, n)
	}
	var content []string
	for _, n := range d.Nodes {
		content = append(content, n.ID+"/ "+n.Lines[0])
	}
	d.Duration = loopDuration(d)
	d.Description = "Repository layout, from the directory listing to depth three. " + strings.Join(content, ". ") + ". The highlight follows cmd/server, internal/api, internal/pipeline, internal/retriever, internal/llm and internal/store."
	return d
}

// schedule plays the flows one after another, one pulse at a time. A pulse
// lights its source as it leaves and its target as it arrives, and the next
// pulse waits until that target is fully lit.
func schedule(d *diagram, flows ...[]string) {
	at := 0.1
	for i, flow := range flows {
		if i > 0 {
			at += flowPause
		}
		for _, id := range flow {
			k := slices.IndexFunc(d.Edges, func(e edge) bool { return e.ID == id })
			if k < 0 {
				panic(d.Name + " has no edge " + id)
			}
			e := &d.Edges[k]
			e.Times = append(e.Times, at)
			arrival := at + pulseDuration(edgeLength(*e))
			for j := range d.Nodes {
				n := &d.Nodes[j]
				if n.ID == e.From {
					n.Times = append(n.Times, at)
				}
				if n.ID == e.To {
					n.Times = append(n.Times, arrival+targetHighlightDelay)
				}
			}
			at = arrival + stepPause
		}
	}
	d.Duration = loopDuration(*d)
}

func sceneLabels(d diagram) []label {
	f, _ := loadFonts()
	labels := []label{{Text: d.Title, X: 16, Y: 32, Size: titleSize, Bold: true}, {Text: map[string]string{"system-architecture": "INGESTION AND QUERY FLOWS", "database-schema": "TABLES, COLUMNS AND REFERENTIAL KEYS", "database-operations": "DELETIONS, VECTOR GENERATIONS AND MANIFESTS", "repository-layout": "DIRECTORY TREE · DEPTH 3"}[d.Name], X: 16, Y: 56, Size: groupSize, Bold: true, Kind: "group"}}
	labels = append(labels, d.Labels...)
	for _, g := range d.Groups {
		labels = append(labels, label{Text: g.Title, X: g.Box.X + 16, Y: g.Box.Y + 24, Size: groupSize, Bold: true, Kind: "group"})
	}
	for _, n := range d.Nodes {
		if d.Name == "repository-layout" {
			baseline := n.Box.Y + min(21, n.Box.H-7)
			title := label{Text: n.Title, X: n.Box.X + 12, Y: baseline, Size: titleSize, Bold: true, Owner: n.ID}
			labels = append(labels, title)
			width := 0.0
			if f != nil {
				b, err := f.measure(title)
				if err == nil {
					width = b.W
				}
			}
			labels = append(labels, label{Text: n.Lines[0], X: title.X + width + 12, Y: title.Y, Size: sublabelSize, Owner: n.ID, Kind: "muted"})
			continue
		}
		labels = append(labels, label{Text: n.Title, X: n.Box.X + 16, Y: n.Box.Y + 21, Size: titleSize, Bold: true, Owner: n.ID})
		lines := n.Lines
		if n.Prefix != "" {
			lines = append([]string{"Base " + n.Prefix}, lines...)
		}
		for i, line := range lines {
			labels = append(labels, label{Text: line, X: n.Box.X + 16, Y: n.Box.Y + 41 + float64(i)*20, Size: sublabelSize, Owner: n.ID, Kind: "muted"})
		}
		for i, c := range n.Columns {
			y := n.Box.Y + schemaColumnBaseline(i)
			if c.Key != "" {
				labels = append(labels, label{Text: c.Key, X: n.Box.X + 12, Y: y, Size: edgeLabelSize, Owner: n.ID, Kind: "accent"})
			}
			labels = append(labels, label{Text: c.Name, X: n.Box.X + 64, Y: y, Size: sublabelSize, Owner: n.ID}, label{Text: c.Type, X: n.Box.X + 228, Y: y, Size: sublabelSize, Owner: n.ID, Kind: "muted"})
		}
	}
	for _, e := range d.Edges {
		if e.Label != nil {
			l := *e.Label
			if f != nil {
				b, err := f.measure(l)
				if err == nil {
					l.X -= b.W
				}
			}
			labels = append(labels, l)
		}
	}
	return slices.DeleteFunc(labels, func(l label) bool { return l.Text == "" })
}
