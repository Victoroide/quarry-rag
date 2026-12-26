package main

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

type inventoryReport struct {
	Action          string                  `json:"action"`
	Generation      string                  `json:"generation"`
	Profile         domain.EmbeddingProfile `json:"profile"`
	ProfileHash     string                  `json:"profile_hash"`
	Target          targetReport            `json:"target"`
	Source          sourceReport            `json:"source"`
	Copy            copyReport              `json:"copy"`
	Documents       documentCounts          `json:"documents"`
	Chunks          int                     `json:"chunks"`
	TextBytes       int64                   `json:"text_bytes"`
	ChunkSizes      *chunkSizes             `json:"chunk_sizes,omitempty"`
	Ledger          ledgerCounts            `json:"ledger"`
	Plan            planReport              `json:"plan"`
	Truncated       bool                    `json:"truncated"`
	OpenDeletions   int                     `json:"open_deletions"`
	OpenDeletionIDs []string                `json:"open_deletion_ids,omitempty"`
	Blockers        []string                `json:"blockers"`
	Writes          int                     `json:"writes"`

	HostedManifestCutover *pgstore.HostedManifestCutoverCounts `json:"hosted_manifest_cutover,omitempty"`
}

// chunkSizes compares the stored chunks with the size that the profile declares.
// No chunk is larger than the size that cut it, so a larger one proves another
// size. A size that was declared too large leaves no trace.
type chunkSizes struct {
	Declared      int `json:"declared"`
	Largest       int `json:"largest"`
	AboveDeclared int `json:"above_declared"`
}

// declaredSize finds the chunk size in the text identity that config.TextProfile
// builds. The operator's own version text comes first and can hold slashes too.
var declaredSize = regexp.MustCompile(`^.*/size=(\d+)/overlap=\d+/ocr=`)

// inventorySource is the read-only part of PostgreSQL that an inventory scans.
type inventorySource interface {
	DocumentRevisions(ctx context.Context, after string, limit int) ([]pgstore.DocumentRevision, error)
	HasDocumentsAfter(ctx context.Context, after string) (bool, error)
	GenerationCheckpoints(ctx context.Context, generation string, documentIDs []string) (map[string]pgstore.Checkpoint, error)
	CountOrphanedGenerationDocuments(ctx context.Context, generation string) (int, error)
}

type targetReport struct {
	Store  string `json:"store"`
	Target string `json:"target"`
	State  string `json:"state"`
	Host   string `json:"host,omitempty"`
}

type sourceReport struct {
	Store         string `json:"store"`
	Target        string `json:"target"`
	Host          string `json:"host,omitempty"`
	Generation    string `json:"generation"`
	ProfileKnown  bool   `json:"profile_known"`
	ProfileOrigin string `json:"profile_origin,omitempty"`
}

type copyReport struct {
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason,omitempty"`
}

type documentCounts struct {
	Completed         int `json:"completed"`
	Processing        int `json:"processing"`
	Failed            int `json:"failed"`
	Deleting          int `json:"deleting_or_held"`
	Inconsistent      int `json:"inconsistent"`
	TaggedVectors     int `json:"tagged_vectors"`
	ManifestedVectors int `json:"manifested_vectors,omitempty"`
	NamedVectors      int `json:"names_in_vectors,omitempty"`
	WithoutOriginal   int `json:"completed_without_original"`
}

type ledgerCounts struct {
	Current  int `json:"current"`
	Stale    int `json:"stale"`
	Missing  int `json:"missing"`
	Orphaned int `json:"orphaned"`
}

type planReport struct {
	DocumentsToStage         int `json:"documents_to_stage"`
	ChunksToStage            int `json:"chunks_to_stage"`
	EmbeddingCallsUpperBound int `json:"embedding_calls_upper_bound"`
}

// loadTargetProfile reads the profile file named by the invocation.
func (d deps) loadTargetProfile(opts options) (domain.EmbeddingProfile, error) {
	profile, err := d.readProfile(opts.Profile)
	if err != nil {
		return profile, err
	}
	return profile, profile.Validate()
}

