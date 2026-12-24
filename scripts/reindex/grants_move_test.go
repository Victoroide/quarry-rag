package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/grantse2e"
	"github.com/google/uuid"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// moveToPinecone runs the documented move of a corpus with PostgreSQL vectors
// and checks that verification also asked as the owners of the documents.
func moveToPinecone(t *testing.T, f *grantse2e.Fixture, generation string, chunks int) {
	t.Helper()
	f.MoveToPinecone(t, generation, func(live *config.Config, index pcstore.IndexConn, host string) {
		h := &harness{t: t, dir: t.TempDir(), deps: deps{
			cfg: live, pg: f.Admin, readProfile: readProfileFile,
			newEmbedder: func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
				t.Fatal("a copy within one embedding space needs no provider")
				return nil, nil
			},
			open: func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
				if spec.Store == "postgres" {
					store, err := pgstore.OpenGenerationVectorStore(ctx, f.Admin, spec.Dimensions, spec.Generation)
					return store, func() {}, "", err
				}
				return pineconeStore{pcstore.NewClientForIndex(index, live, host)}, func() {}, host, nil
			},
		}}
		report, err := h.run(options{
			Generation: generation, Profile: h.profileFile("target.json", live.EmbeddingSettings()),
			TargetStore: "pinecone", TargetIndex: live.PineconeIndexName, Apply: true,
		})
		require.NoError(t, err)
		require.Equal(t, true, report["complete"], "%v", report)
		require.EqualValues(t, chunks, report["copied_chunks"])
		check := verifyOptions(generation)
		check.AcceptUnprovenRecall = true // The fixture is too small for the recall.
		check.SampleSize, check.MinRecall = chunks, 1
		report, err = h.run(check)
		require.NoError(t, err, "%v", report["failures"])
		require.EqualValues(t, chunks, report["sample"].(map[string]any)["owner_queries"])
		verifyTaggedCutover(t, h, generation, chunks)
	})
}

func evidenceTexts(t *testing.T, f *grantse2e.Fixture, actor grantse2e.Actor, req client.QueryRequest) []string {
	t.Helper()
	result, err := f.Client(t, 0, actor).Query(t.Context(), req)
	require.NoError(t, err)
	texts := []string{}
	for _, chunk := range result.ScoredChunks {
		texts = append(texts, chunk.Text)
	}
	return texts
}

