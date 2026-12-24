package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// endRecords lets the records of all exchanges end, as time does.
func (s *hostedService) endRecords(ctx context.Context, t *testing.T) {
	t.Helper()
	_, err := s.pg.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=now()-interval '1 second' WHERE vector_mutation_pending`)
	require.NoError(t, err)
}

// TestHostedCommandPaysNothingForABusyDocument starts the next run at once after a kill, before the record of the
// killed one has ended.
func TestHostedCommandPaysNothingForABusyDocument(t *testing.T) {
	for name, step := range map[string]string{"before the exchange": "query", "before the last deletion": "delete"} {
		t.Run(name, func(t *testing.T) {
			s, ctx := startHosted(t, false), t.Context()
			id := s.uploads(ctx, t, 1, 12)[0]
			cfg := hostedConfig(20, false)
			process, index := s.killable(ctx, t), s.command()
			index.before = func(op string, _ int) error {
				process.dead.CompareAndSwap(false, op == step)
				if process.dead.Load() {
					return errKilled
				}
				return nil
			}
			_, err := s.recutAs(ctx, t, process.Client, index, cfg, recutOptions(cfg))
			require.Error(t, err)

			outdated := recutOptions(cfg)
			outdated.Outdated = true
			for _, opts := range []options{recutOptions(cfg), outdated, {MaxDocuments: 10}} {
				rep, runErr := s.recut(ctx, t, s.command(), cfg, opts)
				require.NoError(t, runErr)
				require.Equal(t, 1, rep.Busy, "%+v", rep)
				require.Zero(t, rep.EmbeddingCalls)
				require.False(t, rep.Complete)
				require.Contains(t, rep.NextStep, "wait until")
			}
			s.endRecords(ctx, t)
			rep, err := s.recut(ctx, t, s.command(), cfg, outdated)
			require.NoError(t, err)
			require.Equal(t, []int{0, 1, 1}, []int{rep.Busy, rep.Finished, rep.Cut + rep.Equal})
			require.True(t, rep.Complete)
			s.chunks(ctx, t, id)
		})
	}
}

// TestHostedCommandWhoseRecordEnds lets the record end while the command still works, as after a computer slept.
func TestHostedCommandWhoseRecordEnds(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprintf("published %t", published), func(t *testing.T) {
			s, ctx := startHosted(t, false), t.Context()
			id := s.uploads(ctx, t, 1, 12)[0]
			cfg := hostedConfig(20, false)
			index := s.command()
			if published {
				index.before = func(op string, n int) error {
					if op == "delete" && n == 1 {
						s.endRecords(ctx, t)
						return status.Error(codes.Unavailable, "down")
					}
					return nil
				}
			} else {
				index.after = func(op string, _ int) error {
					if op == "query" {
						s.endRecords(ctx, t)
					}
					return nil
				}
			}
			rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
			require.NoError(t, err)
			require.Equal(t, []int{btoi(published), btoi(!published), 1}, []int{rep.Cut, rep.Changed, rep.Unfinished}, "%+v", rep)
			require.False(t, rep.Complete)
			rep, err = s.recut(ctx, t, s.command(), cfg, recutOptions(cfg))
			require.NoError(t, err)
			require.Equal(t, 1, rep.Finished)
			require.True(t, rep.Complete)
			s.chunks(ctx, t, id) // Fails when a vector is left.
		})
	}
}

// TestHostedCommandNamesWhatIsLeft hides the new vectors of one document of two and refuses all deletions.
func TestHostedCommandNamesWhatIsLeft(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		ids := s.uploads(ctx, t, 2, 12)
		known := s.index.IDs()
		cfg := hostedConfig(20, manifest)
		cfg.IndexVisibilityTimeout = 500 * time.Millisecond
		index := s.command()
		index.hidden = func(id string) bool { return strings.HasPrefix(id, ids[0]) && !slices.Contains(known, id) }
		index.before = func(op string, _ int) error {
			if op == "delete" {
				return status.Error(codes.Unavailable, "down")
			}
			return nil
		}
		rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, []int{1, 2, 1}, []int{rep.Cut, rep.Unfinished, len(rep.Failed)}, "%+v", rep)
		require.False(t, rep.Complete)

		s.endRecords(ctx, t)
		index = s.command()
		index.hidden = func(id string) bool { return !slices.Contains(known, id) }
		opts := recutOptions(cfg)
		opts.MaxDocuments = 2
		rep, err = s.recut(ctx, t, index, cfg, opts)
		require.NoError(t, err)
		require.Equal(t, []int{1, 0}, []int{len(rep.Failed), rep.Unfinished})
		require.NotContains(t, rep.NextStep, "upload", "another run can still cut the document")
	})
}

// TestHostedCommandStopsWaitingAfterADeletion deletes a document whose new vectors the index does not show.
func TestHostedCommandStopsWaitingAfterADeletion(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		id := s.uploads(ctx, t, 1, 12)[0]
		known := s.index.IDs()
		cfg := hostedConfig(20, manifest)
		index := s.command()
		index.hidden = func(id string) bool { return !slices.Contains(known, id) }
		index.after = func(op string, n int) error {
			if op == "query" && n == 1 {
				_ = s.remove(ctx, id) // Tagged vectors answer busy, and the document is hidden all the same.
			}
			return nil
		}
		rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, []int{1, 0, 0}, []int{rep.Changed, rep.Unfinished, len(rep.Failed)}, "%+v", rep)
		require.Equal(t, 1, index.counts.queries)
	})
}

// TestHostedCommandAfterAFailedExchange lets PostgreSQL refuse the exchange of the second document of three, or end the
// session at its commit, so that nobody knows whether it took effect.
func TestHostedCommandAfterAFailedExchange(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		for name, tt := range map[string]struct {
			does string
			left int
		}{
			"refused":     {does: `RAISE EXCEPTION 'refused'`},
			"unconfirmed": {does: `PERFORM pg_terminate_backend(pg_backend_pid())`, left: 1},
		} {
			t.Run(name, func(t *testing.T) {
				s, ctx := startHosted(t, manifest), t.Context()
				ids := s.uploads(ctx, t, 3, 12)
				before := len(s.records(ids[1]))
				_, err := s.pg.Pool.Exec(ctx, `CREATE FUNCTION fail_exchange() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+tt.does+`; RETURN NULL; END $$;
					CREATE CONSTRAINT TRIGGER fail_exchange AFTER INSERT ON chunks DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.document_id='`+ids[1]+`') EXECUTE FUNCTION fail_exchange()`)
				require.NoError(t, err)
				cfg := hostedConfig(20, manifest)
				rep, err := s.recut(ctx, t, s.command(), cfg, recutOptions(cfg))
				require.ErrorContains(t, err, ids[1])
				require.Equal(t, []int{2, tt.left}, []int{rep.Cut, rep.Unfinished}, "%+v", rep)
				require.Equal(t, ids[0], rep.NextAfter, "the next run begins with the document that failed")
				if tt.left > 0 {
					require.Greater(t, len(s.records(ids[1])), before, "both sets of vectors stay while either can be the current one")
				}
				_, err = s.pg.Pool.Exec(ctx, `DROP TRIGGER fail_exchange ON chunks`)
				require.NoError(t, err)
				s.endRecords(ctx, t)
				opts := recutOptions(cfg)
				opts.After = rep.NextAfter
				rep, err = s.recut(ctx, t, s.command(), cfg, opts)
				require.NoError(t, err)
				require.Equal(t, []int{1, 1}, []int{rep.Cut, rep.Equal})
				s.sweep(ctx, t)
				for _, id := range ids {
					s.chunks(ctx, t, id)
				}
			})
		}
	})
}

