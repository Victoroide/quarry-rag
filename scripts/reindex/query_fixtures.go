package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// Origins of the query vectors of a verification, as the report names them.
const (
	queriesStored   = "stored"
	queriesComputed = "computed"
	queriesFixtures = "fixtures"
)

// errNoQueryVectors refuses a comparison of two models without vectors of the new one.
var errNoQueryVectors = errors.New("the live vectors come from another or an unknown model: pass -max-embed-calls with at least -sample-size, or -query-fixtures")

type queryVectors struct {
	TextHash string    `json:"text_sha256"`
	Source   []float32 `json:"source"`
	Target   []float32 `json:"target"`
}

type queryFixtures struct {
	SourceProfile string                  `json:"source_profile_hash"`
	TargetProfile string                  `json:"target_profile_hash"`
	Queries       map[string]queryVectors `json:"queries"`
}

// queryOrigin says where the vectors of the matched queries come from. It is empty
// when the target needs vectors of its own and the invocation permits none.
func queryOrigin(opts options, source, target domain.EmbeddingProfile, sourceQueryOnly bool) string {
	switch {
	case !sourceQueryOnly && source.SameEmbeddingSpace(target):
		return queriesStored
	case opts.QueryFixtures != "":
		return queriesFixtures
	case opts.MaxEmbedCalls > 0:
		return queriesComputed
	}
	return ""
}

func (v *verifier) queryVectors(ctx context.Context, sample []sampleChunk, rep *verifyReport) (map[string]queryVectors, error) {
	ids := make([]string, len(sample))
	sourceKeys := make([]string, len(sample))
	for i, c := range sample {
		ids[i] = c.id
		sourceKeys[i] = c.sourceKey
		if sourceKeys[i] == "" {
			sourceKeys[i] = c.id
		}
	}
	rep.Sample.QueryVectors = queryOrigin(v.opts, v.sourceProfile, v.profile, v.sourceQueryOnly)
	if rep.Sample.QueryVectors == queriesStored || rep.Sample.QueryVectors == queriesComputed {
		if v.opts.QueryFixtures != "" {
			return nil, errors.New("-query-fixtures is only needed for different embedding spaces")
		}
		source, err := fetchAll(ctx, v.source, sourceKeys)
		if err != nil {
			return nil, err
		}
		queries := make(map[string]queryVectors, len(source))
		var computed []string
		var inputs []embedInput
		for i, c := range sample {
			chunk, ok := source[sourceKeys[i]]
			if !c.sourceIdentity.matches(v.sourceTagged, chunk, ok) || sha256.Sum256([]byte(chunk.Text)) != c.textHash {
				continue
			}
			queries[c.id] = queryVectors{TextHash: fmt.Sprintf("%x", c.textHash), Source: chunk.Embedding, Target: chunk.Embedding}
			computed = append(computed, c.id)
			inputs = append(inputs, embedInput{documentID: string(c.sourceIdentity.documentID), chunkID: c.sourceIdentity.chunkID, name: c.name, text: chunk.Text, lineKey: c.lineKey})
		}
		if rep.Sample.QueryVectors == queriesComputed {
			return queries, v.computeTargetQueries(ctx, queries, computed, inputs, rep)
		}
		return queries, v.compareWithLive(ctx, queries, computed, inputs, rep)
	}

	rep.Sample.SourceProfile = v.sourceProfile.Hash()
	rep.Sample.ChunkIDs = ids
	if v.opts.QueryFixtures == "" {
		// The preview names the chunks and the source profile that a fixture file needs.
		v.fail(rep, "%s", errNoQueryVectors)
		return nil, nil
	}
	fixtures, err := readQueryFixtures(v.opts.QueryFixtures, v.opts.MaxBytes)
	if err != nil {
		return nil, fmt.Errorf("read query fixtures: %w", err)
	}
	if fixtures.SourceProfile != rep.Sample.SourceProfile || fixtures.TargetProfile != v.profile.Hash() {
		return nil, errors.New("the query fixture profiles differ from the source query and recorded target profiles")
	}
	return fixtures.Queries, nil
}