// targetProfile returns the profile that the target of an invocation has. A
// registered generation keeps the text settings of its registration, so a given
// profile that differs only there means the recorded one.
func targetProfile(row *pgstore.Generation, given domain.EmbeddingProfile) domain.EmbeddingProfile {
	if row != nil && row.Profile.SameEmbeddingSpace(given) {
		return row.Profile
	}
	return given
}

// sourceProfile returns the recorded or attested profile of the live generation, or nil.
func (d deps) sourceProfile(ctx context.Context, live liveTarget) (profile *domain.EmbeddingProfile, origin, resolvedHost string, err error) {
	state, err := d.pg.VectorState(ctx)
	if err != nil {
		return nil, "", "", err
	}
	if state.Active != live.generation {
		return nil, "", "", fmt.Errorf("%w: configured source generation %q, active generation %q", pgstore.ErrGenerationDrift, live.generation, state.Active)
	}
	row, err := d.pg.Generation(ctx, live.generation)
	if err != nil {
		return nil, "", "", err
	}
	store, target, host := state.LegacyStore, state.LegacyTarget, state.LegacyHost
	if row != nil {
		store, target, host = row.Store, row.Target, row.Host
	} else if live.generation != domain.LegacyGeneration {
		return nil, "", "", fmt.Errorf("%w: active generation %q is not registered", pgstore.ErrGenerationDrift, live.generation)
	}
	if store == "" || target == "" {
		return nil, "", "", fmt.Errorf("%w: start a serving replica to bind the physical legacy target", pgstore.ErrGenerationDrift)
	}
	if live.store != store || live.target != target {
		return nil, "", "", fmt.Errorf("%w: configured source %s %q differs from the active %s %q", pgstore.ErrGenerationDrift, live.store, live.target, store, target)
	}
	if row == nil {
		return nil, "", host, nil
	}
	return &row.Profile, row.Origin, host, nil
}

// openChangeAdvice names what ends the open vector changes of a new cut.
func openChangeAdvice(running, interrupted int) string {
	advice := ""
	if running > 0 {
		advice += fmt.Sprintf("; a new cut of %d of them is in work, or was killed less than PINECONE_TIMEOUT and 30 seconds ago, so wait for it", running)
	}
	if interrupted > 0 {
		advice += fmt.Sprintf("; a new cut of %d of them was interrupted, and make recut with -apply finishes it", interrupted)
	}
	return advice
}

// blockers lists reasons the target cannot be staged, before anything is written.
func (d deps) blockers(ctx context.Context, p targetPlan, row *pgstore.Generation, profile domain.EmbeddingProfile) ([]string, error) {
	var out []string
	if err := config.ValidateEmbeddingDimensions(profile.Provider, profile.Dimensions); err != nil {
		out = append(out, err.Error())
	}
	if row == nil {
		configuredText := d.cfg.TextProfile()
		if configuredText == "" {
			out = append(out, "EXTRACTION_CHUNK_VERSION is required to identify the configured text settings")
		} else if configuredText != profile.ExtractionChunkVersion {
			out = append(out, fmt.Sprintf("the profile's extraction_chunk_version must match the configured text identity %q", configuredText))
		}
	}
	if p.store == "postgres" && profile.Dimensions > 2000 {
		out = append(out, fmt.Sprintf("pgvector indexes support at most 2000 dimensions; the profile declares %d", profile.Dimensions))
	}
	if p.store == "pinecone" && p.target == "" {
		out = append(out, "a Pinecone target needs an index name")
	}
	if p.store == "pinecone" {
		named, err := d.pg.CountNamedDocuments(ctx)
		if err != nil {
			return nil, err
		}
		if named > 0 {
			out = append(out, namedRefusal(named))
		}
	}
	if reason, err := d.protectedReason(ctx, p); err != nil {
		return nil, err
	} else if reason != "" {
		out = append(out, "the target is protected from writes: "+reason)
	}
	_, unresolvedTagged, err := d.pg.TaggedVectorDocuments(ctx)
	if err != nil {
		return nil, err
	}
	if unresolvedTagged > 0 {
		running, interrupted, openErr := d.pg.OpenVectorChanges(ctx)
		if openErr != nil {
			return nil, openErr
		}
		out = append(out, fmt.Sprintf("%d tagged documents have no determinable published vector attempt", unresolvedTagged)+openChangeAdvice(running, interrupted))
	}
	if p.store != "pinecone" {
		var manifested int
		if err = d.pg.Pool.QueryRow(ctx, `SELECT count(*) FROM documents d JOIN hosted_vector_revisions r ON r.document_id = d.id WHERE d.status='completed'`).Scan(&manifested); err != nil {
			return nil, fmt.Errorf("count manifested vector documents: %w", err)
		}
		if manifested > 0 {
			out = append(out, fmt.Sprintf("%d completed documents own hosted vector revisions, which a PostgreSQL target does not store", manifested))
		}
	}
	if row != nil && (row.Store != p.store || row.Target != p.target || row.Profile.Hash() != profile.Hash()) {
		out = append(out, fmt.Sprintf("generation %q is already registered with a different store, target or profile", p.generation))
	}
	if p.generation == domain.LegacyGeneration && row == nil {
		out = append(out, "the legacy generation can be a target only after its profile is attested")
	}
	return out, nil
}

