package pipeline

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

const answerSynthesisMaxOutput = 1024

// DecomposeStage identifies multiple information needs without database access.
type DecomposeStage struct{}

// NewDecomposeStage creates a DecomposeStage.
func NewDecomposeStage() *DecomposeStage { return &DecomposeStage{} }

// ID returns the stage identifier.
func (s *DecomposeStage) ID() StageID { return StageQueryDecomposition }

// Multi-need words must stand alone so single-topic words do not broaden retrieval.
var multiNeedPattern = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:and|or|all|which|compare|compares|comparing|comparison|list|listing|summarize|y|e|o|todos|todas|cuáles|cuales|compara|comparar|comparación|listar|lista|resumen|diferencias|versus|vs)(?:$|[^\p{L}\p{N}_])`)

func hasMultiNeedSignal(query string) bool { return multiNeedPattern.MatchString(query) }

// Run sets the sub-query count from surface cues without external calls.
func (s *DecomposeStage) Run(ctx context.Context, qc *QueryContext) error {
	slog.DebugContext(ctx, "decompose_stage", "query_bytes", len(qc.OriginalQuery), "query_digest", queryDigest(qc.OriginalQuery))
	if hasMultiNeedSignal(qc.OriginalQuery) {
		qc.SubQueries = []string{qc.OriginalQuery, qc.OriginalQuery}
	} else {
		qc.SubQueries = []string{qc.OriginalQuery}
	}
	return nil
}

func queryDigest(query string) string {
	digest := sha256.Sum256([]byte(query))
	return hex.EncodeToString(digest[:6])
}

// RoutingConfig aliases retriever.RoutingConfig for pipeline routing construction.
type RoutingConfig = retriever.RoutingConfig

// RoutingConfigFromConfig converts service configuration into pipeline routing settings.
func RoutingConfigFromConfig(cfg *config.Config) RoutingConfig {
	if cfg == nil || cfg.RoutingPolicy != config.RoutingPolicyEvidence {
		return RoutingConfig{Policy: retriever.RoutingPolicyLegacy}
	}
	return RoutingConfig{
		Policy:     retriever.RoutingPolicyEvidence,
		Margin:     cfg.EffectiveRoutingMargin,
		Calibrated: cfg.RoutingCalibrationMatched,
	}
}

// RoutingStage determines LOCAL or GLOBAL retrieval mode.
type RoutingStage struct {
	ret        *retriever.Retriever
	visibility domain.DocumentVisibility
	previews   domain.DocumentPreviewer
	cfg        RoutingConfig
}

type queryRoute struct {
	mode                 string
	reason               retriever.RouteReason
	localDocumentID      string
	namedEntity          string
	entityDocumentID     string
	previewNegativeMatch bool
}

type previewRouting struct {
	stage       *RoutingStage
	documentIDs []string
	original    queryRoute
}

// NewRoutingStage creates a RoutingStage with the default legacy routing policy.
func NewRoutingStage(ret *retriever.Retriever) *RoutingStage {
	return NewRoutingStageWithScope(ret, nil, nil)
}

// NewRoutingStageWithScope restricts routing signals to visible candidates.
func NewRoutingStageWithScope(ret *retriever.Retriever, vis domain.DocumentVisibility, previews domain.DocumentPreviewer) *RoutingStage {
	return NewRoutingStageWithConfig(ret, vis, previews, RoutingConfig{Policy: retriever.RoutingPolicyLegacy})
}

// NewRoutingStageWithConfig creates a RoutingStage with explicit visibility, previews and routing policy.
func NewRoutingStageWithConfig(ret *retriever.Retriever, vis domain.DocumentVisibility, previews domain.DocumentPreviewer, cfg RoutingConfig) *RoutingStage {
	if cfg.Policy == "" {
		cfg.Policy = retriever.RoutingPolicyLegacy
	}
	return &RoutingStage{ret: ret, visibility: vis, previews: previews, cfg: cfg}
}

// ID returns the stage identifier.
func (s *RoutingStage) ID() StageID { return StageRetrievalRouting }

// Run evaluates query signals and sets RetrievalMode on the QueryContext.
func (s *RoutingStage) Run(ctx context.Context, qc *QueryContext) error {
	filter := qc.vectorFilter()
	qc.NamedEntity, qc.EntityDocumentID = "", ""
	qc.LocalDocumentID = ""
	qc.Candidates, qc.QueryEmbedding = nil, nil
	qc.TopScore, qc.SkipRetrieval = 0, false
	qc.previewRouting = nil
	qc.previewNegativeMatch = false
	qc.scopedSearch, qc.scopedSearchK = nil, 0
	qc.probeSaturated, qc.probeCutoff = false, nil
	qc.localDocumentKeys = nil
	policy := s.cfg.Policy
	if policy == "" {
		policy = retriever.RoutingPolicyLegacy
	}
	qc.RoutingPolicy = string(policy)
	qc.untaggedSnapshot = ""
	qc.RetrievalMode = string(retriever.RetrievalModeGlobal)
	qc.RouteReason = ""
	defer func() {
		slog.DebugContext(ctx, "routing completed",
			"policy", qc.RoutingPolicy,
			"mode", qc.RetrievalMode,
			"reason", string(qc.RouteReason),
			"candidates", len(qc.Candidates),
		)
	}()
	if filter.MatchesNothing() {
		qc.SkipRetrieval = true
		qc.RouteReason = retriever.RouteReasonEmptyScope
		return nil
	}
	probeK := 5
	if strings.EqualFold(qc.RequestedMode, "global") {
		probeK = 0
		qc.RouteReason = retriever.RouteReasonExplicitGlobal
	} else if qc.ForceGlobalRoute {
		// The request's hosted search budget cannot cover a probe, a local pass
		// and a top-up, so one global pass over the scope is the whole route.
		probeK = 0
		qc.RouteReason = retriever.RouteReasonSearchBudget
	}
	searchK := probeK
	if qc.evidenceAutoRouting() {
		searchK = max(probeK, s.ret.ForQuestion(qc.OriginalQuery).CandidateLimit(qc.MaxChunks))
	}
	ret := s.ret.BeforeProbe(func(ctx context.Context) error { return qc.observeUntaggedEvidence(ctx, s.ret) })
	embedQuery := ret.EmbedQuery
	if qc.EvidenceVisibility != nil {
		embedQuery = ret.EmbedQueryWithVisibility
	}
	if qc.evidenceAutoRouting() && qc.HostedVisibilityRefill {
		embedQuery = ret.EmbedQueryForVisibilityRefill
	}
	embedding, candidates, probeFailed, err := embedQuery(ctx, qc.OriginalQuery, filter, searchK)
	if err != nil {
		return fmt.Errorf("routing_stage: %w", err)
	}
	qc.QueryEmbedding = embedding
	if probeK == 0 {
		return nil
	}
	if probeFailed {
		qc.RouteReason = retriever.RouteReasonProbeFailed
		return nil
	}
	var providerKeys documentKeys
	if qc.evidenceAutoRouting() {
		rawProbe := candidates[:min(len(candidates), probeK)]
		candidates = canonicalEvidenceIDs(candidates)
		qc.scopedSearch, qc.scopedSearchK = candidates, searchK
		qc.probeSaturated = len(candidates) >= probeK && len(filter.DocumentIDs) != 1
		candidates = candidates[:len(rawProbe)]
		providerKeys = providerDocumentKeys(rawProbe, candidates)
	}
	candidates, previews, err := s.visibleProbes(ctx, qc, candidates)
	if err != nil {
		return fmt.Errorf("routing_stage: %w", err)
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Score > candidates[j].Score })
	candidates = candidates[:min(len(candidates), probeK)]
	qc.Candidates = candidates
	if qc.probeSaturated && len(candidates) == probeK {
		score := candidates[probeK-1].Score
		qc.probeCutoff = &score
	}
	if len(candidates) == 0 {
		qc.RouteReason = retriever.RouteReasonEmptyProbe
		return nil
	}
	qc.TopScore = candidates[0].Score
	ids := candidateDocumentIDs(candidates)
	if previews == nil && s.previews != nil {
		previews, err = s.previews.DocumentPreviews(ctx, ids)
		if err != nil {
			return fmt.Errorf("routing_stage: previews: %w", err)
		}
	}
	route := s.selectRoute(qc, previews, ids)
	qc.RetrievalMode, qc.LocalDocumentID = route.mode, route.localDocumentID
	qc.NamedEntity, qc.EntityDocumentID = route.namedEntity, route.entityDocumentID
	qc.RouteReason = route.reason
	qc.previewNegativeMatch = route.previewNegativeMatch
	if qc.evidenceAutoRouting() && route.localDocumentID != "" {
		qc.localDocumentKeys = providerKeys.spellings(candidates, route.localDocumentID)
	}
	if qc.checksCurrentEvidence() && (s.previews != nil || previews != nil) {
		qc.previewRouting = &previewRouting{stage: s, documentIDs: ids, original: route}
	}
	return nil
}

func (s *RoutingStage) visibleProbes(ctx context.Context, qc *QueryContext, chunks []domain.ScoredChunk) ([]domain.ScoredChunk, map[string]string, error) {
	if qc.EvidenceVisibility != nil {
		found := filterEvidenceScope(qc.vectorFilter(), chunks)
		chunks = qc.matchObservedEvidence(found)
		var ids []string
		if s.previews != nil || qc.evidenceAutoRouting() {
			ids = candidateDocumentIDs(chunks)
		}
		visible, previews, err := qc.EvidenceVisibility.VisibleEvidenceWithPreviews(ctx, chunks, ids)
		qc.noteLostDocuments(found, visible)
		return visible, previews, err
	}
	visible, err := scopedChunks(ctx, qc, chunks, s.visibility)
	return visible, nil, err
}

func (s *RoutingStage) selectRoute(qc *QueryContext, previews map[string]string, ids []string) queryRoute {
	first := qc.Candidates[0]
	if qc.RequestedMode != "" && !strings.EqualFold(qc.RequestedMode, "auto") {
		var route queryRoute
		route.mode = strings.ToUpper(qc.RequestedMode)
		named := matchDocumentName(qc.OriginalQuery, previews, ids)
		route.namedEntity, route.entityDocumentID = named.Entity, named.DocumentID
		if route.mode == string(retriever.RetrievalModeGlobal) {
			route.reason = retriever.RouteReasonExplicitGlobal
			return route
		}
		route.reason = retriever.RouteReasonExplicitLocal
		route.localDocumentID = route.entityDocumentID
		if route.localDocumentID == "" {
			route.localDocumentID = string(first.Chunk.DocumentID)
		}
		return route
	}

	if s.cfg.Policy == retriever.RoutingPolicyEvidence {
		return s.selectEvidenceRoute(qc, previews, ids)
	}

	named := matchDocumentName(qc.OriginalQuery, previews, ids)
	decision := s.ret.DetermineLegacyRoute(len(qc.SubQueries), first.Score, named.Entity, string(first.Chunk.DocumentID), named.DocumentID)
	if decision.Reason != retriever.RouteReasonMultiNeed {
		switch {
		case named.Negated:
			decision = retriever.RouteDecision{Mode: retriever.RetrievalModeGlobal, Reason: retriever.RouteReasonNegatedEntity}
		case named.Ambiguous:
			decision = retriever.RouteDecision{Mode: retriever.RetrievalModeGlobal, Reason: retriever.RouteReasonAmbiguousEntities}
		}
	}
	return queryRoute{
		mode:             string(decision.Mode),
		reason:           decision.Reason,
		localDocumentID:  decision.LocalDocumentID,
		namedEntity:      named.Entity,
		entityDocumentID: named.DocumentID,
	}
}

func (s *RoutingStage) selectEvidenceRoute(qc *QueryContext, previews map[string]string, ids []string) queryRoute {
	docs := retriever.AggregateDocumentScores(qc.Candidates)
	signals := analyzeQuerySignals(qc.OriginalQuery, qc.SubQueries)
	signals.ProbeSaturated, signals.ProbeCutoff = qc.probeSaturated, qc.probeCutoff
	em := MatchNamedEntityEvidence(qc.OriginalQuery, previews, ids)
	entity := retriever.EntityDecision{
		DocumentID: em.DocumentID,
		Ambiguous:  em.Ambiguous,
		Negated:    em.Negated,
	}
	decision := s.ret.DetermineEvidenceRoute(s.cfg, signals, docs, entity)
	route := queryRoute{
		mode:                 string(decision.Mode),
		reason:               decision.Reason,
		localDocumentID:      decision.LocalDocumentID,
		previewNegativeMatch: em.NegativeChecked,
	}
	if decision.Mode == retriever.RetrievalModeLocal && decision.Reason == retriever.RouteReasonNamedEntity {
		route.namedEntity = em.Entity
		route.entityDocumentID = em.DocumentID
	}
	return route
}

var (
	strongMultiCueRe       = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_-])(?:compare|compares|comparing|comparison|versus|vs|differences|difference|compara|comparar|comparacion|diferencia|diferencias)(?:$|[^\p{L}\p{N}_-])`)
	pluralScopeRequestRe   = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:which|what|list|listing|find|show|cuales|que|lista|listar)(?:[^\p{L}\p{N}_]+(?:\p{L}+)){0,2}[^\p{L}\p{N}_]+(?:documents|reports|files|guides|manuals|records|policies|archives|documentos|informes|archivos|guias|expedientes|normas)(?:$|[^\p{L}\p{N}_])`)
	followUpRequestCueRe   = regexp.MustCompile(`^(?:what|who|where|when|why|how|which|is|are|was|were|do|does|did|can|could|will|would|has|have|should|must|may|describe|explain|list|tell|give|summarize|compare|check|find|que|cual|cuales|quien|donde|cuando|como|explica|dime|lista|compara|resume)(?:$|[^\p{L}\p{N}_])`)
	coordinatedRequestRe   = regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])(?:and|or|y|o|e)\s+(?:what|who|where|when|why|how|which|que|cual|cuales|quien|donde|cuando|como)(?:$|[^\p{L}\p{N}_])`)
	numberedMultiRequestRe = regexp.MustCompile(`(?s)(?:^|\s)1[.)][ \t]+\S.*?\s2[.)][ \t]+\S`)
)

