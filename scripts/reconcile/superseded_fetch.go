package main

import (
	"context"
	"errors"
	"fmt"

	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	supersededListMethod  = "/VectorService/List"
	supersededFetchMethod = "/VectorService/Fetch"
)

func validateDefaultReadNamespace(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if err := invoke(ctx, method, req, reply, cc, opts...); err != nil {
		return err
	}
	if method != supersededListMethod && method != supersededFetchMethod {
		return nil
	}
	// The SDK wrappers replace the wire namespace with the requested one.
	response, ok := reply.(interface{ GetNamespace() string })
	if !ok || !isDefaultVectorNamespace(response.GetNamespace()) {
		return status.Errorf(codes.DataLoss, "%s reply is outside the bound default namespace", method)
	}
	return nil
}

func fetchSupersededOwners(ctx context.Context, index vectorIndex, ids []string, owners map[string]string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := pcstore.FetchVectorsSplit(ctx, index.FetchVectors, ids, func(_ int, part []string, response *pinecone.FetchVectorsResponse) error {
		if err := validateExactVectorFetch(response, part); err != nil {
			return err
		}
		for id, vector := range response.Vectors {
			if doc := supersededVectorDocument(id, vector); doc != "" {
				owners[id] = doc
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("fetch active vector metadata: %w", pageFetchError(err))
	}
	return nil
}

// pageFetchError adds to the error for a record that is too large to fetch by
// itself that a smaller -page cannot help. Other errors are unchanged.
func pageFetchError(err error) error {
	if errors.Is(err, pcstore.ErrFetchRecordTooLarge) {
		return fmt.Errorf("reducing -page cannot help this record: %w", err)
	}
	return err
}

func validateExactVectorFetch(response *pinecone.FetchVectorsResponse, ids []string) error {
	if response == nil || !isDefaultVectorNamespace(response.Namespace) {
		return errors.New("invalid vector fetch for the bound default namespace")
	}
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	for id, vector := range response.Vectors {
		if !requested[id] || vector == nil || vector.Id != id {
			return errors.New("vector fetch returned an unexpected record")
		}
	}
	return nil
}