// TestHostedCommandStopsTheEmbedding interrupts the run while a document is embedded. The one before is exchanged.
func TestHostedCommandStopsTheEmbedding(t *testing.T) {
	s, ctx := startHosted(t, false), t.Context()
	first := s.uploads(ctx, t, 2, 40)[0]
	cfg := hostedConfig(20, false)
	cfg.EmbedConcurrency = 1
	one, err := s.recut(ctx, t, s.command(), cfg, options{MaxDocuments: 1})
	require.NoError(t, err)
	interrupted, interrupt := context.WithCancel(ctx)
	defer interrupt()
	var calls atomic.Int64
	var out bytes.Buffer
	index := s.command()
	err = execute(interrupted, cfg, s.pg, recutOptions(cfg), providers{
		index: func(context.Context, *config.Config) (*pcstore.Client, error) {
			return pcstore.NewClientForIndex(index, cfg, "recut.test"), nil
		},
		embedder: func(context.Context, *config.Config) (domain.EmbeddingProvider, error) {
			return embedderFunc(func(ctx context.Context, text string) ([]float32, error) {
				if calls.Add(1) == one.EmbeddingCalls+2 {
					interrupt()
				}
				return textEmbedder(ctx, text)
			}), nil
		},
	}, &out)
	require.ErrorIs(t, err, context.Canceled)
	require.LessOrEqual(t, calls.Load(), one.EmbeddingCalls+3)
	var rep report
	require.NoError(t, json.Unmarshal(out.Bytes(), &rep))
	require.Equal(t, 1, rep.Cut)
	require.Equal(t, first, rep.NextAfter)
	s.chunks(ctx, t, first)
}