func analyzeQuerySignals(query string, subQueries []string) retriever.QuerySignals {
	normalized := foldLatinMarks(strings.ToLower(stripFormatChars(width.Fold.String(norm.NFC.String(query)))))
	return retriever.QuerySignals{
		ExplicitMultiRequest: hasExplicitMultiRequestPunctuation(normalized) || coordinatedRequestRe.MatchString(normalized),
		StrongMultiNeedCue:   strongMultiCueRe.MatchString(normalized) || pluralScopeRequestRe.MatchString(normalized),
		DistinctSubQueries:   hasDistinctSubQueries(subQueries),
	}
}

func hasDistinctSubQueries(subQueries []string) bool {
	if len(subQueries) <= 1 {
		return false
	}
	first := strings.TrimSpace(subQueries[0])
	for _, sq := range subQueries[1:] {
		if strings.TrimSpace(sq) != first {
			return true
		}
	}
	return false
}

func hasExplicitMultiRequestPunctuation(normalized string) bool {
	if numberedMultiRequestRe.MatchString(normalized) {
		return true
	}
	// Multiple closing question marks (ignoring repeated runs like "???").
	qRuns := 0
	inRun := false
	firstQEnd := -1
	for i, r := range normalized {
		isQ := r == '?' || r == '？' || r == '؟'
		if isQ {
			if !inRun {
				qRuns++
				if qRuns == 1 {
					firstQEnd = i + utf8.RuneLen(r)
				}
			}
			inRun = true
			continue
		}
		if inRun {
			firstQEnd = i
			inRun = false
		}
	}
	if qRuns >= 2 {
		return true
	}
	if qRuns == 1 && firstQEnd > 0 && firstQEnd < len(normalized) {
		tail := strings.TrimLeft(strings.TrimSpace(normalized[firstQEnd:]), "¿¡.,;:!?？؟\"'()[] ")
		if tail != "" && followUpRequestCueRe.MatchString(tail) {
			return true
		}
	}
	// Semicolon separating non-trivial word-bearing clauses.
	for _, sep := range []string{";", "；"} {
		if strings.Contains(normalized, sep) {
			parts := strings.Split(normalized, sep)
			wordClauses := 0
			for _, part := range parts {
				if strings.ContainsFunc(part, unicode.IsLetter) || strings.ContainsFunc(part, unicode.IsDigit) {
					wordClauses++
				}
			}
			if wordClauses >= 2 {
				return true
			}
		}
	}
	return false
}

