package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const exchangeHold = time.Minute

var hostedForms = map[string]VectorForm{"tagged": TaggedVectors, "manifest": ManifestVectors}

func hostedDatabase(t *testing.T) *Client {
	t.Helper()
	c := activatedDatabase(t)
	c.EnableHostedVectorManifests(true)
	return c
}

// hostedChunks cuts a text and names the vectors as an upload to a hosted index does.
func hostedChunks(ctx context.Context, form VectorForm, id domain.DocumentID, incarnation, version, text string, size int) []domain.Chunk {
	chunks := recutChunks(ctx, id, text, size)
	for i := range chunks {
		switch form {
		case TaggedVectors:
			chunks[i].Metadata[domain.VectorRevisionKey], chunks[i].Metadata[domain.VectorAttemptKey] = incarnation, version
		case ManifestVectors:
			chunks[i].RevisionID, chunks[i].VectorIncarnation = version, incarnation
			chunks[i].VectorID = domain.FormatRevisionVectorID(id, version, i)
		}
	}
	return chunks
}

// storeHosted ingests a text as a worker with a hosted index does, and returns the version of its vectors.
func storeHosted(ctx context.Context, t *testing.T, c *Client, form VectorForm, text string, size int) (id domain.DocumentID, version string) {
	t.Helper()
	id = acceptRollbackDocument(ctx, t, c, text, form == TaggedVectors, false).id
	job, err := c.ClaimJob(ctx, "hosted-exchange", time.Minute, 5)
	require.NoError(t, err)
	require.Equal(t, id, job.Document.ID)
	version = job.LeaseToken
	if form == ManifestVectors {
		version = uuid.NewString()
		job.RevisionID = version
	}
	chunks := hostedChunks(ctx, form, id, job.Incarnation, version, text, size)
	if form == ManifestVectors {
		manifest := exchangeManifest(&HostedDocument{StoredDocument: &StoredDocument{ID: id, Incarnation: job.Incarnation}}, version, chunks)
		manifest.Attempt, manifest.LeaseToken = job.Attempts, job.LeaseToken
		require.NoError(t, c.PersistVectorManifest(ctx, *job, manifest))
	}
	done, err := c.CompleteJob(ctx, *job, chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	return id, version
}

func loadHosted(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) *HostedDocument {
	t.Helper()
	doc, err := c.LoadHostedDocument(ctx, string(id))
	require.NoError(t, err)
	require.NotNil(t, doc)
	return doc
}

type hostedCut struct {
	doc      *HostedDocument
	exchange *HostedExchange
	chunks   []domain.Chunk
}

func beginHosted(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID, size int, hold time.Duration) hostedCut {
	t.Helper()
	cut := hostedCut{doc: loadHosted(ctx, t, c, id)}
	version := uuid.NewString()
	cut.chunks = hostedChunks(ctx, cut.doc.Form, id, cut.doc.Incarnation, version, cut.doc.Text, size)
	var err error
	cut.exchange, err = c.BeginHostedExchange(ctx, cut.doc, version, cut.chunks, hold)
	require.NoError(t, err)
	return cut
}

// currentHits returns how many of the vectors a search accepts.
func currentHits(ctx context.Context, t *testing.T, c *Client, chunks []domain.Chunk) int {
	t.Helper()
	hits := make([]domain.ScoredChunk, len(chunks))
	for i := range chunks {
		hits[i].Chunk = chunks[i]
	}
	visible, err := Visibility{Pool: c.Pool}.VisibleEvidence(ctx, hits)
	require.NoError(t, err)
	return len(visible)
}

// expireClaim lets the time of a claim end at once.
func expireClaim(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) {
	t.Helper()
	tag, err := c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=clock_timestamp() WHERE id=$1 AND vector_mutation_pending`, string(id))
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

type vectorRecord struct {
	claim, uncertain, deleteUncertain bool
	writing                           int
}

func readRecord(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) (r vectorRecord) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT vector_mutation_pending OR vector_mutation_claim IS NOT NULL OR vector_mutation_until IS NOT NULL,
		vector_mutation_uncertain,vector_delete_uncertain,(SELECT count(*) FROM hosted_vector_manifests m WHERE m.document_id=d.id AND m.state='writing')
		FROM documents d WHERE id=$1`, string(id)).Scan(&r.claim, &r.uncertain, &r.deleteUncertain, &r.writing))
	return r
}

