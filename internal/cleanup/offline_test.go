package cleanup

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

type offlineService struct {
	bare      []string
	qualified [][2]string
	released  [][2]string
	err       error
}

func (s *offlineService) DeleteDocument(_ context.Context, id string) (*client.DeleteResponse, error) {
	s.bare = append(s.bare, id)
	return &client.DeleteResponse{Deleted: s.err == nil, DocID: id}, s.err
}

func (s *offlineService) DeleteDocumentIncarnation(_ context.Context, id, incarnation string) (*client.DeleteResponse, error) {
	s.qualified = append(s.qualified, [2]string{id, incarnation})
	return &client.DeleteResponse{Deleted: s.err == nil, DocID: id}, s.err
}

func (s *offlineService) ReleaseHeldOfflineDeletion(_ context.Context, id, incarnation string) (*client.DeleteResponse, error) {
	s.released = append(s.released, [2]string{id, incarnation})
	return &client.DeleteResponse{Deleted: s.err == nil, DocID: id}, s.err
}

func TestOfflineCleanupSendsEachRequestOnceToTheOwningService(t *testing.T) {
	service := &offlineService{}
	cleaner, err := New(t.Context(), &config.Config{FakeMode: true}, WithOfflineService(service))
	require.NoError(t, err)

	require.NoError(t, cleaner.Delete(t.Context(), "00000000-0000-4000-8000-000000000001"))
	require.NoError(t, cleaner.DeleteIncarnation(t.Context(), "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-0000000000aa"))

	require.Equal(t, []string{"00000000-0000-4000-8000-000000000001"}, service.bare)
	require.Equal(t, [][2]string{{"00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-0000000000aa"}}, service.qualified)
	require.NoError(t, cleaner.Close(t.Context()), "an offline cleaner holds no store connection")
}

func TestOfflineCleanupNeverDowngradesAnEmptyIncarnation(t *testing.T) {
	service := &offlineService{}
	cleaner, err := New(t.Context(), &config.Config{FakeMode: true}, WithOfflineService(service))
	require.NoError(t, err)

	err = cleaner.DeleteIncarnation(t.Context(), "00000000-0000-4000-8000-000000000001", "")

	require.ErrorIs(t, err, domain.ErrDeletionPreconditionRequired)
	require.Empty(t, service.bare, "an explicit empty qualifier is not an ID-only request")
	require.Empty(t, service.qualified)
}

func TestOfflineCleanupMapsAnAbsentDocument(t *testing.T) {
	service := &offlineService{err: &client.APIError{StatusCode: http.StatusNotFound}}
	cleaner, err := New(t.Context(), &config.Config{FakeMode: true}, WithOfflineService(service))
	require.NoError(t, err)
	require.ErrorIs(t, cleaner.Delete(t.Context(), "00000000-0000-4000-8000-000000000001"), ErrDocumentNotFound)
}

func TestOfflineCleanupSurfacesTheActivatedContract(t *testing.T) {
	service := &offlineService{err: &client.APIError{StatusCode: http.StatusPreconditionRequired}}
	cleaner, err := New(t.Context(), &config.Config{FakeMode: true}, WithOfflineService(service))
	require.NoError(t, err)
	var apiErr *client.APIError
	require.ErrorAs(t, cleaner.Delete(t.Context(), "00000000-0000-4000-8000-000000000001"), &apiErr)
	require.Equal(t, http.StatusPreconditionRequired, apiErr.StatusCode)
}

func TestOfflineCleanupDefaultsToTheLocalService(t *testing.T) {
	cleaner, err := New(t.Context(), &config.Config{FakeMode: true, ServerPort: "8081", ServiceTokens: []string{"", "second"}})
	require.NoError(t, err)
	require.NotNil(t, cleaner.offline)
}