func candidateDocumentIDs(chunks []domain.ScoredChunk) []string {
	ids := make([]string, 0, len(chunks))
	seen := make(map[string]struct{}, len(chunks))
	for _, sc := range chunks {
		id := string(sc.Chunk.DocumentID)
		if _, ok := seen[id]; !ok {
			ids = append(ids, id)
			seen[id] = struct{}{}
		}
	}
	return ids
}

type chunkDocument struct {
	chunkID    domain.ChunkID
	documentID domain.DocumentID
}

// documentKeys retains the byte-for-byte store keys by canonical chunk and
// document so stale attributions cannot add another document to a target search.
type documentKeys map[chunkDocument][]string

func providerDocumentKeys(raw, canonical []domain.ScoredChunk) documentKeys {
	keys := make(documentKeys, len(raw))
	for i, sc := range canonical {
		identity := chunkDocument{chunkID: sc.Chunk.ID, documentID: sc.Chunk.DocumentID}
		keys[identity] = append(keys[identity], string(raw[i].Chunk.DocumentID))
	}
	return keys
}

// spellings lists the stored spellings of target among verified chunks, in
// score order without repeats. Without a recorded key the canonical ID stands.
func (k documentKeys) spellings(verified []domain.ScoredChunk, target string) []string {
	var spellings []string
	for _, sc := range verified {
		if string(sc.Chunk.DocumentID) != target {
			continue
		}
		identity := chunkDocument{chunkID: sc.Chunk.ID, documentID: sc.Chunk.DocumentID}
		for _, key := range k[identity] {
			if !slices.Contains(spellings, key) {
				spellings = append(spellings, key)
			}
		}
	}
	if len(spellings) == 0 {
		return []string{target}
	}
	return spellings
}

// canonicalDocumentIDs spells every UUID in an allowlist canonically. A nil
// allowlist stays nil, so it keeps meaning no restriction.
func canonicalDocumentIDs(ids []string) []string {
	if ids == nil {
		return nil
	}
	canonical := make([]string, len(ids))
	for i, raw := range ids {
		canonical[i] = raw
		if id, err := uuid.Parse(raw); err == nil {
			canonical[i] = id.String()
		}
	}
	return canonical
}

// canonicalEvidenceIDs makes UUID aliases comparable within automatic evidence
// routing while keeping the vector store's original identifiers intact. Chunk IDs
// get their stored form, because the hits of a search for words have it.
func canonicalEvidenceIDs(chunks []domain.ScoredChunk) []domain.ScoredChunk {
	normalized := slices.Clone(chunks)
	for i := range normalized {
		ch := &normalized[i].Chunk
		if id, err := uuid.Parse(string(ch.DocumentID)); err == nil {
			ch.DocumentID = domain.DocumentID(id.String())
		}
		ch.ID = domain.StoredChunkID(ch.ID)
	}
	return normalized
}

func scopedChunks(ctx context.Context, qc *QueryContext, chunks []domain.ScoredChunk, visibility domain.DocumentVisibility) ([]domain.ScoredChunk, error) {
	if !qc.checksCurrentEvidence() && !qc.evidenceAutoRouting() {
		return visibleChunks(ctx, filterChunksByAllowedDocIDs(chunks, qc.AllowedDocumentIDs), visibility)
	}
	chunks = filterEvidenceScope(qc.vectorFilter(), chunks)
	if qc.EvidenceVisibility != nil && len(chunks) != 0 {
		visible, err := qc.EvidenceVisibility.VisibleEvidence(ctx, qc.matchObservedEvidence(chunks))
		qc.noteLostDocuments(chunks, visible)
		return visible, err
	}
	return visibleChunks(ctx, chunks, visibility)
}

// noteLostDocuments remembers the documents of which a check left no hit, with
// what the first such search knew of them. A document that a later check keeps
// is not lost.
func (qc *QueryContext) noteLostDocuments(found, visible []domain.ScoredChunk) {
	kept := make(map[domain.DocumentID]struct{}, len(visible))
	for _, hit := range visible {
		kept[hit.Chunk.DocumentID] = struct{}{}
		delete(qc.lostDocuments, hit.Chunk.DocumentID)
	}
	if len(visible) == len(found) {
		return
	}
	for _, hit := range found {
		id := hit.Chunk.DocumentID
		if _, ok := kept[id]; ok {
			continue
		}
		if _, ok := qc.lostDocuments[id]; ok {
			continue
		}
		if qc.lostDocuments == nil {
			qc.lostDocuments = make(map[domain.DocumentID]domain.LostDocument)
		}
		qc.lostDocuments[id] = domain.LostDocument{ID: id, Snapshot: cmp.Or(hit.SearchSnapshot, qc.untaggedSnapshot)}
	}
}

// checkLostDocuments fails when a document changed between a search and the check
// of its hits. The hits are then of its earlier chunks, and the search came too
// early for the new ones, so the evidence would lack a document that is there.
// Vectors that an earlier change left behind lose their hits too, but their
// document did not change since the search.
func (qc *QueryContext) checkLostDocuments(ctx context.Context) error {
	lost := qc.lostDocuments
	qc.lostDocuments = nil
	reader, ok := qc.EvidenceVisibility.(domain.DocumentChangeReader)
	if !ok || len(lost) == 0 {
		return nil
	}
	changed, err := reader.DocumentsChanged(ctx, slices.Collect(maps.Values(lost)))
	if err != nil {
		return fmt.Errorf("visibility: %w", err)
	}
	if changed {
		return ErrEvidenceScopeChanged
	}
	return nil
}

func (qc *QueryContext) vectorFilter() domain.VectorFilter {
	filter := domain.VectorFilter{DocType: qc.FilterDocType, DocumentIDs: qc.AllowedDocumentIDs, Collection: qc.Collection, Metadata: qc.FilterMetadata}
	if qc.Authorization != nil {
		scope := qc.Authorization.Scope
		filter.Authorized = &scope
	}
	return filter
}

