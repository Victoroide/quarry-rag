package pinecone

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func fetchSizeError() error {
	return status.Error(codes.ResourceExhausted, "grpc: received message larger than max (4194305 vs. 4194304)")
}

func TestIsFetchReceiveSizeError(t *testing.T) {
	const decompressed = "grpc: message after decompression larger than max (4194305 vs. 4194304)"
	detailed, err := status.New(codes.ResourceExhausted, decompressed).WithDetails(&emptypb.Empty{})
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"raw", fetchSizeError(), true},
		{"decompressed with length", status.Error(codes.ResourceExhausted, decompressed), true},
		{"decompressed without length", status.Error(codes.ResourceExhausted, "grpc: received message after decompression larger than max 4194304"), true},
		{"wrong status", status.Error(codes.Unavailable, decompressed), false},
		{"status details", detailed.Err(), false},
		{"wrapped", fmt.Errorf("provider wrapper: %w", fetchSizeError()), false},
		{"plain error", errors.New(decompressed), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isFetchReceiveSizeError(tc.err))
		})
	}
	for _, message := range []string{
		"grpc: received message larger than max (4194305 vs. 4194303)",
		"grpc: received message larger than max (4194303 vs. 4194304)",
		"grpc: received message larger than max (4194304 vs. 4194304)",
		"grpc: received message larger than max (18446744073709551616 vs. 4194304)",
		"grpc: received message larger than max (4194305 vs. 18446744073709551616)",
		"grpc: received message after decompression larger than max 18446744073709551616",
		"grpc: received message after decompression larger than max 4194305",
		"grpc: received message larger than max (+4194305 vs. 4194304)",
		"grpc: received message larger than max (04194305 vs. 4194304)",
		"grpc: received message larger than max (4194305  vs. 4194304)",
		"grpc: received message larger than max (4194305 vs. 4194304)\n",
		"provider: " + decompressed,
		decompressed + " for this project",
		"grpc: trying to send message larger than max (4194305 vs. 4194304)",
		"grpc: received message larger than max length allowed on current machine (4194305 vs. 4194304)",
		"provider quota exceeded (4194305 vs. 4194304)",
	} {
		require.False(t, isFetchReceiveSizeError(status.Error(codes.ResourceExhausted, message)), "%q", message)
	}
}

func FuzzIsFetchReceiveSizeError(f *testing.F) {
	f.Add(uint64(4194305), uint64(4194304), true, "")
	f.Add(uint64(4194303), uint64(4194304), false, "")
	f.Add(uint64(4194305), uint64(4194305), true, "\n")
	f.Fuzz(func(t *testing.T, size, limit uint64, decompressed bool, suffix string) {
		diagnostic := "received message"
		if decompressed {
			diagnostic = "message after decompression"
		}
		message := fmt.Sprintf("grpc: %s larger than max (%d vs. %d)%s", diagnostic, size, limit, suffix)
		want := size > limit && limit == 4194304 && suffix == ""
		require.Equal(t, want, isFetchReceiveSizeError(status.Error(codes.ResourceExhausted, message)))
	})
}

// splitFake answers fetches from a fixed set of IDs and records each request.
type splitFake struct {
	requests [][]string
	answer   func(ids []string) error
}

func (f *splitFake) fetch(_ context.Context, ids []string) (*pinecone.FetchVectorsResponse, error) {
	f.requests = append(f.requests, slices.Clone(ids))
	if f.answer != nil {
		if err := f.answer(ids); err != nil {
			return nil, err
		}
	}
	vectors := make(map[string]*pinecone.Vector, len(ids))
	for _, id := range ids {
		vectors[id] = &pinecone.Vector{Id: id}
	}
	return &pinecone.FetchVectorsResponse{Vectors: vectors}, nil
}

type splitVisit struct {
	offset int
	part   []string
}

func collectVisits(visits *[]splitVisit) func(int, []string, *pinecone.FetchVectorsResponse) error {
	return func(offset int, part []string, response *pinecone.FetchVectorsResponse) error {
		if len(response.Vectors) != len(part) {
			return errors.New("visit received a response for another part")
		}
		*visits = append(*visits, splitVisit{offset: offset, part: slices.Clone(part)})
		return nil
	}
}

func splitIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	return ids
}

func TestFetchVectorsSplitHalvesOversizedParts(t *testing.T) {
	ids := splitIDs(8)
	t.Run("no ids", func(t *testing.T) {
		fake := &splitFake{}
		var visits []splitVisit
		require.NoError(t, FetchVectorsSplit(t.Context(), fake.fetch, nil, collectVisits(&visits)))
		require.Empty(t, fake.requests)
		require.Empty(t, visits)
	})
	t.Run("fitting", func(t *testing.T) {
		fake := &splitFake{}
		var visits []splitVisit
		require.NoError(t, FetchVectorsSplit(t.Context(), fake.fetch, ids, collectVisits(&visits)))
		require.Equal(t, [][]string{ids}, fake.requests)
		require.Equal(t, []splitVisit{{0, ids}}, visits)
	})
	t.Run("every part over two ids", func(t *testing.T) {
		fake := &splitFake{answer: func(part []string) error {
			if len(part) > 2 {
				return fetchSizeError()
			}
			return nil
		}}
		var visits []splitVisit
		require.NoError(t, FetchVectorsSplit(t.Context(), fake.fetch, ids, collectVisits(&visits)))
		require.Equal(t, [][]string{ids, ids[0:4], ids[0:2], ids[2:4], ids[4:8], ids[4:6], ids[6:8]}, fake.requests)
		require.Equal(t, []splitVisit{{0, ids[0:2]}, {2, ids[2:4]}, {4, ids[4:6]}, {6, ids[6:8]}}, visits)
	})
	t.Run("one heavy id", func(t *testing.T) {
		heavy := ids[5]
		fake := &splitFake{answer: func(part []string) error {
			if len(part) > 2 && slices.Contains(part, heavy) {
				return fetchSizeError()
			}
			return nil
		}}
		var visits []splitVisit
		require.NoError(t, FetchVectorsSplit(t.Context(), fake.fetch, ids, collectVisits(&visits)))
		require.Equal(t, [][]string{ids, ids[0:4], ids[4:8], ids[4:6], ids[6:8]}, fake.requests)
		require.Equal(t, []splitVisit{{0, ids[0:4]}, {4, ids[4:6]}, {6, ids[6:8]}}, visits)
	})
	t.Run("odd length", func(t *testing.T) {
		three := []string{"first", "second", "absent"}
		fake := &splitFake{answer: func(part []string) error {
			if len(part) == 3 {
				return fetchSizeError()
			}
			return nil
		}}
		var visits []splitVisit
		require.NoError(t, FetchVectorsSplit(t.Context(), fake.fetch, three, collectVisits(&visits)))
		require.Equal(t, [][]string{three, {"first"}, {"second", "absent"}}, fake.requests)
		require.Equal(t, []splitVisit{{0, three[:1]}, {1, three[1:]}}, visits)
	})
}

func TestFetchVectorsSplitStopsOnOversizedRecord(t *testing.T) {
	ids := splitIDs(4)
	heavy := ids[2]
	fake := &splitFake{answer: func(part []string) error {
		if len(part) > 1 || part[0] == heavy {
			return fetchSizeError()
		}
		return nil
	}}
	var visits []splitVisit
	err := FetchVectorsSplit(t.Context(), fake.fetch, ids, collectVisits(&visits))
	require.ErrorIs(t, err, ErrFetchRecordTooLarge)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.ErrorContains(t, err, fmt.Sprintf("%q", heavy))
	require.Equal(t, [][]string{ids, ids[0:2], ids[0:1], ids[1:2], ids[2:4], ids[2:3]}, fake.requests)
	require.Equal(t, []splitVisit{{0, ids[0:1]}, {1, ids[1:2]}}, visits)
}

func TestFetchVectorsSplitPassesOtherErrorsThrough(t *testing.T) {
	ids := splitIDs(4)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"quota", status.Error(codes.ResourceExhausted, "read unit quota exhausted")},
		{"unavailable", status.Error(codes.Unavailable, "fetch unavailable")},
		{"wrapped refusal", fmt.Errorf("provider wrapper: %w", fetchSizeError())},
		{"other limit", status.Error(codes.ResourceExhausted, "grpc: received message larger than max (8388609 vs. 8388608)")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &splitFake{answer: func([]string) error { return tc.err }}
			err := FetchVectorsSplit(t.Context(), fake.fetch, ids, func(int, []string, *pinecone.FetchVectorsResponse) error {
				t.Fatal("visited a failed part")
				return nil
			})
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.err, err)
			require.NotErrorIs(t, err, ErrFetchRecordTooLarge)
			require.Equal(t, [][]string{ids}, fake.requests)
		})
	}
}

