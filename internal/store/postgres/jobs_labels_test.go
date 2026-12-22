package postgres

import (
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func labeledRequest(content, docType, owner, fileName string) domain.AcceptRequest {
	req := jobsRequest(content)
	req.DocType = docType
	req.Document.Metadata = map[string]any{"owner": owner}
	req.Document.FileName = &fileName
	return req
}

func requireStoredLabels(t *testing.T, c *Client, id domain.DocumentID, docType, owner, fileName string) {
	t.Helper()
	var storedType, storedName string
	var metadata map[string]any
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT doc_type,file_name,metadata FROM documents WHERE id=$1`, string(id)).Scan(&storedType, &storedName, &metadata))
	require.Equal(t, docType, storedType)
	require.Equal(t, fileName, storedName)
	require.Equal(t, owner, metadata["owner"])
	require.Equal(t, docType, metadata["doc_type"])
}

func TestAcceptRepeatedUploadKeepsStoredLabels(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	first, err := c.AcceptDocument(t.Context(), labeledRequest("repeated labeled content", "draft", "first", "first.txt"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, first.Outcome)

	inFlight, err := c.AcceptDocument(t.Context(), labeledRequest("repeated labeled content", "policy", "second", "second.txt"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptInProgress, inFlight.Outcome)
	require.Equal(t, first.DocumentID, inFlight.DocumentID)
	requireStoredLabels(t, c, first.DocumentID, "draft", "first", "first.txt")

	job, err := c.ClaimJob(t.Context(), "completed", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	ok, err := c.CompleteJob(t.Context(), *job, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, ok)

	completed, err := c.AcceptDocument(t.Context(), labeledRequest("repeated labeled content", "policy", "second", "second.txt"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptDuplicate, completed.Outcome)
	require.Equal(t, first.DocumentID, completed.DocumentID)
	requireStoredLabels(t, c, first.DocumentID, "draft", "first", "first.txt")
}

func TestAcceptRepeatedUploadOfFailedDocumentKeepsStoredLabels(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	first, err := c.AcceptDocument(t.Context(), labeledRequest("failed labeled content", "draft", "first", "first.txt"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, first.Outcome)
	job, err := c.ClaimJob(t.Context(), "failing", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.NoError(t, c.FailJob(t.Context(), *job, "failed"))

	again, err := c.AcceptDocument(t.Context(), labeledRequest("failed labeled content", "policy", "second", "second.txt"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptRequeued, again.Outcome)
	require.Equal(t, first.DocumentID, again.DocumentID)
	requireStoredLabels(t, c, first.DocumentID, "draft", "first", "first.txt")

	retry, err := c.ClaimJob(t.Context(), "retry", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, retry)
	require.Equal(t, "draft", retry.DocType)
	require.Equal(t, "first", retry.Document.Metadata["owner"])
	require.NotNil(t, retry.Document.FileName)
	require.Equal(t, "first.txt", *retry.Document.FileName)
}