func (qc *QueryContext) evidenceAutoRouting() bool {
	// A forced global route has no probe to reuse, so it is not evidence routing.
	return qc.RoutingPolicy == string(retriever.RoutingPolicyEvidence) && !qc.ForceGlobalRoute &&
		(qc.RequestedMode == "" || strings.EqualFold(qc.RequestedMode, "auto"))
}

func (qc *QueryContext) checksCurrentEvidence() bool {
	return qc.Authorization != nil || qc.EvidenceVisibility != nil || qc.HostedVisibilityRefill || qc.RequireCitationScope || qc.AnswerMode == domain.AnswerModeEvidence
}

func (qc *QueryContext) observeUntaggedEvidence(ctx context.Context, ret *retriever.Retriever) error {
	observer, ok := qc.EvidenceVisibility.(domain.EvidenceSnapshotObserver)
	if !ok || qc.untaggedSnapshot != "" || ret.ObservesVectorIncarnation() {
		return nil
	}
	snapshot, err := observer.ObserveEvidenceSnapshot(ctx)
	if err != nil {
		return err
	}
	qc.untaggedSnapshot = snapshot
	return nil
}

func (qc *QueryContext) matchObservedEvidence(chunks []domain.ScoredChunk) []domain.ScoredChunk {
	if qc.untaggedSnapshot == "" || len(chunks) == 0 {
		return chunks
	}
	// Historical external hits lack a write-time identity and are checked
	// against the database snapshot taken before searching.
	matched := make([]domain.ScoredChunk, 0, len(chunks))
	for _, hit := range chunks {
		if hit.Chunk.RevisionID != "" {
			if domain.ManifestIdentity(hit.Chunk) {
				matched = append(matched, hit)
			}
			continue
		}
		_, tagged := hit.Chunk.Metadata[domain.VectorRevisionKey]
		if hit.ObservedIncarnation == "" && hit.Chunk.VectorIncarnation == "" && !tagged {
			if _, err := uuid.Parse(string(hit.Chunk.DocumentID)); err != nil {
				continue
			}
			hit.ObservedSnapshot = qc.untaggedSnapshot
		}
		matched = append(matched, hit)
	}
	return matched
}

func filterEvidenceScope(filter domain.VectorFilter, chunks []domain.ScoredChunk) []domain.ScoredChunk {
	chunks = filterChunksByAllowedDocIDs(chunks, filter.DocumentIDs)
	if filter.Authorized != nil {
		chunks = filterAuthorizedHits(filter.Authorized, chunks)
	}
	if filter.Collection != "" || filter.DocType != "" {
		filtered := make([]domain.ScoredChunk, 0, len(chunks))
		for _, sc := range chunks {
			collection, _ := sc.Chunk.Metadata["collection"].(string)
			docType, _ := sc.Chunk.Metadata["doc_type"].(string)
			if (filter.Collection == "" || collection == filter.Collection) && (filter.DocType == "" || docType == filter.DocType) {
				filtered = append(filtered, sc)
			}
		}
		chunks = filtered
	}
	return chunks
}

// filterAuthorizedHits discards candidates whose own metadata contradicts the
// authorized scope. A hit naming another tenant is never usable. Under an
// explicit membership, a hit must name the tenant and carry either the listed
// incarnation or a hosted revision. Database checks still decide what is current.
func filterAuthorizedHits(scope *domain.AuthorizedScope, chunks []domain.ScoredChunk) []domain.ScoredChunk {
	kept := make([]domain.ScoredChunk, 0, len(chunks))
	for _, sc := range chunks {
		if scope.Incarnations == nil {
			if tenant, labeled := sc.Chunk.Metadata[domain.VectorTenantKey].(string); labeled && !strings.EqualFold(tenant, scope.TenantID) {
				continue
			}
		} else {
			incarnation, member := scope.IncarnationOf(string(sc.Chunk.DocumentID))
			if !member || !scope.SameTenant(sc.Chunk.Metadata) || !domain.MatchesIncarnation(sc.Chunk, incarnation) {
				continue
			}
		}
		kept = append(kept, sc)
	}
	return kept
}

// checkStrictEvidence revalidates the hosted candidate scope and the current
// rows behind the excerpts that a strict request would send.
func (qc *QueryContext) checkStrictEvidence(ctx context.Context, excerpts []domain.ScoredChunk) error {
	if err := qc.CheckEvidenceScope(ctx); err != nil {
		return err
	}
	if qc.EvidenceVisibility == nil {
		return nil
	}
	return qc.authorizeEvidenceError(ctx, qc.checkSynthesisEvidence(ctx, excerpts))
}

func (qc *QueryContext) checkSynthesisEvidence(ctx context.Context, excerpts []domain.ScoredChunk) error {
	originals := make([]domain.ScoredChunk, 0, len(excerpts))
	for _, excerpt := range excerpts {
		i := slices.IndexFunc(qc.RetrievedChunks, func(original domain.ScoredChunk) bool {
			return original.Chunk.ID == excerpt.Chunk.ID && original.Chunk.DocumentID == excerpt.Chunk.DocumentID &&
				original.Chunk.Index == excerpt.Chunk.Index
		})
		if i < 0 {
			return errExcerptNotRetrieved
		}
		originals = append(originals, qc.RetrievedChunks[i])
	}
	if len(filterEvidenceScope(qc.vectorFilter(), originals)) != len(originals) {
		return errEvidenceOutsideScope
	}
	current, err := qc.EvidenceVisibility.VisibleEvidence(ctx, originals)
	if err != nil {
		return fmt.Errorf("synthesis evidence: %w", err)
	}
	if len(current) != len(originals) {
		return ErrEvidenceScopeChanged
	}
	for i, original := range originals {
		row := current[i].Chunk
		if row.ID != original.Chunk.ID || row.DocumentID != original.Chunk.DocumentID ||
			row.Index != original.Chunk.Index || row.Text != original.Chunk.Text ||
			row.RevisionID != original.Chunk.RevisionID {
			return ErrEvidenceScopeChanged
		}
	}
	return ctx.Err()
}

// CheckEvidenceScope verifies the original candidate bodies before a response
// releases evidence or diagnostics derived from it. Under a verified principal
// it first checks the credential lifetime, key trust, principal and policy
// revision, so even a response without evidence is bounded by that check.
func (qc *QueryContext) CheckEvidenceScope(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if qc.Authorization == nil {
		return qc.checkCandidateEvidence(ctx)
	}
	if err := qc.Authorization.Check(ctx); err != nil {
		return err
	}
	if err := qc.authorizeEvidenceError(ctx, qc.checkCandidateEvidence(ctx)); err != nil {
		return err
	}
	// The evidence read can outlast the credential. A disclosure that follows
	// must not start at or after the exact expiry.
	if qc.Authorization.Expired() {
		return ErrCredentialExpired
	}
	return nil
}

// authorizeEvidenceError names a failed evidence check by its consequence for a
// verified principal. A changed document, grant or preview is one uniform
// denial. An unreadable database is unavailable authority, never a fallback.
func (qc *QueryContext) authorizeEvidenceError(ctx context.Context, err error) error {
	switch {
	case err == nil || qc.Authorization == nil:
		return err
	case errors.Is(err, ErrEvidenceScopeChanged), errors.Is(err, errExcerptNotRetrieved), errors.Is(err, errEvidenceOutsideScope):
		return ErrReadAuthorityChanged
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, ErrReadAuthorityChanged), errors.Is(err, ErrCredentialExpired), errors.Is(err, ErrAuthorizationUnavailable),
		errors.Is(err, domain.ErrDocumentSetNotFound):
		return err
	}
	return fmt.Errorf("%w: %w", ErrAuthorizationUnavailable, err)
}