// inventory reads PostgreSQL and the generation records and writes nothing. It
// never constructs an embedding provider or opens a vector store.
func (d deps) inventory(ctx context.Context, opts options, p targetPlan, profile domain.EmbeddingProfile) (inventoryReport, error) {
	rep := inventoryReport{Action: string(actionInventory), Generation: p.generation, Blockers: []string{}}
	rep.Target = targetReport{Store: p.store, Target: p.target, State: "unregistered"}
	if p.store == "postgres" {
		counts, err := d.pg.HostedManifestCutoverCounts(ctx)
		if err != nil {
			return rep, err
		}
		rep.HostedManifestCutover = &counts
	}
	row, err := d.pg.Generation(ctx, p.generation)
	if err != nil {
		return rep, err
	}
	profile = targetProfile(row, profile)
	rep.Profile, rep.ProfileHash = profile, profile.Hash()
	if row != nil {
		rep.Target.State = row.State
		rep.Target.Host = row.Host
	}
	source, origin, host, err := d.sourceProfile(ctx, p.live)
	if err != nil {
		return rep, err
	}
	rep.Source = sourceReport{Store: p.live.store, Target: p.live.target, Host: host, Generation: p.live.generation, ProfileKnown: source != nil, ProfileOrigin: origin}
	rep.Copy.Eligible, rep.Copy.Reason = decideCopy(source, profile)
	if rep.Blockers, err = d.blockers(ctx, p, row, profile); err != nil {
		return rep, err
	}
	if countErr := d.countDocuments(ctx, &rep); countErr != nil {
		return rep, countErr
	}
	quiesce, err := d.pg.WriterQuiesce(ctx, 0)
	if err != nil {
		return rep, err
	}
	rep.OpenDeletions = quiesce.OpenDeletions
	rep.OpenDeletionIDs = quiesce.OpenDeletionIDs
	if scanErr := scanPlan(ctx, d.pg, opts, p, row != nil, &rep); scanErr != nil {
		return rep, scanErr
	}
	return rep, nil
}