// TestHostedCommandWithTheServingLogin uses only the documented rights of a restricted login, first in service mode
// and then on a corpus in grants mode.
func TestHostedCommandWithTheServingLogin(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := openHosted(t, manifest), t.Context()
		_, err := s.pg.ActivateDeletion(ctx)
		require.NoError(t, err)
		tenant, principal, id := uuid.NewString(), uuid.NewString(), uuid.NewString()
		var revision int64
		require.NoError(t, s.pg.Pool.QueryRow(ctx, `SELECT revision FROM grant_catalog_policy_revision`).Scan(&revision))
		batch, err := json.Marshal(map[string]any{
			"batch_id": uuid.NewString(), "expected_revision": revision,
			"tenants":            []map[string]any{{"tenant_id": tenant}},
			"collections":        []map[string]any{{"tenant_id": tenant, "collection": "manuals"}},
			"principals":         []map[string]any{{"tenant_id": tenant, "principal_id": principal, "issuer": "synthetic", "subject": "owner", "enabled": true}},
			"create_permissions": []map[string]any{{"tenant_id": tenant, "principal_id": principal, "collection": "manuals", "can_create": true}},
		})
		require.NoError(t, err)
		_, err = s.pg.ImportGrantBatch(ctx, bytes.NewReader(batch), false)
		require.NoError(t, err)
		accepted, err := s.pg.AcceptDocument(ctx, domain.AcceptRequest{
			Document:    domain.Document{ID: domain.DocumentID(id), Content: article("an owned text", 40)},
			Fingerprint: "owned", DocType: "manual", Collection: "manuals", MaxPending: 100, ContentDedup: domain.ContentDedupOff, SupportsScopedVectors: true,
			Owner: &domain.OwnerBinding{Principal: domain.Principal{ID: principal, TenantID: tenant}, Incarnation: uuid.NewString(), ValidUntil: time.Now().Add(time.Minute)},
		})
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
		s.serve(t, 120)
		require.Eventually(t, func() bool {
			var state string
			require.NoError(t, s.pg.Pool.QueryRow(ctx, `SELECT status FROM documents WHERE id=$1`, id).Scan(&state))
			return state == "completed"
		}, 20*time.Second, 20*time.Millisecond)
		s.stop()

		dsn := s.pg.Pool.Config().ConnString()
		roles := map[string]string{}
		for _, role := range []string{"quarry_service", "quarry_operator", "quarry_auditor"} {
			roles[role] = pgtest.Role(t, dsn, role)
			_, err = s.pg.Pool.Exec(ctx, `CREATE ROLE `+pgx.Identifier{roles[role]}.Sanitize()+` LOGIN PASSWORD 'fixture-password'`)
			require.NoError(t, err)
		}
		markers := []string{"GRANT USAGE ON SCHEMA public", "GRANT SELECT (state) ON public.vector_generations TO quarry_service"}
		if manifest {
			markers = append(markers, "ON public.hosted_vector_manifests,")
		}
		for _, marker := range markers {
			_, err = s.pg.Pool.Exec(ctx, pgtest.ReplaceRoles(pgtest.PublishedSQL(t, "../../docs", "grant-catalog.md", marker), roles))
			require.NoError(t, err)
		}
		service, err := pgstore.NewCorpusClient(ctx, dsn, "", func(cfg *pgxpool.Config) {
			cfg.ConnConfig.User, cfg.ConnConfig.Password = roles["quarry_service"], "fixture-password"
			cfg.MaxConns = 1
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, service.Close(context.Background())) })

		for size, mode := range map[int]string{40: config.AuthzModeService, 20: config.AuthzModeGrants} {
			_, err = s.pg.Pool.Exec(ctx, `UPDATE grant_catalog_corpus_mode SET authz_mode=$1`, mode)
			require.NoError(t, err)
			cfg := hostedConfig(size, manifest)
			cfg.AuthzMode = mode
			rep, runErr := s.recutAs(ctx, t, service, s.command(), cfg, recutOptions(cfg))
			require.NoError(t, runErr)
			require.Equal(t, 1, rep.Cut)
			require.True(t, rep.Complete)
			s.sweep(ctx, t)
			for _, chunk := range s.chunks(ctx, t, id) {
				require.Contains(t, chunk.Record, tenant, "a search in grants mode selects by the tenant")
			}
		}
		_, err = s.pg.Pool.Exec(ctx, `REVOKE DELETE ON chunks FROM `+pgx.Identifier{roles["quarry_service"]}.Sanitize())
		require.NoError(t, err)
		cfg := hostedConfig(60, manifest)
		cfg.AuthzMode = config.AuthzModeGrants
		refused, err := s.recutAs(ctx, t, service, s.command(), cfg, recutOptions(cfg))
		require.ErrorContains(t, err, "the login needs DELETE on chunks;")
		require.Zero(t, refused.EmbeddingCalls)
	})
}