func (qc *QueryContext) checkCandidateEvidence(ctx context.Context) error {
	if !qc.checksCurrentEvidence() {
		return nil
	}
	// Probe candidates can influence the public retrieval mode even when
	// retrieval returns no evidence.
	retrieved := qc.releaseCandidates
	if retrieved == nil {
		retrieved = qc.RetrievedChunks
	}
	candidates := slices.Concat(qc.Candidates, retrieved)
	if len(candidates) == 0 {
		return nil
	}
	visible := filterEvidenceScope(qc.vectorFilter(), candidates)
	if len(visible) != len(candidates) {
		return errEvidenceOutsideScope
	}
	var previews map[string]string
	if qc.EvidenceVisibility != nil && len(visible) != 0 {
		var probeIDs []string
		if qc.previewRouting != nil {
			probeIDs = qc.previewRouting.documentIDs
		}
		var err error
		visible, previews, err = qc.EvidenceVisibility.VisibleEvidenceWithPreviews(ctx, visible, probeIDs)
		if err != nil {
			return fmt.Errorf("evidence response: %w", err)
		}
	}
	if len(visible) != len(candidates) {
		return ErrEvidenceScopeChanged
	}
	for i, candidate := range candidates {
		docType, _ := candidate.Chunk.Metadata["doc_type"].(string)
		currentDocType, _ := visible[i].Chunk.Metadata["doc_type"].(string)
		if docType != currentDocType || candidate.FileName != visible[i].FileName {
			return ErrEvidenceScopeChanged
		}
	}
	if routing := qc.previewRouting; routing != nil {
		if previews == nil && routing.stage.previews != nil {
			var err error
			previews, err = routing.stage.previews.DocumentPreviews(ctx, routing.documentIDs)
			if err != nil {
				return fmt.Errorf("evidence response: previews: %w", err)
			}
		}
		current := routing.stage.selectRoute(qc, previews, routing.documentIDs)
		if current.mode != routing.original.mode || current.localDocumentID != routing.original.localDocumentID {
			return ErrEvidenceScopeChanged
		}
	}
	return ctx.Err()
}

func visibleChunks(ctx context.Context, chunks []domain.ScoredChunk, visibility domain.DocumentVisibility) ([]domain.ScoredChunk, error) {
	if visibility == nil || len(chunks) == 0 {
		return chunks, nil
	}
	if revVis, ok := visibility.(domain.RevisionVisibility); ok {
		return revVis.VisibleRevisionChunks(ctx, chunks)
	}
	visible, err := visibility.VisibleDocumentIDs(ctx, candidateDocumentIDs(chunks))
	if err != nil {
		return nil, err
	}
	filtered := make([]domain.ScoredChunk, 0, len(chunks))
	for _, sc := range chunks {
		if _, ok := visible[string(sc.Chunk.DocumentID)]; ok {
			filtered = append(filtered, sc)
		}
	}
	return filtered, nil
}

// RetrievalStage retrieves chunks from Pinecone using the determined mode.
type RetrievalStage struct {
	ret        *retriever.Retriever
	visibility domain.DocumentVisibility
}

// NewRetrievalStage creates a RetrievalStage.
func NewRetrievalStage(ret *retriever.Retriever) *RetrievalStage {
	return &RetrievalStage{ret: ret}
}

// NewRetrievalStageWithVisibility creates a stage that checks document availability.
func NewRetrievalStageWithVisibility(ret *retriever.Retriever, vis domain.DocumentVisibility) *RetrievalStage {
	return &RetrievalStage{ret: ret, visibility: vis}
}

// ID returns the stage identifier.
func (s *RetrievalStage) ID() StageID { return StageRetrieval }

// Run retrieves chunks based on the routing decision. Reuses the
// embedding the routing stage already produced for the same query
// to skip one Bedrock embed call per request.
func (s *RetrievalStage) Run(ctx context.Context, qc *QueryContext) error {
	qc.vectorObservesIncarnation = false
	if qc.RetrievalMode != string(retriever.RetrievalModeLocal) {
		// This search covers the scope again. One in a single document does not
		// find what the probe lost.
		qc.lostDocuments = nil
	}
	if qc.SkipRetrieval {
		qc.RetrievedChunks = nil
		qc.TopScore = 0
		return nil
	}
	filter := qc.vectorFilter()
	mode := retriever.RetrievalMode(qc.RetrievalMode)
	if len(qc.QueryEmbedding) == 0 {
		embedding, _, _, err := s.ret.EmbedQuery(ctx, qc.OriginalQuery, filter, 0)
		if err != nil {
			return fmt.Errorf("retrieval_stage: %w", err)
		}
		qc.QueryEmbedding = embedding
	}
	qc.RetrievedChunks = nil
	qc.TopScore = 0
	if err := qc.observeUntaggedEvidence(ctx, s.ret); err != nil {
		return fmt.Errorf("retrieval_stage: %w", err)
	}
	result, err := s.retrieve(ctx, qc, mode, filter)
	qc.untaggedSnapshot = ""
	if err != nil {
		return fmt.Errorf("retrieval_stage: %w", err)
	}
	if err := qc.checkLostDocuments(ctx); err != nil {
		return fmt.Errorf("retrieval_stage: %w", err)
	}
	qc.RetrievedChunks = result.Chunks
	qc.vectorObservesIncarnation = s.ret.ObservesVectorIncarnation()
	qc.releaseCandidates = slices.Clone(result.Chunks)
	qc.RetrievalMode = string(result.Mode)
	if len(result.Chunks) > 0 {
		qc.TopScore = result.Chunks[0].Score
		for _, sc := range result.Chunks[1:] {
			qc.TopScore = max(qc.TopScore, sc.Score)
		}
	}
	return nil
}

func (s *RetrievalStage) retrieve(ctx context.Context, qc *QueryContext, mode retriever.RetrievalMode, filter domain.VectorFilter) (*retriever.Result, error) {
	if qc.evidenceAutoRouting() {
		return s.retrieveRoutedEvidence(ctx, qc, mode, filter)
	}
	if qc.HostedVisibilityRefill {
		return s.ret.RetrieveVisibleWithEmbedding(ctx, qc.QueryEmbedding, mode, qc.LocalDocumentID, qc.MaxChunks, filter, qc.HostedVisibilityExtraRequests, qc.verifyHostedEvidence)
	}
	check := func(ctx context.Context, chunks []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		return scopedChunks(ctx, qc, chunks, s.visibility)
	}
	return s.ret.ForQuestion(qc.OriginalQuery).RetrieveWithVisibility(ctx, qc.QueryEmbedding, mode, qc.LocalDocumentID, qc.MaxChunks, filter, check)
}

func (qc *QueryContext) verifyHostedEvidence(ctx context.Context, chunks []domain.ScoredChunk, scope domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
	chunks = filterEvidenceScope(scope, chunks)
	if len(chunks) == 0 {
		return chunks, false, nil
	}
	visible, err := qc.EvidenceVisibility.VisibleEvidence(ctx, qc.matchObservedEvidence(chunks))
	qc.noteLostDocuments(chunks, visible)
	return visible, len(visible) < len(chunks), err
}

