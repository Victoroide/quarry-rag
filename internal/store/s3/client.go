// Package s3 provides file storage using AWS S3.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/awsconf"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// presignTimeout limits one signature. Signing is a local calculation, so only a
// refresh of the AWS credentials can take this long.
const presignTimeout = 5 * time.Second

// Client wraps the AWS S3 SDK for file storage.
type Client struct {
	s3Client           *s3.Client
	presigner          *s3.PresignClient
	bucket             string
	owner              *string
	writerDeleteClient func() aws.HTTPClient
}

// ErrBucketUnavailable indicates an inaccessible or missing configured bucket.
var ErrBucketUnavailable = errors.New("s3: bucket unavailable")

// New creates a new S3 client from the service configuration.
func New(ctx context.Context, cfg *config.Config) (*Client, error) {
	awsCfg, err := awsconf.Load(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("s3: load aws config: %w", err)
	}

	slog.InfoContext(ctx, "s3 initialized", "bucket", cfg.S3Bucket, "region", cfg.AWSRegion)
	return newClient(awsCfg, cfg.S3Bucket, cfg.S3ExpectedBucketOwner), nil
}

func newClient(awsCfg aws.Config, bucket, owner string, optFns ...func(*s3.Options)) *Client {
	s3Client := s3.NewFromConfig(awsCfg, optFns...)
	var expectedOwner *string
	if owner != "" {
		expectedOwner = &owner
	}
	return &Client{
		s3Client:  s3Client,
		presigner: s3.NewPresignClient(s3Client),
		bucket:    bucket,
		owner:     expectedOwner,
		writerDeleteClient: sync.OnceValue(func() aws.HTTPClient {
			return writerDeleteHTTPClient(s3Client.Options().HTTPClient)
		}),
	}
}

// Bucket returns the configured bucket name.
func (c *Client) Bucket() string { return c.bucket }

// NewKey allocates the object key of one upload attempt without contacting S3.
// Key structure: documents/{docType}/{documentID}/{uploadID}/{filename}
func (c *Client) NewKey(documentID, uploadID, docType, filename string) string {
	return objectKey(sanitizeKeyComponent(documentID, 64, "document")+"/"+sanitizeKeyComponent(uploadID, 64, "upload"), docType, filename)
}

// NewOwnedKey allocates an upload attempt key scoped to the owner's intended incarnation.
func (c *Client) NewOwnedKey(documentID, incarnation, uploadID, docType, filename string) string {
	return objectKey(
		sanitizeKeyComponent(documentID, 64, "document")+"/"+
			sanitizeKeyComponent(incarnation, 64, "incarnation")+"/"+
			sanitizeKeyComponent(uploadID, 64, "upload"),
		docType, filename,
	)
}

func objectKey(docID, docType, filename string) string {
	return fmt.Sprintf("documents/%s/%s/%s", sanitizeKeyComponent(docType, 64, "document"), docID, sanitizeKeyComponent(filename, 200, "file"))
}

// Upload stores a file in S3 and returns the S3 key.
// Upload callers provide a document ID plus a unique attempt segment.
// Key structure: documents/{docType}/{docID}/{attemptID}/{filename}
func (c *Client) Upload(
	ctx context.Context,
	docID string,
	docType string,
	filename string,
	ft extractor.FileType,
	r io.Reader,
) (string, error) {
	key := objectKey(docID, docType, filename)
	if _, err := c.Put(ctx, key, ft, r); err != nil {
		return "", err
	}
	return key, nil
}

// Put stores a file under a caller-allocated key and returns the object version
// that S3 created, or an empty string when the bucket does not report one.
func (c *Client) Put(ctx context.Context, key string, ft extractor.FileType, r io.Reader) (string, error) {
	result, err := c.PutSource(ctx, key, ft, r)
	return result.VersionID, err
}