// computeTargetQueries replaces the target side of queries with vectors that the
// configured model computes now. A query read from the target would compare the
// target with itself, so the staged vector serves only to show which model wrote
// it: the same model gives one text the same vector again.
func (v *verifier) computeTargetQueries(ctx context.Context, queries map[string]queryVectors, ids []string, inputs []embedInput, rep *verifyReport) error {
	vectors, err := embedInputs(ctx, v.embed, v.profile.Dimensions, inputs, v.opts.MaxEmbedCalls, &rep.Sample.EmbeddingCalls)
	var stop errStop
	if errors.As(err, &stop) {
		return fmt.Errorf("the provider limits the rate and the calls left do not cover the sample after %d calls: pass a higher -max-embed-calls", rep.Sample.EmbeddingCalls)
	}
	if err != nil {
		return err
	}
	if mixErr := v.mixStagedLines(ctx, inputs, vectors); mixErr != nil {
		return mixErr
	}
	foreign, err := v.foreignVectors(ctx, ids, inputs, vectors)
	if err != nil {
		return err
	}
	for i, id := range ids {
		q := queries[id]
		q.Target = vectors[i]
		queries[id] = q
	}
	if foreign > 0 {
		v.fail(rep, "%d of %d sampled chunks were staged with another model", foreign, len(ids))
	}
	return nil
}

// mixStagedLines gives the computed vectors of rows the line of their sheet, as staging does. The
// line comes from the staged vector of its own chunk, so it needs no call. One that is missing
// there counts in the coverage, and a vector without its line stays above SameModelSimilarity.
func (v *verifier) mixStagedLines(ctx context.Context, inputs []embedInput, vectors [][]float32) error {
	var keys []string
	for _, in := range inputs {
		if in.lineKey != "" {
			keys = append(keys, in.lineKey)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	staged, err := fetchAll(ctx, v.target, slices.Compact(keys))
	if err != nil {
		return fmt.Errorf("read the staged vectors of sheets: %w", err)
	}
	for i, in := range inputs {
		if line, ok := staged[in.lineKey]; ok {
			if mixed, mixErr := domain.MixSheetLine(vectors[i], line.Embedding); mixErr == nil {
				vectors[i] = mixed
			}
		}
	}
	return nil
}

// compareWithLive fails the verification when the target and the current target
// record one model but hold vectors of two for the same text. Staging computes a
// vector only where it found none to copy, so this shows a provider that serves
// another model under the same name.
func (v *verifier) compareWithLive(ctx context.Context, queries map[string]queryVectors, ids []string, inputs []embedInput, rep *verifyReport) error {
	live := make([][]float32, len(ids))
	for i, id := range ids {
		live[i] = queries[id].Source
	}
	foreign, err := v.foreignVectors(ctx, ids, inputs, live)
	if err != nil {
		return err
	}
	if foreign > 0 {
		v.fail(rep, "%d of %d sampled chunks have a staged vector of another model than their live vector, although both indexes record the same model: if the provider changed the model under its name, stage a new generation whose profile has another model_revision", foreign, len(ids))
	}
	return nil
}

// foreignVectors counts the staged vectors that another model must have written
// than the given vectors of the same texts. A missing, invalid or different record
// is counted by the coverage, and an invalid given vector leaves its chunk unmeasured.
func (v *verifier) foreignVectors(ctx context.Context, ids []string, inputs []embedInput, vectors [][]float32) (int, error) {
	staged, err := fetchAll(ctx, v.target, ids)
	if err != nil {
		return 0, err
	}
	foreign := 0
	for i, id := range ids {
		record, ok := staged[id]
		if !ok || record.Text != inputs[i].text || validVector(record.Embedding, v.profile.Dimensions) != nil {
			continue
		}
		if similarity, valid := domain.CosineSimilarity(record.Embedding, vectors[i]); valid && similarity < domain.SameModelSimilarity {
			foreign++
		}
	}
	return foreign, nil
}

func readQueryFixtures(path string, maxBytes int64) (queryFixtures, error) {
	var fixtures queryFixtures
	cleanPath := filepath.Clean(path)
	info, err := os.Stat(cleanPath)
	if err != nil {
		return fixtures, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return fixtures, errors.New("query fixtures must be a regular file within -max-bytes")
	}
	file, err := os.Open(cleanPath)
	if err != nil {
		return fixtures, err
	}
	defer func() { _ = file.Close() }()
	limited := &io.LimitedReader{R: file, N: maxBytes}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fixtures); err != nil {
		return fixtures, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return fixtures, errors.New("expected a single query fixture object")
	}
	if limited.N == 0 {
		var extraByte [1]byte
		if _, err := file.Read(extraByte[:]); err != io.EOF {
			return fixtures, errors.New("query fixtures exceed -max-bytes")
		}
	}
	return fixtures, nil
}