// verifyRoutedHostedEvidence applies the logical scope to canonical IDs on both
// sides. A provider filter keeps the spellings under which the store holds its
// keys, so rows that an earlier check already canonicalized must still satisfy
// the same filter when a fallback checks them again.
func (qc *QueryContext) verifyRoutedHostedEvidence(ctx context.Context, chunks []domain.ScoredChunk, scope domain.VectorFilter) ([]domain.ScoredChunk, bool, error) {
	scope.DocumentIDs = canonicalDocumentIDs(scope.DocumentIDs)
	return qc.verifyHostedEvidence(ctx, canonicalEvidenceIDs(chunks), scope)
}

func (s *RetrievalStage) retrieveRoutedEvidence(ctx context.Context, qc *QueryContext, mode retriever.RetrievalMode, filter domain.VectorFilter) (*retriever.Result, error) {
	if qc.HostedVisibilityRefill {
		if qc.scopedSearchK == 0 {
			return s.ret.RetrieveVisibleWithEmbedding(ctx, qc.QueryEmbedding, mode, qc.LocalDocumentID, qc.MaxChunks, filter, qc.HostedVisibilityExtraRequests, qc.verifyRoutedHostedEvidence)
		}
		probe := retriever.RoutedProbe{Candidates: qc.scopedSearch, SearchK: qc.scopedSearchK, Target: qc.LocalDocumentID, TargetKeys: qc.localDocumentKeys}
		result, err := s.ret.RetrieveVisibleFromProbe(ctx, qc.QueryEmbedding, probe, qc.MaxChunks, filter, qc.HostedVisibilityExtraRequests, qc.verifyRoutedHostedEvidence)
		if err == nil && result.Mode == retriever.RetrievalModeLocal && len(result.Chunks) == 0 {
			return nil, ErrEvidenceScopeChanged
		}
		return result, err
	}

	var result *retriever.Result
	var err error
	ret, scoped := s.ret.ForQuestion(qc.OriginalQuery), qc.scopedSearch
	local := mode == retriever.RetrievalModeLocal
	switch {
	case local:
		result, err = ret.RetrieveEvidenceLocal(ctx, qc.QueryEmbedding, qc.LocalDocumentID, qc.localDocumentKeys, qc.MaxChunks, filter)
		if err == nil && ret.NeedsFill(len(result.Chunks), qc.MaxChunks) {
			scoped = ret.JoinWords(ctx, scoped, qc.QueryEmbedding, filter)
		}
	case qc.scopedSearchK > 0:
		scoped = ret.JoinWords(ctx, scoped, qc.QueryEmbedding, filter)
		result = &retriever.Result{Mode: mode, Chunks: scoped}
	default:
		result, err = ret.RetrieveWithEmbedding(ctx, qc.QueryEmbedding, mode, qc.LocalDocumentID, qc.MaxChunks, filter)
	}
	if err != nil {
		return nil, err
	}
	input := result.Chunks
	if local || qc.scopedSearchK == 0 {
		input = canonicalEvidenceIDs(input)
	}
	if local {
		input = slices.Concat(filterChunksByAllowedDocIDs(input, []string{qc.LocalDocumentID}), scoped)
	}
	chunks, err := scopedChunks(ctx, qc, input, s.visibility)
	if err != nil {
		return nil, fmt.Errorf("visibility: %w", err)
	}
	// Apply K after verification and deduplication so the cache can retain a
	// current chunk that ranked behind a stale or aliased hit.
	result.Chunks = retriever.SelectRoutedChunks(chunks, qc.LocalDocumentID, s.ret.ChunkLimit(qc.MaxChunks))
	if local && len(result.Chunks) == 0 {
		return nil, ErrEvidenceScopeChanged
	}
	return result, nil
}

// filterChunksByAllowedDocIDs restricts chunks to a caller-supplied document-id
// allowlist. Nil means no restriction; a non-nil empty list matches nothing.
// Chunks retain their retrieval order.
func filterChunksByAllowedDocIDs(chunks []domain.ScoredChunk, allowed []string) []domain.ScoredChunk {
	if allowed == nil {
		return chunks
	}
	allowSet := make(map[string]struct{}, len(allowed))
	for _, id := range allowed {
		allowSet[id] = struct{}{}
	}
	out := make([]domain.ScoredChunk, 0, len(chunks))
	for _, sc := range chunks {
		if _, ok := allowSet[string(sc.Chunk.DocumentID)]; ok {
			out = append(out, sc)
		}
	}
	return out
}

// RerankStage optionally reorders retrieved evidence before context selection.
type RerankStage struct {
	reranker retriever.Reranker
	timeout  time.Duration
}

// NewRerankStage creates a stage with a separate budget for optional reranking.
func NewRerankStage(r retriever.Reranker, timeout time.Duration) *RerankStage {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &RerankStage{reranker: r, timeout: timeout}
}

// ID returns the stage identifier.
func (s *RerankStage) ID() StageID { return StageRerank }