// PutSource reports whether every SDK attempt has a known outcome. An
// attempt is accounted for when S3 acknowledged it, when S3 refused it with a
// redirect or client error, or when no connection carried it.
func (c *Client) PutSource(ctx context.Context, key string, ft extractor.FileType, r io.Reader) (domain.SourceUploadResult, error) {
	contentType := extractor.ContentTypeFromFileType(ft)
	attempts := &putAttempts{}
	out, err := c.s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:              &c.bucket,
		Key:                 &key,
		Body:                r,
		ContentType:         &contentType,
		ExpectedBucketOwner: c.owner,
	}, func(opts *s3.Options) {
		// The client resolves its HTTP client at construction, so it is set here.
		attempts.inner = opts.HTTPClient
		opts.HTTPClient = attempts
	})
	if err != nil {
		if tracing.RedactIdentifiers(ctx) {
			return domain.SourceUploadResult{Settled: attempts.settled(false)}, fmt.Errorf("s3: upload failed: %w", err)
		}
		return domain.SourceUploadResult{Settled: attempts.settled(false)}, fmt.Errorf("s3: upload %s: %w", key, err)
	}
	if tracing.RedactIdentifiers(ctx) {
		slog.DebugContext(ctx, "s3 object uploaded", "content_type", contentType)
	} else {
		slog.DebugContext(ctx, "s3 object uploaded", "key", key, "content_type", contentType)
	}
	return domain.SourceUploadResult{
		VersionID: aws.ToString(out.VersionId), Acknowledged: true, Settled: attempts.settled(true),
	}, nil
}

// PresignGet returns a presigned GET URL with a requested lifetime of 15 minutes.
func (c *Client) PresignGet(ctx context.Context, s3Key string) (string, error) {
	return c.PresignGetWithTTL(ctx, s3Key, 15*time.Minute)
}

// PresignGetWithTTL returns a presigned GET URL with a requested lifetime in [1s, 15m].
// It returns an error when signing takes longer than its own time limit.
func (c *Client) PresignGetWithTTL(ctx context.Context, s3Key string, ttl time.Duration) (string, error) {
	if ttl < time.Second || ttl > 15*time.Minute {
		if tracing.RedactIdentifiers(ctx) {
			return "", fmt.Errorf("s3: presign invalid TTL %s", ttl)
		}
		return "", fmt.Errorf("s3: presign %s: invalid TTL %s", s3Key, ttl)
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(s3Key)})
	contentType := mime.TypeByExtension(strings.ToLower(path.Ext(s3Key)))
	if ft, err := extractor.DetectFileType(s3Key); err == nil {
		// The formats that the service reads have the type that the upload stored. The tables of a system lack some of them.
		contentType = extractor.ContentTypeFromFileType(ft)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	signCtx, cancel := context.WithTimeout(ctx, presignTimeout)
	defer cancel()
	req, err := c.presigner.PresignGetObject(signCtx, &s3.GetObjectInput{
		Bucket:                     &c.bucket,
		Key:                        &s3Key,
		ResponseContentDisposition: &disposition,
		ResponseContentType:        &contentType,
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		if tracing.RedactIdentifiers(ctx) {
			return "", fmt.Errorf("s3: presign failed: %w", err)
		}
		return "", fmt.Errorf("s3: presign %s: %w", s3Key, err)
	}
	return req.URL, nil
}

// Delete removes an object from S3 by key.
// A versioned bucket records a delete marker and keeps earlier versions.
func (c *Client) Delete(ctx context.Context, s3Key string) error {
	return c.deleteObject(ctx, s3Key, nil)
}

// DeleteVersion permanently removes the named version of an object.
func (c *Client) DeleteVersion(ctx context.Context, s3Key, versionID string) error {
	if versionID == "" {
		if tracing.RedactIdentifiers(ctx) {
			return fmt.Errorf("s3: delete version failed: %w", ErrVersionIDMissing)
		}
		return fmt.Errorf("s3: delete version of %s: %w", s3Key, ErrVersionIDMissing)
	}
	return c.deleteObject(ctx, s3Key, &versionID)
}

func (c *Client) deleteObject(ctx context.Context, s3Key string, versionID *string) error {
	input := &s3.DeleteObjectInput{
		Bucket:              &c.bucket,
		Key:                 &s3Key,
		VersionId:           versionID,
		ExpectedBucketOwner: c.owner,
	}
	var options []func(*s3.Options)
	if domain.HasExternalWriterDispatch(ctx) {
		options = append(options, func(o *s3.Options) {
			o.HTTPClient = c.writerDeleteClient()
		})
	}
	if _, err := c.s3Client.DeleteObject(ctx, input, options...); err != nil {
		if tracing.RedactIdentifiers(ctx) {
			return fmt.Errorf("s3: delete failed: %w", err)
		}
		return fmt.Errorf("s3: delete %s: %w", s3Key, err)
	}
	if tracing.RedactIdentifiers(ctx) {
		slog.DebugContext(ctx, "s3 object deleted")
	} else {
		slog.DebugContext(ctx, "s3 object deleted", "key", s3Key)
	}
	return nil
}

type writerDeleteTransport struct {
	send func(*http.Request) (*http.Response, error)
}

// RoundTrip observes each signed SDK retry and each redirected request.
func (transport writerDeleteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	target := domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderS3}
	return domain.DispatchExternalWriterResult(req.Context(), target, func(ctx context.Context) (*http.Response, domain.ExternalWriterReply, error) {
		return transport.sendObserved(req.WithContext(ctx))
	})
}