func (d deps) countDocuments(ctx context.Context, rep *inventoryReport) error {
	rows, err := d.pg.Pool.Query(ctx, `SELECT status, count(*) FROM documents GROUP BY status`)
	if err != nil {
		return fmt.Errorf("count documents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err = rows.Scan(&status, &n); err != nil {
			return fmt.Errorf("count documents: %w", err)
		}
		switch status {
		case "completed":
			rep.Documents.Completed = n
		case "processing":
			rep.Documents.Processing = n
		case "failed":
			rep.Documents.Failed = n
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return rowsErr
	}
	declared := 0
	if m := declaredSize.FindStringSubmatch(rep.Profile.ExtractionChunkVersion); m != nil {
		// A number beyond the range stays 0 and is no size.
		declared, _ = strconv.Atoi(m[1])
	}
	var sizes chunkSizes
	err = d.pg.Pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM documents d WHERE d.status = 'deleting' OR EXISTS (SELECT 1 FROM document_deletions x WHERE x.document_id = d.id AND (x.held OR NOT x.finalized))),
 (SELECT count(*) FROM documents WHERE status='completed' AND s3_key IS NULL),
 stored.bytes, stored.largest, stored.above
 FROM (SELECT COALESCE(sum(octet_length(c.text)), 0) AS bytes, COALESCE(max(c.token_count), 0) AS largest, count(*) FILTER (WHERE c.token_count > $1) AS above
  FROM chunks c JOIN documents d ON d.id=c.document_id WHERE d.status='completed') stored`, declared).
		Scan(&rep.Documents.Deleting, &rep.Documents.WithoutOriginal, &rep.TextBytes, &sizes.Largest, &sizes.AboveDeclared)
	if err != nil {
		return fmt.Errorf("count documents: %w", err)
	}
	if declared > 0 {
		sizes.Declared = declared
		rep.ChunkSizes = &sizes
	}
	return nil
}

// warn names what the report shows but does not block.
func (r *inventoryReport) warn(ctx context.Context) {
	if r.ChunkSizes != nil && r.ChunkSizes.AboveDeclared > 0 {
		slog.WarnContext(ctx, fmt.Sprintf("%d stored chunks have more than %d tokens. A reindex keeps the stored chunks and does not cut documents again", r.ChunkSizes.AboveDeclared, r.ChunkSizes.Declared))
	}
}

// scanPlan compares the eligible documents with the generation's ledger. The
// scan is truncated only when an eligible document remains after the limit.
func scanPlan(ctx context.Context, src inventorySource, opts options, p targetPlan, registered bool, rep *inventoryReport) error {
	after := opts.After
	scanned := 0
	for scanned < opts.MaxDocuments {
		limit := min(opts.Page, opts.MaxDocuments-scanned)
		page, err := src.DocumentRevisions(ctx, after, limit)
		if err != nil {
			return err
		}
		ids := make([]string, len(page))
		for i, rev := range page {
			ids[i] = rev.ID
		}
		var prior map[string]pgstore.Checkpoint
		if registered {
			if prior, err = src.GenerationCheckpoints(ctx, p.generation, ids); err != nil {
				return err
			}
		}
		for _, rev := range page {
			after = rev.ID
			scanned++
			rep.Chunks += rev.Chunks
			cp, seen := prior[rev.ID]
			switch {
			case rev.DeclaredChunks != rev.Chunks:
				rep.Documents.Inconsistent++
			case p.store != "pinecone" && rev.ActiveRevisionID != "":
				rep.Documents.ManifestedVectors++
			case p.store == "pinecone" && rev.EmbeddedName != "":
				rep.Documents.NamedVectors++
			case taggedRefusal(p.store == "pinecone", rev) != "":
				rep.Documents.TaggedVectors++
			case seen && cp.Complete && cp.SourceRevision == rev.Revision && cp.Incarnation == rev.Incarnation:
				rep.Ledger.Current++
			default:
				if seen {
					rep.Ledger.Stale++
				} else {
					rep.Ledger.Missing++
				}
				rep.Plan.DocumentsToStage++
				rep.Plan.ChunksToStage += rev.Chunks
			}
		}
		if len(page) < limit {
			break
		}
	}
	if scanned == opts.MaxDocuments {
		more, err := src.HasDocumentsAfter(ctx, after)
		if err != nil {
			return err
		}
		rep.Truncated = more
	}
	// Reusable vectors are checked per chunk during staging, so the bound is an upper bound.
	rep.Plan.EmbeddingCallsUpperBound = rep.Plan.ChunksToStage
	if registered {
		orphaned, err := src.CountOrphanedGenerationDocuments(ctx, p.generation)
		if err != nil {
			return err
		}
		rep.Ledger.Orphaned = orphaned
	}
	return nil
}