func TestOfflineCleanupUsesLocalConnectAddr(t *testing.T) {
	const docID = "00000000-0000-4000-8000-000000000001"
	var ipv4Hits atomic.Int32
	ipv4Listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	ipv4Server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ipv4Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"deleted":true,"doc_id":"` + docID + `"}`))
	}))
	ipv4Server.Listener = ipv4Listener
	ipv4Server.Start()
	t.Cleanup(ipv4Server.Close)
	ipv4Port := strconv.Itoa(ipv4Listener.Addr().(*net.TCPAddr).Port)

	for _, host := range []string{"", "0.0.0.0", "127.0.0.1"} {
		t.Run("ipv4/"+host, func(t *testing.T) {
			before := ipv4Hits.Load()
			cleaner, err := New(t.Context(), &config.Config{FakeMode: true, ServerHost: host, ServerPort: ipv4Port})
			require.NoError(t, err)
			require.NoError(t, cleaner.Delete(t.Context(), docID))
			require.Equal(t, before+1, ipv4Hits.Load())
		})
	}

	t.Run("distinct host does not dial 127.0.0.1", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		before := ipv4Hits.Load()
		cleaner, err := New(ctx, &config.Config{FakeMode: true, ServerHost: "offline.invalid", ServerPort: ipv4Port})
		require.NoError(t, err)
		require.Error(t, cleaner.Delete(ctx, docID))
		require.Equal(t, before, ipv4Hits.Load())
	})
}

func TestOfflineCleanupUsesIPv6LocalConnectAddr(t *testing.T) {
	const docID = "00000000-0000-4000-8000-000000000001"
	ipv6Listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is not available: %v", err)
	}
	var ipv6Hits atomic.Int32
	ipv6Server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ipv6Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"deleted":true,"doc_id":"` + docID + `"}`))
	}))
	ipv6Server.Listener = ipv6Listener
	ipv6Server.Start()
	t.Cleanup(ipv6Server.Close)
	ipv6Port := strconv.Itoa(ipv6Listener.Addr().(*net.TCPAddr).Port)

	for _, host := range []string{"::", "::1"} {
		t.Run(host, func(t *testing.T) {
			before := ipv6Hits.Load()
			cleaner, err := New(t.Context(), &config.Config{FakeMode: true, ServerHost: host, ServerPort: ipv6Port})
			require.NoError(t, err)
			require.NoError(t, cleaner.Delete(t.Context(), docID))
			require.Equal(t, before+1, ipv6Hits.Load())
		})
	}
}

func TestServiceTokenPrefersTheSingleToken(t *testing.T) {
	require.Equal(t, "single", serviceToken(&config.Config{ServiceToken: "single", ServiceTokens: []string{"other"}}))
	require.Equal(t, "other", serviceToken(&config.Config{ServiceTokens: []string{"", "other"}}))
	require.Empty(t, serviceToken(&config.Config{ServiceTokens: []string{""}}))
}

func TestOfflineCleanerRoutesReleaseHeldToOwningService(t *testing.T) {
	service := &offlineService{}
	cleaner, err := New(t.Context(), &config.Config{FakeMode: true}, WithOfflineService(service))
	require.NoError(t, err)

	const id = "00000000-0000-4000-8000-000000000001"
	const inc = "00000000-0000-4000-8000-0000000000aa"
	require.ErrorIs(t, cleaner.ReleaseHeld(t.Context(), id, ""), domain.ErrDeletionPreconditionRequired)
	require.Empty(t, service.released)

	require.NoError(t, cleaner.ReleaseHeld(t.Context(), id, inc))
	require.Equal(t, [][2]string{{id, inc}}, service.released)
	require.Empty(t, service.bare)
	require.Empty(t, service.qualified)
}

type fakeHeldReleaser struct {
	domain.ChunkStore
	called int
	err    error
}

func (f *fakeHeldReleaser) ReleaseHeldDeletion(_ context.Context, _ domain.DocumentID, _ string, _ domain.DeleteOperations) error {
	f.called++
	return f.err
}

type fakeMemoryIndex struct {
	owner  string
	locked bool
}

func (f *fakeMemoryIndex) MemoryOwner() string { return f.owner }
func (f *fakeMemoryIndex) LockDocument(string) (func(), bool) {
	if f.locked {
		return nil, false
	}
	return func() {}, true
}

func TestReleaseOfflineHoldChecksOwnerAndActiveCallback(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const inc = "00000000-0000-4000-8000-0000000000aa"
	releaser := &fakeHeldReleaser{}

	// Active local deletion callback leaves the hold intact without calling PostgreSQL.
	err := ReleaseOfflineHold(t.Context(), releaser, nil, nil, Targets{
		InMemory: true,
		Memory:   &fakeMemoryIndex{owner: "owner-1", locked: true},
	}, id, inc)
	require.ErrorIs(t, err, domain.ErrDeletionBusy)
	require.Zero(t, releaser.called)

	// Non-memory target is rejected before touching the store.
	err = ReleaseOfflineHold(t.Context(), releaser, nil, nil, Targets{
		InMemory: false,
	}, id, inc)
	require.ErrorIs(t, err, domain.ErrDeletionPreconditionFailed)
	require.Zero(t, releaser.called)

	// Unlocked owning memory target calls ReleaseHeldDeletion.
	err = ReleaseOfflineHold(t.Context(), releaser, nil, nil, Targets{
		InMemory: true,
		Memory:   &fakeMemoryIndex{owner: "owner-1"},
	}, id, inc)
	require.NoError(t, err)
	require.Equal(t, 1, releaser.called)
}
