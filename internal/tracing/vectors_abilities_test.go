package tracing_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

// The service finds an ability of a store by its methods, so one that the wrapper
// leaves out is lost without an error. A new method of a store is passed on by the
// wrapper, or listed here because only code that holds the store itself calls it.
func TestWrappedStoresKeepEveryAbility(t *testing.T) {
	unwrapped := []string{"DeleteIDs", "EnsureExactScopeIndexes", "Fetch", "ListIDs", "QueryFilteredDetailed", "QueryWords", "RouteCompletion", "Words"}
	for name, store := range map[string]domain.VectorStore{
		"postgresql": &pgstore.VectorStore{},
		"pinecone":   pinecone.NewDriver(&pinecone.Client{}),
		"memory":     memory.NewFakeVectorStore(),
	} {
		t.Run(name, func(t *testing.T) {
			inner, outer := reflect.ValueOf(store), reflect.ValueOf(tracing.WrapVectorStore(store, name))
			require.NotEqual(t, inner.Type(), outer.Type())
			for method := range inner.Type().Methods() {
				if !slices.Contains(unwrapped, method.Name) {
					require.True(t, outer.MethodByName(method.Name).IsValid(), "the wrapper leaves out %s", method.Name)
				}
			}
			// A method without arguments declares an ability. The wrapper declares
			// the same as the store, and nothing that the store does not have.
			for method := range outer.Type().Methods() {
				if method.Type.NumIn() > 1 {
					continue
				}
				declared := inner.MethodByName(method.Name)
				for i, got := range outer.MethodByName(method.Name).Call(nil) {
					want := reflect.Zero(got.Type())
					if declared.IsValid() {
						want = declared.Call(nil)[i]
					}
					require.Equal(t, want.Interface(), got.Interface(), method.Name)
				}
			}
		})
	}
}
