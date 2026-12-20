package pinecone

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FetchFunc reads records by exact ID, as IndexConnection.FetchVectors does.
type FetchFunc func(context.Context, []string) (*pinecone.FetchVectorsResponse, error)

// ErrFetchRecordTooLarge reports a record whose fetch reply alone exceeds the
// client's receive limit.
var ErrFetchRecordTooLarge = errors.New("pinecone: a single record exceeds the fetch receive limit")

// FetchVectorsSplit reads ids with fetch. A request whose reply exceeds the
// receive limit is halved, and each half is read in turn, left first. visit
// receives every successful part with its offset in ids, in order. Any other
// fetch error, a canceled context or a visit error stops the read and is
// returned; a canceled context is returned unwrapped. A single record that
// exceeds the limit by itself returns ErrFetchRecordTooLarge. Parts read before
// a failure have already been visited, so callers must discard what they
// gathered when an error is returned.
func FetchVectorsSplit(ctx context.Context, fetch FetchFunc, ids []string,
	visit func(offset int, part []string, response *pinecone.FetchVectorsResponse) error) error {
	return fetchVectorsSplit(ctx, fetch, ids, 0, visit)
}

func fetchVectorsSplit(ctx context.Context, fetch FetchFunc, ids []string, offset int,
	visit func(int, []string, *pinecone.FetchVectorsResponse) error) error {
	if len(ids) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	response, err := fetch(ctx, ids)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		if !isFetchReceiveSizeError(err) {
			return err
		}
		if len(ids) == 1 {
			return fmt.Errorf("%w: record %q: %w", ErrFetchRecordTooLarge, ids[0], err)
		}
		middle := len(ids) / 2
		if err := fetchVectorsSplit(ctx, fetch, ids[:middle], offset, visit); err != nil {
			return err
		}
		return fetchVectorsSplit(ctx, fetch, ids[middle:], offset+middle, visit)
	}
	return visit(offset, ids, response)
}

// These diagnostics and the default 4 MiB receive limit follow grpc-go v1.85.0.
// TestClientFetchSplitsOversizedReplies checks the SDK transport contract.
const fetchReceiveLimit = 4 * 1024 * 1024

var (
	fetchSizeWithLength = regexp.MustCompile(`^grpc: (?:received message|message after decompression) larger than max \(([1-9][0-9]*) vs\. ([1-9][0-9]*)\)$`)
	fetchSizeLimitOnly  = regexp.MustCompile(`^grpc: received message after decompression larger than max ([1-9][0-9]*)$`)
)

// isFetchReceiveSizeError reports the client's own refusal of a reply larger
// than the default receive limit. A provider-side ResourceExhausted, such as a
// quota error, does not match.
func isFetchReceiveSizeError(err error) bool {
	direct, ok := err.(interface{ GRPCStatus() *status.Status })
	if !ok {
		return false
	}
	st := direct.GRPCStatus()
	if st.Code() != codes.ResourceExhausted || len(st.Details()) != 0 {
		return false
	}
	if match := fetchSizeWithLength.FindStringSubmatch(st.Message()); match != nil {
		size, sizeErr := strconv.ParseUint(match[1], 10, 64)
		limit, limitErr := strconv.ParseUint(match[2], 10, 64)
		return sizeErr == nil && limitErr == nil && limit == fetchReceiveLimit && size > limit
	}
	if match := fetchSizeLimitOnly.FindStringSubmatch(st.Message()); match != nil {
		limit, err := strconv.ParseUint(match[1], 10, 64)
		return err == nil && limit == fetchReceiveLimit
	}
	return false
}