// TestHostedCommandRepeatsTheSearchForLeftVectors finishes a killed exchange while the index refuses requests.
func TestHostedCommandRepeatsTheSearchForLeftVectors(t *testing.T) {
	s, ctx := startHosted(t, false), t.Context()
	id := s.uploads(ctx, t, 1, 12)[0]
	cfg := hostedConfig(20, false)
	process, index := s.killable(ctx, t), s.command()
	index.before = func(op string, _ int) error {
		process.dead.CompareAndSwap(false, op == "delete")
		if process.dead.Load() {
			return errKilled
		}
		return nil
	}
	_, err := s.recutAs(ctx, t, process.Client, index, cfg, recutOptions(cfg))
	require.Error(t, err)
	single := *cfg
	single.PineconeMaxAttempts = 1
	finish := func(before func(op string, n int) error) (store *hostedStore, requests *commandIndex, done bool, err error) {
		s.endRecords(ctx, t)
		requests = s.command()
		requests.before = before
		store = newHostedStore(cfg, s.pg, pcstore.NewClientForIndex(requests, &single, "recut.test"))
		_, err = store.LoadStoredDocument(ctx, id)
		require.NoError(t, err)
		require.True(t, store.loaded.Unfinished)
		done, err = store.finish(ctx)
		return store, requests, done, err
	}

	store, requests, _, err := finish(func(op string, _ int) error {
		if op == "delete" {
			return status.Error(codes.Unavailable, "down")
		}
		return nil
	})
	require.ErrorContains(t, err, "remove the vectors of an interrupted run")
	require.Equal(t, cfg.PineconeMaxAttempts, requests.counts.deletes, "a deletion that failed is not repeated together with the search")
	require.False(t, store.requests.limit.lowered)

	store, requests, done, err := finish(func(op string, n int) error {
		if op != "list" || n > 2 {
			return nil
		}
		var renewed bool
		require.NoError(t, s.pg.Pool.QueryRow(ctx, `SELECT vector_mutation_until>now()+interval '10 seconds' FROM documents WHERE id=$1`, id).Scan(&renewed))
		require.True(t, renewed, "search %d has the time for one more request", n)
		if n == 2 {
			return nil
		}
		_, slowErr := s.pg.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=now()+interval '5 seconds' WHERE id=$1`, id)
		require.NoError(t, slowErr)
		return status.Error(codes.ResourceExhausted, "too many requests")
	})
	require.NoError(t, err)
	require.True(t, done)
	require.True(t, store.requests.limit.lowered, "a refused search lowers the limit like every other request")
	require.GreaterOrEqual(t, requests.counts.lists, 2)
	s.chunks(ctx, t, id) // Fails when a vector is left.
}

// TestHostedLimitsBeforeTheEmbeddings needs no database.
func TestHostedLimitsBeforeTheEmbeddings(t *testing.T) {
	cfg := hostedConfig(20, false)
	single := *cfg
	single.PineconeMaxAttempts = 1
	index := &commandIndex{MemoryIndex: pcstore.NewMemoryIndex(dimensions)}
	store := newHostedStore(cfg, nil, pcstore.NewClientForIndex(index, &single, "recut.test"))
	id := domain.DocumentID(uuid.NewString())
	load := func(chunks int) *pipeline.IngestContext {
		stored := &pgstore.StoredDocument{ID: id, Incarnation: uuid.NewString(), DocType: "manual", Collection: "manuals"}
		ic := pipeline.NewIngestContext(id, "", nil)
		for i := range chunks {
			stored.Chunks = append(stored.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprintf("%032x", i+1)), DocumentID: id, Index: i, Text: fmt.Sprint("text ", i), Embedding: []float32{1, 0, 0, 0}})
		}
		ic.Chunks = slices.Clone(stored.Chunks)
		store.loaded = &pgstore.HostedDocument{StoredDocument: stored, Form: pgstore.TaggedVectors, Version: uuid.NewString()}
		return ic
	}
	for chunks, want := range map[int]string{pcstore.MaxVisibleVectors: "", pcstore.MaxVisibleVectors + 1: tooManyChunks} {
		_, reason, err := store.label(t.Context(), load(chunks))
		require.NoError(t, err)
		require.Equal(t, want, reason)
	}
	require.Equal(t, cfg.PineconeTimeout+30*time.Second, store.hold(), "the record outlasts a request that gets no answer")
	store.watermark = true
	_, reason, err := store.label(t.Context(), load(pcstore.MaxVisibleVectors+1))
	require.NoError(t, err)
	require.Empty(t, reason, "one confirmation covers all writes")
	large := load(1)
	large.Chunks[0].Text = strings.Repeat("a long text ", 4000)
	_, reason, err = store.label(t.Context(), large)
	require.NoError(t, err)
	require.Contains(t, reason, "a record of the index cannot hold a chunk")

	// A refused fetch repeats only its own page.
	ic := load(1100)
	ic.VectorRevision, ic.VectorAttempt = store.loaded.Incarnation, store.loaded.Version
	require.NoError(t, pipeline.LabelVectors(ic))
	require.NoError(t, store.index.Upsert(t.Context(), "", ic.Chunks))
	index.before = func(op string, n int) error {
		if op == "fetch" && n == 10 {
			return status.Error(codes.ResourceExhausted, "too many requests")
		}
		return nil
	}
	positions := make([]int, 1100)
	for i := range positions {
		positions[i] = i
	}
	vectors, err := store.StoredVectors(t.Context(), id, positions)
	require.NoError(t, err)
	require.Len(t, vectors, 1100)
	require.Equal(t, 11+1, index.counts.fetches)

	group := &recutter{group: []*hostedCut{{chunks: make([]domain.Chunk, groupChunks-1)}}}
	require.False(t, group.groupIsFull())
	group.group = append(group.group, &hostedCut{chunks: make([]domain.Chunk, 1)})
	require.True(t, group.groupIsFull())
}