// A document ingested with PostgreSQL vectors in grants mode stays readable
// for exactly the same callers after the corpus moved to Pinecone.
func TestGrantsSurviveTheMoveToPinecone(t *testing.T) {
	f := grantse2e.New(t, "postgres", (*pgstore.Client).ActivateDeletion)
	ctx := t.Context()
	const generation = "moved"
	// The fixture completes this document without a chunk, which ingestion never does.
	f.Exec(t, `DELETE FROM documents WHERE id=$1`, f.LegacyID)
	owned := f.Ingest(t, f.Owner, 0, grantse2e.Collection, "", "Amber archive records are kept in the northern cabinet.")
	private := f.Ingest(t, f.Owner, 0, grantse2e.Collection, "", "Amber archive keys are kept in the southern cabinet.")
	foreign := f.Ingest(t, f.Foreign, 1, grantse2e.Collection, "", "Amber archive records of the other tenant.")
	f.Grant(t, f.Reader, true, false, owned)

	queries := map[string]client.QueryRequest{}
	for _, mode := range []string{"", "global", "local"} {
		queries["mode "+mode] = grantse2e.Query(mode, client.AnswerModeEvidence)
	}
	scoped := grantse2e.Query("", client.AnswerModeEvidence)
	scoped.Collection, scoped.FilterDocType = grantse2e.Collection, grantse2e.TextType
	queries["collection and type"] = scoped
	listed := grantse2e.Query("global", client.AnswerModeEvidence)
	listed.AllowedDocumentIDs = []string{owned.ID, private.ID, foreign.ID}
	queries["listed documents"] = listed
	queries["generated answer"] = grantse2e.Query("global", client.AnswerModeGenerated)
	expect := func(step string, owner, reader, other, tenant []string) {
		t.Helper()
		for name, req := range queries {
			for who, want := range map[string]struct {
				actor grantse2e.Actor
				texts []string
			}{"owner": {f.Owner, owner}, "reader": {f.Reader, reader}, "no grant": {f.Other, other}, "other tenant": {f.Foreign, tenant}} {
				got := evidenceTexts(t, f, want.actor, req)
				if name == "mode local" || name == "mode " {
					// A route to one document returns only that document.
					require.Subset(t, want.texts, got, "%s, %s, %s", step, name, who)
					require.Equal(t, len(want.texts) == 0, len(got) == 0, "%s, %s, %s", step, name, who)
					continue
				}
				require.ElementsMatch(t, want.texts, got, "%s, %s, %s", step, name, who)
			}
		}
	}
	everyone := func(step string) {
		t.Helper()
		expect(step, []string{owned.Text, private.Text}, []string{owned.Text}, nil, []string{foreign.Text})
	}
	everyone("on PostgreSQL")
	moveToPinecone(t, f, generation, 3)
	everyone("after the move")

	set, err := f.Operator.CreateDocumentSet(ctx, pgstore.DocumentSetRequest{
		TenantID: f.Owner.Tenant, OwnerID: f.Owner.ID, DocumentIDs: []string{private.ID}, MaxMembers: 10,
	})
	require.NoError(t, err)
	inSet := grantse2e.Query("global", client.AnswerModeEvidence)
	inSet.DocumentSetID = set.ID
	require.Equal(t, []string{private.Text}, evidenceTexts(t, f, f.Owner, inSet), "a document set searches its moved members")

	fetch := func(doc grantse2e.Document) *pinecone.Vector {
		t.Helper()
		for _, id := range f.Pinecone.IDs() {
			record := f.Pinecone.Vector(t, id)
			if record.Metadata.Fields["doc_id"].GetStringValue() == doc.ID {
				return record
			}
		}
		t.Fatalf("document %s has no record", doc.ID)
		return nil
	}
	moved := fetch(owned)
	for _, tag := range []string{"revision_id", domain.VectorRevisionKey, domain.VectorAttemptKey} {
		require.NotContains(t, moved.Metadata.Fields, tag, "the record has the form that every release writes")
	}
	require.Equal(t, owned.Incarnation, moved.Metadata.Fields[domain.VectorIncarnationKey].GetStringValue())

	// forge replaces the moved record by a copy with changed fields. The hosted
	// filter and the identity rule accept the copies below.
	forge := func(changes map[string]any) {
		t.Helper()
		fields := moved.Metadata.AsMap()
		maps.Copy(fields, changes)
		metadata, structErr := structpb.NewStruct(fields)
		require.NoError(t, structErr)
		f.Pinecone.Put(t, &pinecone.Vector{Id: moved.Id, Values: moved.Values, Metadata: metadata})
	}
	// returned reports whether the index returned the record to the last queries.
	returned := func(id string, ask func()) bool {
		t.Helper()
		before := len(f.Pinecone.Calls())
		ask()
		return slices.ContainsFunc(f.Pinecone.Calls()[before:], func(call grantse2e.PineconeCall) bool {
			return call.Path == "/query" && slices.Contains(call.Keys, id)
		})
	}
	// PostgreSQL decides last: its chunk has another text, so nobody gets the hit.
	forge(map[string]any{"text": "Text that the document never had."})
	require.True(t, returned(moved.Id, func() {
		expect("with a text that PostgreSQL does not hold", []string{private.Text}, nil, nil, []string{foreign.Text})
	}))
	f.Pinecone.Put(t, moved)
	everyone("with the moved record again")

	// A deletion also moves the policy revision that the next change must name.
	refresh := func() {
		t.Helper()
		require.NoError(t, f.Admin.Pool.QueryRow(ctx, `SELECT revision FROM grant_catalog_policy_revision`).Scan(&f.Revision))
	}
	refresh()
	f.Grant(t, f.Reader, false, false, owned)
	expect("after the grant was revoked", []string{owned.Text, private.Text}, nil, nil, []string{foreign.Text})

	owner := f.Client(t, 0, f.Owner)
	result, err := owner.DeleteDocumentIncarnation(ctx, owned.ID, owned.Incarnation)
	require.NoError(t, err)
	require.True(t, result.Deleted)
	f.RequireFinalized(t, owned)
	require.NotContains(t, f.Pinecone.IDs(), moved.Id)
	expect("after the deletion", []string{private.Text}, nil, nil, []string{foreign.Text})
	f.Pinecone.Put(t, moved)
	expect("with a record that outlived the deletion", []string{private.Text}, nil, nil, []string{foreign.Text})

	const replacement = "Amber archive records moved to the eastern cabinet."
	body, err := json.Marshal(client.IngestRequest{
		DocumentID: owned.ID, Content: replacement, DocType: grantse2e.TextType, Collection: grantse2e.Collection,
	})
	require.NoError(t, err)
	resp := f.Raw(t, 0, http.MethodPost, "/ingest", f.ServiceToken, f.Owner.Credential.Token, body)
	require.Equal(t, http.StatusNotFound, resp.Status, "the API accepts no used ID in grants mode: %s", resp.Body)
	// Admission below the API can still give the ID a new incarnation, once the
	// operator released the hold of the deletion.
	require.NoError(t, f.Admin.ReleaseHeldDeletion(ctx, domain.DocumentID(owned.ID), owned.Incarnation, domain.DeleteOperations{
		VectorIndex: "fixture-index", LegacyNamespace: func(context.Context, string) error { return nil },
		LegacyVectors: func(context.Context, string) error { return nil },
	}))
	accepted, err := f.Serving[0].AcceptDocument(ctx, domain.AcceptRequest{
		Document: domain.Document{ID: domain.DocumentID(owned.ID), Content: replacement}, DocType: grantse2e.TextType,
		Fingerprint: "replacement", Collection: grantse2e.Collection, ContentDedup: domain.ContentDedupOff, MaxPending: 10,
		SupportsScopedVectors: true, Owner: &domain.OwnerBinding{
			Principal:   domain.Principal{ID: f.Owner.ID, TenantID: f.Owner.Tenant},
			Incarnation: uuid.NewString(), ValidUntil: time.Now().Add(time.Minute),
		},
	})
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	current := f.Wait(t, f.Owner, 0, owned.ID, replacement)
	require.NotEqual(t, owned.Incarnation, current.Incarnation)
	require.Contains(t, f.Pinecone.IDs(), moved.Id, "the record of the earlier incarnation is still in the index")
	again := []string{replacement, private.Text}
	require.False(t, returned(moved.Id, func() {
		expect("after the ID was used again", again, nil, nil, []string{foreign.Text})
	}), "the hosted filter leaves the earlier incarnation out")

	// The document publishes tagged vectors now. A record of the same chunk, text
	// and incarnation without tags passes the filter and the rule, but PostgreSQL
	// knows that it is not the published one.
	tagged := f.Pinecone.Record(t, current.ID)
	_, _, _, chunk, ok := pcstore.ParseTaggedVectorID(tagged.Id)
	require.True(t, ok)
	require.Equal(t, moved.Id, chunk, "both records belong to one chunk")
	forge(map[string]any{domain.VectorIncarnationKey: current.Incarnation, "text": replacement})
	f.Pinecone.Remove(t, tagged.Id)
	require.True(t, returned(moved.Id, func() {
		expect("with a record that is not the published one", []string{private.Text}, nil, nil, []string{foreign.Text})
	}))
	f.Pinecone.Put(t, tagged)
	refresh()
	f.Grant(t, f.Reader, true, false, current)
	expect("after a new grant", again, []string{replacement}, nil, []string{foreign.Text})
}