// sendObserved transfers response body ownership to the caller.
func (transport writerDeleteTransport) sendObserved(req *http.Request) (*http.Response, domain.ExternalWriterReply, error) {
	attempts := putAttempts{inner: writerDeleteHTTPFunc(transport.send)}
	response, err := attempts.Do(req)
	return response, attempts.reply(), err
}

type writerDeleteHTTPFunc func(*http.Request) (*http.Response, error)

func (send writerDeleteHTTPFunc) Do(req *http.Request) (*http.Response, error) {
	return send(req)
}

func writerDeleteHTTPClient(client aws.HTTPClient) aws.HTTPClient {
	if buildable, ok := client.(*awshttp.BuildableClient); ok {
		client = buildable.Freeze()
	}
	httpClient, ok := client.(*http.Client)
	if !ok {
		return writerDeleteHTTPFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("s3: writer delete requires an observable HTTP transport")
		})
	}
	clone := *httpClient
	transport := clone.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	clone.Transport = writerDeleteTransport{send: transport.RoundTrip}
	return &clone
}

// Ping verifies bucket access by issuing a HeadBucket call.
func (c *Client) Ping(ctx context.Context) error {
	if err := c.Verify(ctx); err != nil {
		return fmt.Errorf("s3: ping bucket %s: %w", c.bucket, err)
	}
	return nil
}

// Verify checks access to the configured bucket and its expected owner.
func (c *Client) Verify(ctx context.Context) error {
	_, err := c.s3Client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket:              &c.bucket,
		ExpectedBucketOwner: c.owner,
	})
	if status := answerStatus(err); status == http.StatusForbidden || status == http.StatusNotFound {
		return fmt.Errorf("%w: %w", ErrBucketUnavailable, err)
	}
	return err
}

// answerStatus returns the HTTP status of S3's answer in err, or zero when S3 did not
// answer. A credential service's refusal is in the same chain and is not S3's answer.
func answerStatus(err error) int {
	var responseErr *awshttp.ResponseError
	if errors.Is(err, domain.ErrCredentialsUnavailable) || !errors.As(err, &responseErr) {
		return 0
	}
	return responseErr.HTTPStatusCode()
}

func sanitizeKeyComponent(value string, limit int, fallback string) string {
	value = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, value)
	trim := func(r rune) bool { return r == '.' || unicode.IsSpace(r) }
	value = strings.TrimFunc(value, trim)
	if len(value) > limit {
		end := limit
		for !utf8.RuneStart(value[end]) {
			end--
		}
		value = strings.TrimFunc(value[:end], trim)
	}
	if value == "" {
		return fallback
	}
	return value
}