func TestHostedExchangePublishesTheNewCutAtOnce(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	for name, form := range hostedForms {
		t.Run(name, func(t *testing.T) {
			id, version := storeHosted(ctx, t, c, form, recutText+name, 40)
			doc := loadHosted(ctx, t, c, id)
			require.Equal(t, form, doc.Form)
			require.Equal(t, version, doc.Version)
			require.False(t, doc.Unfinished)
			earlier := hostedChunks(ctx, form, id, doc.Incarnation, version, doc.Text, 40)
			require.Equal(t, len(earlier), currentHits(ctx, t, c, earlier))

			cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
			require.NotNil(t, cut.exchange)
			require.Greater(t, len(cut.chunks), len(earlier))
			require.Equal(t, len(earlier), currentHits(ctx, t, c, earlier), "the earlier cut answers until the exchange")
			require.Zero(t, currentHits(ctx, t, c, cut.chunks), "vectors that are not published are no evidence")
			open, err := c.RenewHostedExchange(ctx, cut.exchange)
			require.NoError(t, err)
			require.True(t, open)

			now := time.Now().UTC()
			published, err := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{Visibility: domain.VisibilitySampleSeen, ObservedAt: &now})
			require.NoError(t, err)
			require.True(t, published)
			require.Zero(t, currentHits(ctx, t, c, earlier))
			require.Equal(t, len(cut.chunks), currentHits(ctx, t, c, cut.chunks))
			require.Equal(t, form == TaggedVectors, readRecord(ctx, t, c, id).claim, "the claim stays open for the earlier vectors")
			open, err = c.RenewHostedExchange(ctx, cut.exchange)
			require.NoError(t, err)
			require.True(t, open)
			require.NoError(t, c.EndHostedExchange(ctx, cut.exchange, false))
			require.Equal(t, vectorRecord{}, readRecord(ctx, t, c, id))

			after := loadHosted(ctx, t, c, id)
			require.Equal(t, cut.exchange.Version, after.Version)
			require.False(t, after.Unfinished)
			require.True(t, after.SameCut(cut.chunks))
			var visibility string
			var count int
			var stamped bool
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT index_visibility,chunk_count,vector_incarnation_required FROM documents WHERE id=$1`, string(id)).Scan(&visibility, &count, &stamped))
			require.Equal(t, form == ManifestVectors, stamped, "as after an upload")
			require.Equal(t, string(domain.VisibilitySampleSeen), visibility)
			require.Equal(t, len(cut.chunks), count)
			if form == ManifestVectors {
				require.Equal(t, "superseded", cleanupReasonContext(ctx, t, c, version), "the sweeper gets the earlier revision")
				require.Equal(t, "active", manifestStateContext(ctx, t, c, cut.exchange.Version))
			}
		})
	}
}

// TestHostedExchangeAndADeletion deletes the document at each step of an exchange, and then lets the exchange go on.
func TestHostedExchangeAndADeletion(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	publish := func(t *testing.T, cut hostedCut) bool {
		t.Helper()
		published, err := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
		require.NoError(t, err)
		return published
	}
	for name, form := range hostedForms {
		for step, unknown := range map[string]bool{"recorded": false, "written without an answer": true, "published": false} {
			t.Run(name+", "+step, func(t *testing.T) {
				id, version := storeHosted(ctx, t, c, form, recutText+name+step, 40)
				cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
				if step == "published" {
					require.True(t, publish(t, cut))
				}
				vectors := newDeletionRecorder()
				remove := func() error { return c.DeleteWithCleanup(ctx, id, vectors.ops(cut.doc.Incarnation)) }
				if form == TaggedVectors {
					require.ErrorIs(t, remove(), domain.ErrDeletionBusy, "a deletion waits for the requests of the exchange")
					require.Empty(t, vectors.all())
				} else {
					require.NoError(t, remove())
					calls := strings.Join(vectors.all(), "\n")
					require.Contains(t, calls, cut.exchange.Version, "the deletion knows the vectors that are being written")
					require.Equal(t, step != "published", strings.Contains(calls, version))
				}
				open, err := c.RenewHostedExchange(ctx, cut.exchange)
				require.NoError(t, err)
				require.False(t, open, "the exchange stops before its next request")
				cleaned, err := c.OthersCleanUp(ctx, cut.exchange)
				require.NoError(t, err)
				require.True(t, cleaned, "the deletion or the sweeper removes what is left")
				if step != "published" {
					require.False(t, publish(t, cut))
				}
				require.NoError(t, c.EndHostedExchange(ctx, cut.exchange, unknown))
				if form == TaggedVectors {
					require.NoError(t, remove())
					require.Equal(t, []string{"revision:" + string(id) + "/" + cut.doc.Incarnation}, vectors.all(), "all attempts of the document")
					var held bool
					require.NoError(t, c.Pool.QueryRow(ctx, `SELECT held FROM document_deletions WHERE document_id=$1`, string(id)).Scan(&held))
					require.Equal(t, unknown, held)
					cleaned, err = c.OthersCleanUp(ctx, cut.exchange)
					require.NoError(t, err)
					require.True(t, cleaned, "nothing is left of a deleted document")
					return
				}
				for _, revision := range []string{version, cut.exchange.Version} {
					require.NotEmpty(t, cleanupReasonContext(ctx, t, c, revision), "the sweeper looks again for vectors that arrive late")
				}
			})
		}
	}
}

// TestInterruptedExchangeIsFoundAndFinished drops an exchange as a killed process does.
func TestInterruptedExchangeIsFoundAndFinished(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	for name, form := range hostedForms {
		for _, published := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", after the exchange", false: ", before the exchange"}[published], func(t *testing.T) {
				id, _ := storeHosted(ctx, t, c, form, recutText+name+t.Name(), 40)
				dead := beginHosted(ctx, t, c, id, 12, exchangeHold)
				require.NotNil(t, dead.exchange)
				if published {
					ok, err := c.PublishHostedExchange(ctx, dead.exchange, dead.chunks, domain.IndexObservation{})
					require.NoError(t, err)
					require.True(t, ok)
				}
				listed := func() bool {
					outdated, err := c.RecutDocumentIDs(ctx, nil, true, "", 100)
					require.NoError(t, err)
					return slices.Contains(outdated, string(id))
				}
				if form == TaggedVectors {
					running := loadHosted(ctx, t, c, id)
					require.True(t, running.Busy && !running.Unfinished, "a live claim belongs to a running command, or to one that was killed a moment ago")
					require.True(t, listed(), "a run that comes too early does not pass over the document")
					expireClaim(ctx, t, c, id)
				}
				doc := loadHosted(ctx, t, c, id)
				left := form == TaggedVectors || !published
				require.False(t, doc.Busy)
				require.Equal(t, left, doc.Unfinished, "the sweeper alone finishes a published manifest")
				require.Equal(t, left, listed(), "every selection finds it")

				open, err := c.RenewHostedExchange(ctx, dead.exchange)
				require.NoError(t, err)
				require.Equal(t, form == ManifestVectors, open)
				if form == TaggedVectors && !published {
					ok, publishErr := c.PublishHostedExchange(ctx, dead.exchange, dead.chunks, domain.IndexObservation{})
					require.NoError(t, publishErr)
					require.False(t, ok, "without a claim, a cleanup can have removed the new vectors")
				}
				resumed, err := c.ResumeHostedExchange(ctx, doc, exchangeHold)
				require.NoError(t, err)
				require.Equal(t, form == TaggedVectors, resumed != nil)
				if !published {
					ok, publishErr := c.PublishHostedExchange(ctx, dead.exchange, dead.chunks, domain.IndexObservation{})
					require.NoError(t, publishErr)
					require.False(t, ok, "a command that wakes up again changes nothing")
				}
				require.NoError(t, c.EndHostedExchange(ctx, dead.exchange, false))
				if resumed != nil {
					require.True(t, readRecord(ctx, t, c, id).claim, "the old command does not close the claim of the new one")
					require.NoError(t, c.EndHostedExchange(ctx, resumed, false))
				} else if !published {
					require.Equal(t, "abandoned", cleanupReasonContext(ctx, t, c, dead.exchange.Version))
				}
				require.Equal(t, vectorRecord{uncertain: form == TaggedVectors, deleteUncertain: form == TaggedVectors && published}, readRecord(ctx, t, c, id))
				ended := loadHosted(ctx, t, c, id)
				require.False(t, ended.Unfinished || ended.Busy || listed())
				require.Equal(t, doc.Version, ended.Version)
			})
		}
	}
}

// TestExchangeThatOutlivesItsClaim ends an exchange whose process was suspended until its claim ended.
func TestExchangeThatOutlivesItsClaim(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	for _, published := range []bool{false, true} {
		id, _ := storeHosted(ctx, t, c, TaggedVectors, recutText+fmt.Sprint(published), 40)
		cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
		if published {
			ok, err := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
			require.NoError(t, err)
			require.True(t, ok)
		}
		expireClaim(ctx, t, c, id)
		cleaned, err := c.OthersCleanUp(ctx, cut.exchange)
		require.NoError(t, err)
		require.False(t, cleaned, "nobody else removes the vectors")
		require.NoError(t, c.EndHostedExchange(ctx, cut.exchange, false))
		doc := loadHosted(ctx, t, c, id)
		require.True(t, doc.Unfinished, "vectors that do not count can still be in the index")
		resumed, err := c.ResumeHostedExchange(ctx, doc, exchangeHold)
		require.NoError(t, err)
		require.NoError(t, c.EndHostedExchange(ctx, resumed, false))
		require.Equal(t, vectorRecord{uncertain: true, deleteUncertain: published}, readRecord(ctx, t, c, id), "a deletion could have started meanwhile")
	}
}

func TestHostedExchangeRefusesAnotherState(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	for name, form := range hostedForms {
		t.Run(name, func(t *testing.T) {
			id, version := storeHosted(ctx, t, c, form, recutText+name, 40)
			first := beginHosted(ctx, t, c, id, 12, exchangeHold)
			second := beginHosted(ctx, t, c, id, 20, exchangeHold)
			if form == TaggedVectors {
				require.Nil(t, second.exchange, "one command at a time writes tagged vectors")
			} else {
				require.NotNil(t, second.exchange)
			}
			published, err := c.PublishHostedExchange(ctx, first.exchange, first.chunks, domain.IndexObservation{})
			require.NoError(t, err)
			require.True(t, published)
			require.NoError(t, c.EndHostedExchange(ctx, first.exchange, false))
			if second.exchange != nil {
				published, err = c.PublishHostedExchange(ctx, second.exchange, second.chunks, domain.IndexObservation{})
				require.NoError(t, err)
				require.False(t, published, "the chunks are no longer those that it read")
				require.NoError(t, c.EndHostedExchange(ctx, second.exchange, false))
			}
			late, err := c.BeginHostedExchange(ctx, second.doc, uuid.NewString(), second.chunks, exchangeHold)
			require.NoError(t, err)
			require.Nil(t, late, "a document that was cut since it was read")

			doc := loadHosted(ctx, t, c, id)
			for _, bad := range []string{"", "no-uuid", strings.ToUpper(uuid.NewString()), doc.Version} {
				_, err = c.BeginHostedExchange(ctx, doc, bad, nil, exchangeHold)
				require.ErrorContains(t, err, "new version", bad)
			}
			require.NotEqual(t, version, doc.Version)
		})
	}
	bare := storeBare(ctx, t, c)
	require.Equal(t, BareVectors, bare.Form)
	_, err := c.BeginHostedExchange(ctx, bare, uuid.NewString(), nil, exchangeHold)
	require.ErrorContains(t, err, "an attempt or a revision")
	require.Equal(t, vectorRecord{}, readRecord(ctx, t, c, bare.ID))
}

func storeBare(ctx context.Context, t *testing.T, c *Client) *HostedDocument {
	t.Helper()
	id := acceptRollbackDocument(ctx, t, c, recutText+" bare", false, false).id
	job, err := c.ClaimJob(ctx, "bare", time.Minute, 5)
	require.NoError(t, err)
	done, err := c.CompleteJob(ctx, *job, recutChunks(ctx, id, recutText, 40), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	return loadHosted(ctx, t, c, id)
}

// TestFreezeWaitsForAnExchange starts a freeze while documents are exchanged. The freeze holds the admission lock and
// waits for the barrier, so a step of the exchange that waited for that lock would never end.
func TestFreezeWaitsForAnExchange(t *testing.T) {
	for name, form := range hostedForms {
		t.Run(name, func(t *testing.T) {
			c := hostedDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			id, _ := storeHosted(ctx, t, c, form, recutText, 40)
			var frozen <-chan error
			var finished atomic.Bool
			require.NoError(t, c.RunVectorExchange(ctx, func(ctx context.Context) error {
				frozen = start(func() error {
					err := c.FreezeWriters(ctx, LegacyGeneration)
					if !finished.Load() {
						t.Error("the freeze did not wait for the exchange")
					}
					return err
				})
				waitForDocumentLockContext(ctx, t, c, 1)
				cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
				require.NotNil(t, cut.exchange)
				open, err := c.RenewHostedExchange(ctx, cut.exchange)
				require.NoError(t, err)
				require.True(t, open)
				published, err := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
				require.NoError(t, err)
				require.True(t, published)
				require.NoError(t, c.EndHostedExchange(ctx, cut.exchange, false))
				finished.Store(true)
				return nil
			}))
			require.NoError(t, <-frozen)
			entered := false
			err := c.RunVectorExchange(ctx, func(context.Context) error { entered = true; return nil })
			require.ErrorIs(t, err, domain.ErrWritersFrozen)
			require.False(t, entered)
		})
	}
}

func TestExchangesTakeTurnsWithAWaitingFreeze(t *testing.T) {
	c := hostedDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	first := start(func() error {
		return c.RunVectorExchange(ctx, func(context.Context) error { close(entered); <-release; return nil })
	})
	<-entered
	frozen := start(func() error { return c.FreezeWriters(ctx, LegacyGeneration) })
	waitForDocumentLockContext(ctx, t, c, 1)
	later := start(func() error { return c.RunVectorExchange(ctx, func(context.Context) error { return nil }) })
	waitForDocumentLockContext(ctx, t, c, 2)
	close(release)
	require.NoError(t, <-first)
	require.NoError(t, <-frozen)
	require.ErrorIs(t, <-later, domain.ErrWritersFrozen, "the freeze came first")
}

func TestRetireAbandonedManifestsLeavesRunningWork(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	id, _ := storeHosted(ctx, t, c, ManifestVectors, recutText, 40)
	recent, old := beginHosted(ctx, t, c, id, 12, exchangeHold), beginHosted(ctx, t, c, id, 20, exchangeHold)
	_, err := c.Pool.Exec(ctx, `UPDATE hosted_vector_manifests SET created_at=created_at-interval '2 hours' WHERE revision_id=$1`, old.exchange.Version)
	require.NoError(t, err)
	uploading := acceptManifested(t, c, "an upload in work")
	attempt := startManifestAttempt(t, c, uploading, "worker")
	_, err = c.Pool.Exec(ctx, `UPDATE hosted_vector_manifests SET created_at=created_at-interval '2 hours' WHERE revision_id=$1`, attempt.revision)
	require.NoError(t, err)

	retired, err := c.RetireAbandonedManifests(ctx, time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 1, retired)
	require.Equal(t, "abandoned", cleanupReasonContext(ctx, t, c, old.exchange.Version))
	require.Equal(t, "writing", manifestStateContext(ctx, t, c, recent.exchange.Version))
	require.Equal(t, "writing", manifestStateContext(ctx, t, c, attempt.revision))
	retired, err = c.RetireAbandonedManifests(ctx, time.Hour)
	require.NoError(t, err)
	require.Zero(t, retired)
}

// TestHostedExchangeRaces lets two exchanges, a metadata change and a deletion meet in many orders.
func TestHostedExchangeRaces(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	for name, form := range hostedForms {
		for round := range 24 {
			id, _ := storeHosted(ctx, t, c, form, recutText+name+uuid.NewString(), 40)
			doc := loadHosted(ctx, t, c, id)
			remove := round%3 == 0
			var published atomic.Int32
			exchange := func(size int) error {
				version := uuid.NewString()
				chunks := hostedChunks(ctx, form, id, doc.Incarnation, version, doc.Text, size)
				e, err := c.BeginHostedExchange(ctx, doc, version, chunks, exchangeHold)
				if err != nil || e == nil {
					return err
				}
				ok, err := c.PublishHostedExchange(ctx, e, chunks, domain.IndexObservation{})
				if ok {
					published.Add(1)
				}
				if endErr := c.EndHostedExchange(ctx, e, false); err == nil {
					err = endErr
				}
				return err
			}
			work := []func() error{
				func() error { return exchange(12) },
				func() error { return exchange(20) },
				func() error {
					_, err := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{"round": round}})
					return err
				},
			}
			if remove {
				work = append(work, func() error {
					for {
						err := c.DeleteWithCleanup(ctx, id, newDeletionRecorder().ops(doc.Incarnation))
						if !errors.Is(err, domain.ErrDeletionBusy) {
							return err
						}
						time.Sleep(time.Millisecond)
					}
				})
			}
			errs := make([]error, len(work))
			var group sync.WaitGroup
			for i, run := range work {
				group.Go(func() {
					time.Sleep(time.Duration((round*7919+i*2713)%4000) * time.Microsecond)
					errs[i] = run()
				})
			}
			group.Wait()
			for i, err := range errs {
				if !remove || i != 2 { // The document of a metadata change can be gone.
					require.NoError(t, err, "%s, round %d, writer %d", name, round, i)
				}
			}
			var writing int
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM hosted_vector_manifests WHERE document_id=$1 AND state='writing'`, string(id)).Scan(&writing))
			require.Zero(t, writing)
			if remove {
				continue
			}
			require.EqualValues(t, 1, published.Load())
			require.Equal(t, vectorRecord{}, readRecord(ctx, t, c, id))
			after := loadHosted(ctx, t, c, id)
			require.NotEqual(t, doc.Version, after.Version)
			var chunks int
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT chunk_count FROM documents WHERE id=$1`, string(id)).Scan(&chunks))
			require.Len(t, after.Chunks, chunks)
		}
	}
}

// TestHostedExchangeWithTheServingLogin uses only the documented rights of a restricted login.
func TestHostedExchangeWithTheServingLogin(t *testing.T) {
	owner, serving := restrictedManifestDatabase(t)
	owner.EnableHostedVectorManifests(true)
	serving.writerSlots = make(chan struct{}, 1)
	ctx := t.Context()
	_, err := owner.ActivateDeletion(ctx)
	require.NoError(t, err)
	require.NoError(t, serving.CheckHostedExchangeRights(ctx))
	for name, form := range hostedForms {
		t.Run(name, func(t *testing.T) {
			id, _ := storeHosted(ctx, t, owner, form, recutText+name, 40)
			require.NoError(t, serving.RunVectorExchange(ctx, func(ctx context.Context) error {
				cut := beginHosted(ctx, t, serving, id, 12, exchangeHold)
				open, renewErr := serving.RenewHostedExchange(ctx, cut.exchange)
				require.NoError(t, renewErr)
				require.True(t, open)
				published, publishErr := serving.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
				require.NoError(t, publishErr)
				require.True(t, published)
				return serving.EndHostedExchange(ctx, cut.exchange, false)
			}))
			beginHosted(ctx, t, serving, id, 20, exchangeHold)
			if form == TaggedVectors {
				expireClaim(ctx, t, owner, id)
			}
			doc := loadHosted(ctx, t, serving, id)
			require.True(t, doc.Unfinished)
			resumed, resumeErr := serving.ResumeHostedExchange(ctx, doc, exchangeHold)
			require.NoError(t, resumeErr)
			if resumed != nil {
				require.NoError(t, serving.EndHostedExchange(ctx, resumed, false))
			}
			require.False(t, loadHosted(ctx, t, serving, id).Unfinished)
		})
	}

	var role string
	require.NoError(t, serving.Pool.QueryRow(ctx, `SELECT quote_ident(current_user)`).Scan(&role))
	grantExec(t, owner, `REVOKE UPDATE ON documents FROM `+role)
	grantExec(t, owner, `GRANT UPDATE (chunk_count,updated_at,extraction_version) ON documents TO `+role)
	grantExec(t, owner, `REVOKE DELETE ON chunks FROM `+role)
	grantExec(t, owner, `REVOKE INSERT ON hosted_vector_cleanups FROM `+role)
	require.ErrorContains(t, serving.CheckHostedExchangeRights(ctx), "the login needs UPDATE on documents, DELETE on chunks, INSERT on hosted_vector_cleanups;")
	serving.EnableHostedVectorManifests(false)
	require.ErrorContains(t, serving.CheckHostedExchangeRights(ctx), "the login needs UPDATE on documents, DELETE on chunks;")
}

// TestResumeRefusesAnEarlierVersion reads an interrupted document before another command finishes and exchanges it. The
// caller would keep the attempt that it read and delete the published one.
func TestResumeRefusesAnEarlierVersion(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	id, _ := storeHosted(ctx, t, c, TaggedVectors, recutText, 40)
	beginHosted(ctx, t, c, id, 12, exchangeHold)
	expireClaim(ctx, t, c, id)
	stale := loadHosted(ctx, t, c, id)
	require.True(t, stale.Unfinished)

	cut := beginHosted(ctx, t, c, id, 20, exchangeHold)
	published, err := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, published)
	require.NoError(t, c.EndHostedExchange(ctx, cut.exchange, false))
	resumed, err := c.ResumeHostedExchange(ctx, stale, exchangeHold)
	require.NoError(t, err)
	require.Nil(t, resumed)
	require.False(t, readRecord(ctx, t, c, id).claim)
}

// TestExchangeStopsWhenItsBarrierIsLost ends the session that a freeze waits for.
func TestExchangeStopsWhenItsBarrierIsLost(t *testing.T) {
	for name, form := range hostedForms {
		t.Run(name, func(t *testing.T) {
			c := hostedDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			id, version := storeHosted(ctx, t, c, form, recutText, 40)
			require.NoError(t, c.RunVectorExchange(ctx, func(ctx context.Context) error {
				cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
				_, err := c.Pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=current_database() AND state='idle in transaction'`)
				require.NoError(t, err)
				require.NoError(t, c.FreezeWriters(ctx, LegacyGeneration))
				_, err = c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
				require.ErrorIs(t, err, domain.ErrWritersFrozen)
				return c.EndHostedExchange(ctx, cut.exchange, false)
			}))
			require.Equal(t, version, loadHosted(ctx, t, c, id).Version, "a copy of the frozen corpus names this version")
		})
	}
}