func TestFetchVectorsSplitHonorsCancellation(t *testing.T) {
	ids := splitIDs(4)
	noVisit := func(t *testing.T) func(int, []string, *pinecone.FetchVectorsResponse) error {
		return func(int, []string, *pinecone.FetchVectorsResponse) error {
			t.Fatal("visited a part after cancellation")
			return nil
		}
	}
	t.Run("before the first request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		fake := &splitFake{}
		err := FetchVectorsSplit(ctx, fake.fetch, ids, noVisit(t))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, context.Canceled, err)
		require.Empty(t, fake.requests)
	})
	t.Run("during a successful request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fake := &splitFake{answer: func([]string) error {
			cancel()
			return nil
		}}
		err := FetchVectorsSplit(ctx, fake.fetch, ids, noVisit(t))
		require.Equal(t, context.Canceled, err)
		require.Equal(t, [][]string{ids}, fake.requests)
	})
	t.Run("after a refusal", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fake := &splitFake{answer: func([]string) error {
			cancel()
			return fetchSizeError()
		}}
		err := FetchVectorsSplit(ctx, fake.fetch, ids, noVisit(t))
		require.Equal(t, context.Canceled, err)
		require.Equal(t, [][]string{ids}, fake.requests)
	})
	t.Run("between halves", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fake := &splitFake{answer: func(part []string) error {
			if len(part) > 2 {
				return fetchSizeError()
			}
			return nil
		}}
		var visits []splitVisit
		collect := collectVisits(&visits)
		err := FetchVectorsSplit(ctx, fake.fetch, ids, func(offset int, part []string, response *pinecone.FetchVectorsResponse) error {
			cancel()
			return collect(offset, part, response)
		})
		require.Equal(t, context.Canceled, err)
		require.Equal(t, [][]string{ids, ids[0:2]}, fake.requests)
		require.Equal(t, []splitVisit{{0, ids[0:2]}}, visits)
	})
	t.Run("expired deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		fake := &splitFake{}
		err := FetchVectorsSplit(ctx, fake.fetch, ids, noVisit(t))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Empty(t, fake.requests)
	})
}

func TestFetchVectorsSplitStopsOnVisitError(t *testing.T) {
	ids := splitIDs(4)
	fake := &splitFake{answer: func(part []string) error {
		if len(part) > 2 {
			return fetchSizeError()
		}
		return nil
	}}
	stop := errors.New("visit rejected the part")
	err := FetchVectorsSplit(t.Context(), fake.fetch, ids, func(int, []string, *pinecone.FetchVectorsResponse) error {
		return stop
	})
	require.Equal(t, stop, err)
	require.Equal(t, [][]string{ids, ids[0:2]}, fake.requests)
}

func TestRetryableRefusesReceiveSizeErrors(t *testing.T) {
	require.False(t, retryable(fetchSizeError()))
	require.False(t, Throttled(fetchSizeError()), "the client refused its own request")
	require.False(t, Throttled(status.Error(codes.Unavailable, "down")))
	require.False(t, Throttled(nil))
	require.True(t, Throttled(fmt.Errorf("pinecone: upsert: %w", status.Error(codes.ResourceExhausted, "too many requests"))))
	require.False(t, retryable(status.Error(codes.ResourceExhausted, "grpc: received message after decompression larger than max 4194304")))
	for _, err := range []error{
		status.Error(codes.ResourceExhausted, "read unit quota exhausted"),
		status.Error(codes.ResourceExhausted, "grpc: received message larger than max (8388609 vs. 8388608)"),
		status.Error(codes.Unavailable, "fetch unavailable"),
		status.Error(codes.DeadlineExceeded, "fetch deadline"),
		context.DeadlineExceeded,
	} {
		require.True(t, retryable(err), "%v", err)
	}
}
