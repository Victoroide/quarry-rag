package pineconetest

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"net/url"
	"slices"
	"sync"
	"testing"

	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
)

const fetchMethod = "/VectorService/Fetch"

// FetchRecord is one stored record that FetchServer returns.
type FetchRecord struct {
	Values   []float32
	Metadata *structpb.Struct
	// PadTo, when positive, pads the record's encoded vector to at least this
	// many bytes, so a reply holding it alone can exceed a receive limit.
	PadTo int
}

// FetchRequest is one Fetch request that FetchServer answered.
type FetchRequest struct {
	IDs        []string
	ReplyBytes int
}

// FetchServer serves the data plane's Fetch over gRPC with records from a
// lookup, and records every request in order. Other methods are unimplemented.
type FetchServer struct {
	lookup func(id string) (FetchRecord, bool)
	host   string

	mu       sync.Mutex
	requests []FetchRequest
	failNext error
}

// NewFetchServer starts a server on a local port that stops with the test.
func NewFetchServer(t testing.TB, lookup func(id string) (FetchRecord, bool)) *FetchServer {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &FetchServer{lookup: lookup, host: (&url.URL{Scheme: "http", Host: listener.Addr().String()}).String()}
	server := grpc.NewServer(grpc.UnknownServiceHandler(s.handle))
	done := make(chan struct{})
	t.Cleanup(func() {
		server.Stop()
		<-done
	})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	return s
}

// Index is an SDK index connection that also offers the DeleteVectorsByID
// spelling the store client uses.
type Index struct{ *pinecone.IndexConnection }

// DeleteVectorsByID deletes records by exact ID.
func (i Index) DeleteVectorsByID(ctx context.Context, ids []string) error {
	return i.DeleteVectorsById(ctx, ids)
}

// Connection dials the server with the SDK and no dial options, so the
// client keeps its default receive limit. The connection closes with the test.
func (s *FetchServer) Connection(t testing.TB) Index {
	t.Helper()
	client, err := pinecone.NewClient(pinecone.NewClientParams{ApiKey: "local-test"})
	if err != nil {
		t.Fatalf("pinecone client: %v", err)
	}
	conn, err := client.Index(pinecone.NewIndexConnParams{Host: s.host})
	if err != nil {
		t.Fatalf("pinecone index connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return Index{conn}
}

// Requests returns the Fetch requests answered so far, in order.
func (s *FetchServer) Requests() []FetchRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]FetchRequest, len(s.requests))
	for i, request := range s.requests {
		out[i] = FetchRequest{IDs: slices.Clone(request.IDs), ReplyBytes: request.ReplyBytes}
	}
	return out
}

// FailNext makes the next Fetch request fail once with err. The failed request
// is still recorded, with no reply bytes.
func (s *FetchServer) FailNext(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNext = err
}

func (s *FetchServer) handle(_ any, stream grpc.ServerStream) error {
	request := &emptypb.Empty{}
	if err := stream.RecvMsg(request); err != nil {
		return err
	}
	method, _ := grpc.MethodFromServerStream(stream)
	if method != fetchMethod {
		return status.Errorf(codes.Unimplemented, "unexpected method %s", method)
	}
	ids, namespace, err := fetchRequestFields(request.ProtoReflect().GetUnknown())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	s.mu.Lock()
	if failure := s.failNext; failure != nil {
		s.failNext = nil
		s.requests = append(s.requests, FetchRequest{IDs: ids})
		s.mu.Unlock()
		return failure
	}
	s.mu.Unlock()
	wire, err := s.reply(ids, namespace)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	s.mu.Lock()
	s.requests = append(s.requests, FetchRequest{IDs: ids, ReplyBytes: len(wire)})
	s.mu.Unlock()
	reply := &emptypb.Empty{}
	reply.ProtoReflect().SetUnknown(wire)
	return stream.SendMsg(reply)
}

// reply encodes a FetchResponse of the SDK's 2025-10 data plane: vectors is
// field 1 (map entries with key 1 and value 2) and namespace is field 2. A
// Vector holds id 1, packed values 2 and metadata 3.
func (s *FetchServer) reply(ids []string, namespace string) ([]byte, error) {
	wire := appendBytesField(nil, 2, []byte(namespace))
	for _, id := range ids {
		record, ok := s.lookup(id)
		if !ok {
			continue
		}
		vector := appendBytesField(nil, 1, []byte(id))
		if len(record.Values) > 0 {
			packed := make([]byte, 4*len(record.Values))
			for i, value := range record.Values {
				binary.LittleEndian.PutUint32(packed[4*i:], math.Float32bits(value))
			}
			vector = appendBytesField(vector, 2, packed)
		}
		if record.Metadata != nil {
			metadata, err := proto.Marshal(record.Metadata)
			if err != nil {
				return nil, err
			}
			vector = appendBytesField(vector, 3, metadata)
		}
		vector = padWire(vector, record.PadTo)
		entry := appendBytesField(nil, 1, []byte(id))
		entry = appendBytesField(entry, 2, vector)
		wire = appendBytesField(wire, 1, entry)
	}
	return wire, nil
}

// padWire appends an unknown field so wire reaches at least size bytes.
func padWire(wire []byte, size int) []byte {
	const field = 15
	extra := size - len(wire)
	if extra <= 0 {
		return wire
	}
	return appendBytesField(wire, field, make([]byte, extra))
}

func appendBytesField(wire []byte, field protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(wire, field, protowire.BytesType), value)
}

// fetchRequestFields reads the ids (field 1) and namespace (field 2) of a
// FetchRequest.
func fetchRequestFields(wire []byte) (ids []string, namespace string, err error) {
	for len(wire) > 0 {
		number, kind, n := protowire.ConsumeTag(wire)
		if n < 0 {
			return nil, "", protowire.ParseError(n)
		}
		wire = wire[n:]
		if kind != protowire.BytesType {
			m := protowire.ConsumeFieldValue(number, kind, wire)
			if m < 0 {
				return nil, "", protowire.ParseError(m)
			}
			wire = wire[m:]
			continue
		}
		value, m := protowire.ConsumeBytes(wire)
		if m < 0 {
			return nil, "", protowire.ParseError(m)
		}
		switch number {
		case 1:
			ids = append(ids, string(value))
		case 2:
			namespace = string(value)
		}
		wire = wire[m:]
	}
	return ids, namespace, nil
}