// TestDurableBarrierRefusesAFreezeDuringAnExchange also loses the answer to the commit that publishes the vectors.
func TestDurableBarrierRefusesAFreezeDuringAnExchange(t *testing.T) {
	for name, form := range hostedForms {
		for _, lost := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", without an answer to the commit"}[lost], func(t *testing.T) {
				c := hostedDatabase(t)
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				id, _ := storeHosted(ctx, t, c, form, recutText, 40)
				_, err := c.Pool.Exec(ctx, enableBarrier)
				require.NoError(t, err)
				if lost {
					_, err = c.Pool.Exec(ctx, `CREATE FUNCTION lose_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_terminate_backend(pg_backend_pid()); RETURN NULL; END $$;
						CREATE CONSTRAINT TRIGGER lose_session AFTER UPDATE OF chunk_count ON documents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION lose_session()`)
					require.NoError(t, err)
				}
				var pending *ErrWriterOperationsPending
				require.NoError(t, c.RunVectorExchange(ctx, func(ctx context.Context) error {
					cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
					require.NotNil(t, cut.exchange)
					require.ErrorAs(t, c.FreezeWriters(ctx, LegacyGeneration), &pending)
					published, publishErr := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
					if lost {
						require.ErrorIs(t, publishErr, ErrExchangeUnconfirmed)
						return nil
					}
					require.NoError(t, publishErr)
					require.True(t, published)
					return c.EndHostedExchange(ctx, cut.exchange, false)
				}))
				if lost {
					require.ErrorAs(t, c.FreezeWriters(ctx, LegacyGeneration), &pending, "the commit can still take effect")
					return
				}
				require.NoError(t, c.FreezeWriters(ctx, LegacyGeneration))
			})
		}
	}
}

