package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// extractionStore answers the extraction projection for the documents it holds.
type extractionStore struct{ metadataStore }

func (s extractionStore) WithDocumentIncarnations() domain.DocumentLister { return s }

func (s extractionStore) WithDocumentMetadata() domain.DocumentLister { return s }

func (s extractionStore) WithDocumentExtraction() domain.DocumentLister { return s }

type extractionListing struct {
	Documents []struct {
		ID         string                     `json:"document_id"`
		Extraction *domain.DocumentExtraction `json:"extraction"`
	} `json:"documents"`
	Count     int     `json:"count"`
	NextAfter *string `json:"next_after"`
}

func extractionRouter(outdated ...bool) http.Handler {
	store := extractionStore{newMetadataStore()}
	store.documents = nil
	for i, old := range outdated {
		store.documents = append(store.documents, domain.DocumentSummary{
			ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), Status: "completed", Extraction: &domain.DocumentExtraction{Version: new(1), Outdated: old},
		})
	}
	return api.NewRouter(&api.RouterDeps{Config: &config.Config{}, ChunkStore: store})
}

func readExtractionListing(t *testing.T, h http.Handler, path string) extractionListing {
	t.Helper()
	rec := summaryRequest(t, h, path, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listing extractionListing
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listing))
	require.Len(t, listing.Documents, listing.Count, path)
	require.NotNil(t, listing.Documents, "documents is an array also when it is empty")
	return listing
}

func TestOutdatedExtractionFilterSelectsDocuments(t *testing.T) {
	router := extractionRouter(true, false)
	for _, path := range []string{"/documents?outdated_extraction=true", "/documents?outdated_extraction=true&limit=10"} {
		listing := readExtractionListing(t, router, path)
		require.Equal(t, 1, listing.Count, path)
		require.Equal(t, summaryFirstID, listing.Documents[0].ID, path)
		require.Nil(t, listing.Documents[0].Extraction, "the filter does not select the field")
	}
	for _, path := range []string{"/documents", "/documents?outdated_extraction=false", "/documents?include_extraction=1"} {
		listing := readExtractionListing(t, router, path)
		require.Equal(t, 2, listing.Count, path)
		require.Nil(t, listing.Documents[0].Extraction, path)
	}
}

func TestOutdatedExtractionPagesKeepTheCursorOfTheExaminedDocuments(t *testing.T) {
	router := extractionRouter(false, false, false, false, true)
	var counts []int
	after := ""
	for {
		path := "/documents?outdated_extraction=true&include_extraction=true&limit=2" + after
		listing := readExtractionListing(t, router, path)
		counts = append(counts, listing.Count)
		for _, doc := range listing.Documents {
			require.Equal(t, &domain.DocumentExtraction{Version: new(1), Outdated: true}, doc.Extraction)
		}
		if listing.NextAfter == nil {
			break
		}
		require.Equal(t, readExtractionListing(t, router, "/documents?limit=2"+after).NextAfter, listing.NextAfter)
		after = "&after=" + *listing.NextAfter
	}
	require.Equal(t, []int{0, 0, 1}, counts)
}

func TestExtractionVersionInDocumentStatus(t *testing.T) {
	store := extractionStore{newMetadataStore()}
	store.documents[0].Extraction = &domain.DocumentExtraction{Outdated: true}
	router := api.NewRouter(&api.RouterDeps{Config: &config.Config{}, ChunkStore: store})
	rec := summaryRequest(t, router, "/documents/"+summaryFirstID+"?include_extraction=true", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"extraction":{"version":null,"outdated":true}`)
	for _, query := range []string{"&include_incarnation=true", "&include_metadata=true"} {
		rec = summaryRequest(t, router, "/documents/"+summaryFirstID+"?include_extraction=true"+query, "")
		require.Contains(t, rec.Body.String(), `"extraction":{"version":null,"outdated":true}`, query)
	}
	rec = summaryRequest(t, router, "/documents/"+summaryFirstID, "")
	require.NotContains(t, rec.Body.String(), "extraction")
}

func TestOutdatedExtractionRefusesOtherValuesAndStores(t *testing.T) {
	router := extractionRouter(true, false)
	for _, value := range []string{"outdated_extraction", "outdated_extraction=", "outdated_extraction=1", "outdated_extraction=TRUE", "outdated_extraction=true&outdated_extraction=true"} {
		rec := summaryRequest(t, router, "/documents?"+value, "")
		require.Equal(t, http.StatusBadRequest, rec.Code, value)
		require.Contains(t, rec.Body.String(), "outdated_extraction must be true or false", value)
	}
	without := api.NewRouter(&api.RouterDeps{Config: &config.Config{}, ChunkStore: newMetadataStore()})
	for _, path := range []string{"/documents?outdated_extraction=true", "/documents?include_extraction=true", "/documents/" + summaryFirstID + "?include_extraction=true"} {
		require.Equal(t, http.StatusServiceUnavailable, summaryRequest(t, without, path, "").Code, path)
	}
}