// Run preserves retrieval order on an upstream rerank failure or when the rerank
// timeout ends before anything is sent. It propagates every other evidence-check
// failure.
func (s *RerankStage) Run(ctx context.Context, qc *QueryContext) error {
	if qc.AnswerMode == domain.AnswerModeEvidence || s.reranker == nil || len(qc.RetrievedChunks) == 0 {
		return nil
	}
	rerankCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rerankCtx = qc.withProviderEvidenceCheck(rerankCtx)
	if scopeErr := domain.CheckEvidenceBeforeSend(rerankCtx); scopeErr != nil && !qc.rerankTimeoutEndedCheck(ctx, rerankCtx, scopeErr) {
		return fmt.Errorf("rerank_stage: %w", scopeErr)
	}
	var chunks []domain.ScoredChunk
	err := rerankCtx.Err()
	if err == nil {
		passed := domain.PassedEvidenceChecks(rerankCtx)
		chunks, err = s.reranker.Rerank(rerankCtx, qc.OriginalQuery, slices.Clone(qc.RetrievedChunks))
		// The SDK can report cancellation in place of the visibility error.
		if guardErr := domain.RecordedEvidenceCheckError(rerankCtx); guardErr != nil {
			sent := domain.PassedEvidenceChecks(rerankCtx) != passed
			if sent || !qc.rerankTimeoutEndedCheck(ctx, rerankCtx, guardErr) {
				return fmt.Errorf("rerank_stage: %w", guardErr)
			}
			err = rerankCtx.Err()
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("rerank_stage: %w", ctxErr)
	}
	if errors.Is(err, domain.ErrEvidenceCheck) {
		return fmt.Errorf("rerank_stage: %w", err)
	}
	if err == nil {
		err = rerankCtx.Err()
	}
	if err != nil {
		cause := retriever.RerankCause(err)
		attrs := []any{"reason", "upstream"}
		if rerankCtx.Err() != nil {
			attrs[1], cause = "timeout", retriever.RerankCauseTimeout
		}
		attrs = append(attrs, "cause", cause)
		if tracing.RedactIdentifiers(rerankCtx) {
			attrs = append(attrs, "error", tracing.ErrorForTelemetry(rerankCtx, err))
		} else {
			var apiErr smithy.APIError
			if errors.As(err, &apiErr) {
				attrs = append(attrs, "error_code", apiErr.ErrorCode())
			}
			var statusErr *llm.RerankStatusError
			if errors.As(err, &statusErr) {
				attrs = append(attrs, "http_status", statusErr.Status)
			}
		}
		slog.WarnContext(rerankCtx, "reranking failed; retaining vector order", attrs...)
		metrics.FromContext(ctx).Rerank.WithLabelValues("fallback", cause).Inc()
		return nil
	}
	qc.RetrievedChunks = chunks
	metrics.FromContext(ctx).Rerank.WithLabelValues("reranked", "").Inc()
	return nil
}

// rerankTimeoutEndedCheck reports whether checkErr is only the end of the rerank
// timeout while the query still has time. With hosted visibility refill, every
// failed check ends the query.
func (qc *QueryContext) rerankTimeoutEndedCheck(ctx, rerankCtx context.Context, checkErr error) bool {
	if qc.HostedVisibilityRefill || ctx.Err() != nil || rerankCtx.Err() == nil || !errors.Is(checkErr, context.DeadlineExceeded) {
		return false
	}
	// When both deadlines end together, ctx can report its own a moment later.
	deadline, ok := ctx.Deadline()
	return !ok || time.Now().Before(deadline)
}

// SynthesisStage synthesizes a final answer from retrieved chunks.
// Model selection follows the configured synthesis routing policy.
type SynthesisStage struct {
	ambassador        *llm.Ambassador
	cfg               *config.Config
	noEvidenceCatalog *NoEvidenceCatalog
	citationVerifier  CitationVerifier
	longPrompts       longPrompts
}

// NewSynthesisStage creates a SynthesisStage.
func NewSynthesisStage(amb *llm.Ambassador, cfg *config.Config) *SynthesisStage {
	return NewSynthesisStageWithCatalog(amb, cfg, nil)
}

// NewSynthesisStageWithCatalog creates a synthesis stage with fixed no-evidence translations.
func NewSynthesisStageWithCatalog(amb *llm.Ambassador, cfg *config.Config, catalog *NoEvidenceCatalog) *SynthesisStage {
	return &SynthesisStage{ambassador: amb, cfg: cfg, noEvidenceCatalog: catalog}
}

// ID returns the stage identifier.
func (s *SynthesisStage) ID() StageID { return StageSynthesis }

const (
	defaultSynthesisContextBudget = config.DefaultSynthesisContextTokens
	defaultRelativeScoreFloor     = 0.55
	minPartialExcerptTokens       = 64
	maxSynthesisExcerpts          = 100
)

// trimChunksForSynthesis budgets sanitized excerpts in the order of their rank.
// Empty or control-only bodies are dropped before selecting the leading usable
// passage. That leading passage is always retained under the first-candidate
// exception to the relative score floor, including after reranking, while later
// candidates must satisfy the vector floor and output chunk/byte caps.
func trimChunksForSynthesis(ctx context.Context, in []domain.ScoredChunk, budget int, relativeFloor float64) (out []domain.ScoredChunk, truncated []bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	usable := make([]domain.ScoredChunk, 0, len(in))
	for _, sc := range in {
		sc.Chunk.Text = sanitizeExcerpt(sc.Chunk.Text)
		sc.Chunk.SourceLineBoundaries = nil
		if strings.TrimSpace(sc.Chunk.Text) != "" {
			usable = append(usable, sc)
		}
	}
	if len(usable) == 0 {
		return nil, nil, nil
	}
	if budget <= 0 {
		budget, relativeFloor = defaultSynthesisContextBudget, defaultRelativeScoreFloor
	}
	// Reranking may reorder candidates: the floor follows the best vector score
	// and skips weaker candidates instead of ending selection.
	top := 0.0
	hasTop := false
	for _, sc := range usable {
		if !math.IsNaN(sc.Score) && (!hasTop || sc.Score > top) {
			top = sc.Score
			hasTop = true
		}
	}
	floor := top * relativeFloor
	maxExcerpts := min(maxSynthesisExcerpts, max(1, budget))
	maxBytes := (budget*4 + maxExcerpts*3) * utf8.UTFMax

	return selectRankedChunks(ctx, usable, budget, floor, maxExcerpts, maxBytes)
}

func selectRankedChunks(ctx context.Context, usable []domain.ScoredChunk, budget int, floor float64, maxExcerpts, maxBytes int) (out []domain.ScoredChunk, truncated []bool, err error) {
	out = make([]domain.ScoredChunk, 0, min(len(usable), maxExcerpts))
	truncated = make([]bool, 0, min(len(usable), maxExcerpts))
	remaining, usedBytes := budget, 0
	for _, sc := range usable {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(out) >= maxExcerpts {
			break
		}
		if len(out) > 0 && (math.IsNaN(sc.Score) || sc.Score < floor) {
			continue
		}
		tokens := llm.EstimateTokens(sc.Chunk.Text)
		if tokens > remaining || usedBytes+len(sc.Chunk.Text) > maxBytes {
			if (remaining < minPartialExcerptTokens || maxBytes-usedBytes <= 0) && len(out) > 0 {
				break
			}
			if len(out) > 0 && remaining <= 0 {
				break
			}
			body, ok := cutExcerptToBudget(sc.Chunk.Text, remaining, maxBytes-usedBytes, len(out) == 0)
			if !ok {
				if len(out) == 0 {
					continue
				}
				break
			}
			sc.Chunk.Text = body
			out, truncated = append(out, sc), append(truncated, true)
			break
		}
		if len(out) > 0 && remaining == 0 {
			break
		}
		out, truncated = append(out, sc), append(truncated, false)
		remaining -= tokens
		usedBytes += len(sc.Chunk.Text)
	}
	return out, truncated, nil
}

func cutExcerptToBudget(text string, remTokens, remBytes int, allowHardCut bool) (string, bool) {
	if remTokens < 0 || remBytes <= 0 {
		return "", false
	}
	text = string([]rune(text)) // replaces bytes that are not UTF-8
	limit := 0
	var estimate llm.TokenEstimate
	for pos, r := range text {
		estimate.Add(r)
		after := pos + utf8.RuneLen(r)
		if estimate.Count() > remTokens || after > remBytes {
			break
		}
		limit = after
	}
	if limit == 0 {
		return "", false
	}
	end := lastExcerptEnd(text, limit)
	if llm.EstimateTokens(text[:end]) < minPartialExcerptTokens {
		if !allowHardCut {
			return "", false
		}
		end = findNumbers(text).before(limit)
	}
	body := text[:end]
	if strings.TrimSpace(body) == "" {
		return "", false
	}
	return body, true
}

// Run synthesizes a grounded answer in the language of the question.
func (s *SynthesisStage) Run(ctx context.Context, qc *QueryContext) error {
	timeout := 45 * time.Second
	if s.cfg != nil && s.cfg.SynthesisTimeout > 0 {
		timeout = s.cfg.SynthesisTimeout
	}
	synthesisCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	qc.Excerpts, qc.Truncated = nil, nil
	qc.Citations = nil
	qc.CitationCoverage = nil
	if qc.IncludeCitations {
		qc.Citations = make([]Citation, 0)
	}
	minScore := 0.0
	if s.cfg != nil {
		minScore = s.cfg.MinRelevanceScore
	}
	if minScore > 0 {
		filtered := make([]domain.ScoredChunk, 0, len(qc.RetrievedChunks))
		for _, sc := range qc.RetrievedChunks {
			if sc.Score >= minScore {
				filtered = append(filtered, sc)
			}
		}
		qc.RetrievedChunks = filtered
		qc.TopScore = 0
		if len(filtered) > 0 {
			qc.TopScore = filtered[0].Score
			for _, sc := range filtered[1:] {
				qc.TopScore = max(qc.TopScore, sc.Score)
			}
		}
	}
	if err := synthesisCtx.Err(); err != nil {
		return fmt.Errorf("synthesis_stage: %w", err)
	}
	if len(qc.RetrievedChunks) == 0 {
		return s.finishWithoutEvidence(synthesisCtx, qc)
	}

	selection := s.newExcerptSelection()
	if err := selection.fill(synthesisCtx, qc, qc.RetrievedChunks, selection.budget); err != nil {
		return fmt.Errorf("synthesis_stage: %w", err)
	}
	if len(qc.Excerpts) == 0 {
		qc.RetrievedChunks = nil
		return s.finishWithoutEvidence(synthesisCtx, qc)
	}
	if qc.AnswerMode == domain.AnswerModeEvidence {
		qc.FinishReason = domain.FinishReasonEvidenceOnly
		qc.FinalAnswer = ""
		qc.TokenUsage = domain.TokenUsage{}
		qc.ContentLanguage = ""
		qc.ContextTokens = excerptTokens(qc.Excerpts)
		if qc.Stream != nil {
			return qc.Stream.start(synthesisCtx)
		}
		return synthesisCtx.Err()
	}

	result, maxOutput, err := s.answer(synthesisCtx, qc, selection)
	if err != nil {
		return fmt.Errorf("synthesis_stage: %w", err)
	}

	if err := synthesisCtx.Err(); err != nil {
		return fmt.Errorf("synthesis_stage: %w", err)
	}
	qc.FinalAnswer = result.Text
	if strings.TrimSpace(qc.FinalAnswer) == "" {
		return emptySynthesis(result, maxOutput)
	}
	if qc.IncludeCitations {
		cancel()
		if err := s.finalizeCitations(ctx, qc); err != nil {
			return fmt.Errorf("citation support: %w", err)
		}
	}
	switch result.StopReason {
	case "end_turn", "stop_sequence":
		qc.FinishReason = "stop"
	case "max_tokens":
		qc.FinishReason = "max_tokens"
	case "content_filtered", "guardrail_intervened":
		qc.FinishReason = "filtered"
	case "model_context_window_exceeded":
		qc.FinishReason = "context_exceeded"
	}

	// Track token usage.
	if result.Usage != nil {
		qc.TokenUsage.InputTokens = result.Usage.InputTokens
		qc.TokenUsage.OutputTokens = result.Usage.OutputTokens
		qc.TokenUsage.TotalTokens = qc.TokenUsage.InputTokens + qc.TokenUsage.OutputTokens
	}

	slog.DebugContext(ctx, "synthesis completed", "mode", qc.RetrievalMode, "chunks", len(qc.RetrievedChunks), "answer_bytes", len(qc.FinalAnswer))
	return nil
}

// excerptSelection fills a prompt with excerpts. The zero value takes candidates in
// their order.
type excerptSelection struct {
	budget int
	floor  float64
}

func (s *SynthesisStage) newExcerptSelection() excerptSelection {
	if s.cfg == nil {
		return excerptSelection{}
	}
	return excerptSelection{budget: s.cfg.SynthesisContextTokens, floor: s.cfg.SynthesisRelativeScoreFloor}
}

// fill selects the excerpts of qc from candidates within budget. Without a usable
// passage it selects none.
func (e excerptSelection) fill(ctx context.Context, qc *QueryContext, candidates []domain.ScoredChunk, budget int) error {
	chunks, truncated, err := trimChunksForSynthesis(ctx, candidates, budget, e.floor)
	if err != nil || len(chunks) == 0 {
		return err
	}
	qc.ContextChunks = len(chunks)
	qc.Truncated = truncated
	qc.Excerpts = chunks
	qc.CountMethod = ""
	qc.ModelInputTokens = 0
	return nil
}

func excerptTokens(excerpts []domain.ScoredChunk) (tokens int) {
	for _, sc := range excerpts {
		tokens += llm.EstimateTokens(sc.Chunk.Text)
	}
	return tokens
}

// composeRequest builds the prompt from the excerpts of qc and selects the model. A strict
// input profile can leave fewer excerpts in qc. The returned context carries its
// evidence check.
func (s *SynthesisStage) composeRequest(ctx context.Context, qc *QueryContext) (context.Context, llm.Request, error) {
	var llmProvider, guardrailID string
	maxOutput := answerSynthesisMaxOutput
	var strict bool
	var serviceTokens []string
	if s.cfg != nil {
		strict = s.cfg.SynthesisInputProfile != ""
		maxOutput = max(maxOutput, s.cfg.SynthesisMaxOutputTokens)
		llmProvider = s.cfg.LLMProvider
		guardrailID = s.cfg.BedrockGuardrailID
		serviceTokens = s.cfg.ServiceTokens
	}
	var boundary string
	switch {
	case !strict:
		boundary = newBoundary()
	case llmProvider == "openai":
		boundary = newCountingBoundary()
	default:
		boundary = bedrockCountingBoundary(serviceTokens, qc.OriginalQuery, qc.Excerpts)
	}
	builder := synthesisPromptBuilder{
		question: qc.OriginalQuery, includeCitations: qc.IncludeCitations,
		boundary: boundary, guardrail: guardrailID != "",
		maxTokens: maxOutput,
	}
	request, system, prompt := builder.build(qc.Excerpts)

	tokenEst := llm.EstimateTokens(prompt) + llm.EstimateTokens(system)
	qc.ContextTokens = tokenEst

	// SubQueries length > 1 is our cheap multi-need / aggregation
	// signal (set by the decomposition heuristic). The hybrid router
	// uses it to send aggregation queries to the stronger model.
	multiNeed := len(qc.SubQueries) > 1
	modelID, _ := llm.Route(s.cfg, llm.RoutingRequest{
		TaskType:      llm.TaskSynthesis,
		ContextTokens: tokenEst,
		MultiNeed:     multiNeed,
	})

	request.Model = modelID

	// Synthesis is free-form text — never JSON. Use the plain path so
	// the ambassador's JSON-correction retry loop is bypassed even when
	// SYNTHESIS_MODEL=primary routes us through Nova Micro.
	if strict {
		profile, err := s.ambassador.ResolveInputProfile(s.cfg, modelID)
		if err != nil {
			return ctx, llm.Request{}, translatePipelineCountError(err)
		}
		if transportErr := s.ambassador.ValidateSynthesisTransport(profile, qc.Stream != nil); transportErr != nil {
			return ctx, llm.Request{}, translatePipelineCountError(transportErr)
		}
		reservedOutput, err := resolveReservedOutput(profile, maxOutput)
		if err != nil {
			return ctx, llm.Request{}, err
		}
		inputBudget := profile.ContextWindow - reservedOutput
		if inputBudget <= 0 {
			return ctx, llm.Request{}, fmt.Errorf("%w: output reserve %d exceeds window %d", ErrSynthesisInputTooLarge, reservedOutput, profile.ContextWindow)
		}
		builder.modelID, builder.maxTokens = modelID, reservedOutput
		if qc.Authorization != nil || qc.EvidenceVisibility != nil || qc.HostedVisibilityRefill || qc.RequireCitationScope {
			builder.evidenceCheck = qc.checkStrictEvidence
		}
		outcome, err := budgetStrictSynthesisInput(ctx, s.ambassador, s.cfg, builder, profile, inputBudget, qc.Excerpts, qc.Truncated)
		if err != nil {
			return ctx, llm.Request{}, err
		}
		qc.Excerpts = outcome.chunks
		qc.Truncated = outcome.truncated
		qc.ContextChunks = len(outcome.chunks)
		qc.ContextTokens = llm.EstimateTokens(outcome.prompt) + llm.EstimateTokens(outcome.system)
		qc.CountMethod = string(outcome.count.Method)
		qc.ModelInputTokens = outcome.count.InputTokens
		request = outcome.request
		ctx = builder.disclosureContext(ctx, outcome.chunks)
		if err := domain.CheckEvidenceBeforeSend(ctx); err != nil {
			return ctx, llm.Request{}, err
		}
	}
	return ctx, request, nil
}