// TestExchangeStopsWhileADeletionRuns looks at the exchange between the start of a deletion and its end.
func TestExchangeStopsWhileADeletionRuns(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	for name, form := range hostedForms {
		t.Run(name, func(t *testing.T) {
			id, _ := storeHosted(ctx, t, c, form, recutText+name, 40)
			cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
			doc := loadHosted(ctx, t, c, id)
			vectors := newDeletionRecorder()
			vectors.hook("manifest", failFirst("the index is down"))
			require.Error(t, c.DeleteWithCleanup(ctx, id, vectors.ops(cut.doc.Incarnation)))
			open, err := c.RenewHostedExchange(ctx, cut.exchange)
			require.NoError(t, err)
			require.False(t, open)
			if form == TaggedVectors {
				expireClaim(ctx, t, c, id)
			}
			resumed, err := c.ResumeHostedExchange(ctx, doc, exchangeHold)
			require.NoError(t, err)
			require.Nil(t, resumed, "a new claim would hold up the deletion")
			require.NoError(t, c.DeleteWithCleanup(ctx, id, vectors.ops(cut.doc.Incarnation)))
		})
	}
}

func TestPublishedExchangeGetsTimeForItsDeletes(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	id, _ := storeHosted(ctx, t, c, TaggedVectors, recutText, 40)
	cut := beginHosted(ctx, t, c, id, 12, exchangeHold)
	_, err := c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=clock_timestamp()+interval '10 seconds' WHERE id=$1`, string(id))
	require.NoError(t, err)
	published, err := c.PublishHostedExchange(ctx, cut.exchange, cut.chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, published)
	var left float64
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM vector_mutation_until-clock_timestamp()) FROM documents WHERE id=$1`, string(id)).Scan(&left))
	require.Greater(t, left, 30.0)
}

func TestHostedDocumentWithoutAnOwnerIsLeftOut(t *testing.T) {
	c := hostedDatabase(t)
	ctx := t.Context()
	id, _ := storeHosted(ctx, t, c, TaggedVectors, recutText, 40)
	_, err := c.Pool.Exec(ctx, `SET session_replication_role=replica; UPDATE documents SET grant_catalog_assigned=TRUE; SET session_replication_role=origin`)
	require.NoError(t, err)
	doc, err := c.LoadHostedDocument(ctx, string(id))
	require.NoError(t, err)
	require.Nil(t, doc, "its vectors would carry no tenant")
}
