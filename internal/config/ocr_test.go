package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPDFOCRMode(t *testing.T) {
	for _, tc := range []struct{ mode, provider, fake, isolate, want string }{
		{"", "none", "true", "true", "image_only"},
		{"mixed", "textract", "false", "true", "mixed"},
		{"mixed", "none", "false", "true", "OCR_PROVIDER"},
		{"mixed", "textract", "true", "true", "GO_RAG_FAKE_MODE"},
		{"mixed", "textract", "false", "false", "EXTRACT_ISOLATION"},
		{"unknown", "none", "true", "true", "OCR_PDF_MODE"},
	} {
		t.Run(tc.mode+tc.provider+tc.fake+tc.isolate, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("SERVICE_TOKEN", "synthetic-service-token")
			t.Setenv("VECTOR_STORE", "postgres")
			t.Setenv("S3_BUCKET", "synthetic-bucket")
			t.Setenv("OCR_PDF_MODE", tc.mode)
			t.Setenv("OCR_PROVIDER", tc.provider)
			t.Setenv("GO_RAG_FAKE_MODE", tc.fake)
			t.Setenv("EXTRACT_ISOLATION", tc.isolate)
			cfg, err := Load()
			if tc.want == "mixed" || tc.want == "image_only" {
				require.NoError(t, err)
				require.Equal(t, tc.want, cfg.OCRPDFMode)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestPDFLayoutMode(t *testing.T) {
	for _, tc := range []struct{ mode, provider, fake, isolate, want string }{
		{"", "none", "true", "true", "plain"},
		{"plain", "none", "true", "true", "plain"},
		{"textract", "textract", "false", "true", "textract"},
		{"textract", "none", "false", "true", "OCR_PROVIDER"},
		{"textract", "textract", "true", "true", "GO_RAG_FAKE_MODE"},
		{"textract", "textract", "false", "false", "EXTRACT_ISOLATION"},
		{"unknown", "none", "true", "true", "PDF_LAYOUT_MODE"},
	} {
		t.Run(tc.mode+tc.provider+tc.fake+tc.isolate, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("SERVICE_TOKEN", "synthetic-service-token")
			t.Setenv("VECTOR_STORE", "postgres")
			t.Setenv("S3_BUCKET", "synthetic-bucket")
			t.Setenv("PDF_LAYOUT_MODE", tc.mode)
			t.Setenv("OCR_PROVIDER", tc.provider)
			t.Setenv("GO_RAG_FAKE_MODE", tc.fake)
			t.Setenv("EXTRACT_ISOLATION", tc.isolate)
			cfg, err := Load()
			if tc.want == "plain" || tc.want == "textract" {
				require.NoError(t, err)
				require.Equal(t, tc.want, cfg.PDFLayoutMode)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestOCRConfiguration(t *testing.T) {
	for _, tc := range []struct{ name, provider, bucket, timeout, jobTimeout, wantError string }{
		{name: "default"},
		{name: "enabled", provider: "textract", bucket: "synthetic-bucket"},
		{name: "unknown", provider: "other", wantError: "OCR_PROVIDER"},
		{name: "missing bucket", provider: "textract", wantError: "S3_BUCKET"},
		{name: "invalid timeout", timeout: "later", wantError: "OCR_TIMEOUT"},
		{name: "zero timeout", timeout: "0s", wantError: "OCR_TIMEOUT"},
		{name: "negative timeout", timeout: "-1m", wantError: "OCR_TIMEOUT"},
		{name: "equal timeout", provider: "textract", bucket: "synthetic-bucket", timeout: "15m", wantError: "OCR_TIMEOUT"},
		{name: "larger timeout", provider: "textract", bucket: "synthetic-bucket", timeout: "20m", wantError: "OCR_TIMEOUT"},
		{name: "short job with disabled OCR", jobTimeout: "5m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_RAG_FAKE_MODE", "true")
			t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
			t.Setenv("OCR_PROVIDER", tc.provider)
			t.Setenv("S3_BUCKET", tc.bucket)
			t.Setenv("OCR_TIMEOUT", tc.timeout)
			t.Setenv("INGEST_JOB_TIMEOUT", tc.jobTimeout)
			_, err := Load()
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("want %s error, got %v", tc.wantError, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTikaConfiguration(t *testing.T) {
	const address = "http://tika:9998"
	for _, tc := range []struct {
		name string
		set  map[string]string
		want string
	}{
		{name: "defaults", set: map[string]string{"OCR_BASE_URL": address}},
		{name: "needs no bucket", set: map[string]string{"OCR_BASE_URL": address, "S3_BUCKET": ""}},
		{name: "path", set: map[string]string{"OCR_BASE_URL": "https://scans.internal/tika/"}},
		{name: "no address", set: map[string]string{}, want: "OCR_PROVIDER=tika requires OCR_BASE_URL"},
		{name: "credentials", set: map[string]string{"OCR_BASE_URL": "http://user@tika:9998"}, want: "OCR_BASE_URL must be an absolute HTTP address"},
		{name: "query", set: map[string]string{"OCR_BASE_URL": address + "?a=b"}, want: "OCR_BASE_URL must be an absolute HTTP address"},
		{name: "scheme", set: map[string]string{"OCR_BASE_URL": "file:///etc"}, want: "OCR_BASE_URL must be an absolute HTTP address"},
		{name: "address without tika", set: map[string]string{"OCR_BASE_URL": address, "OCR_PROVIDER": "none"}, want: "OCR_BASE_URL requires OCR_PROVIDER=tika"},
		{name: "mixed", set: map[string]string{"OCR_BASE_URL": address, "OCR_PDF_MODE": "mixed", "GO_RAG_FAKE_MODE": "false"}, want: "OCR_PDF_MODE=mixed requires OCR_PROVIDER=textract"},
		{name: "layout", set: map[string]string{"OCR_BASE_URL": address, "PDF_LAYOUT_MODE": "textract", "GO_RAG_FAKE_MODE": "false"}, want: "PDF_LAYOUT_MODE=textract requires OCR_PROVIDER=textract"},
		{name: "timeout of the job", set: map[string]string{"OCR_BASE_URL": address, "OCR_TIMEOUT": "15m"}, want: "OCR_TIMEOUT"},
		{name: "no pages", set: map[string]string{"OCR_BASE_URL": address, "OCR_MAX_PAGES": "0"}, want: "OCR_MAX_PAGES must be between 1 and 1000"},
		{name: "most pages", set: map[string]string{"OCR_BASE_URL": address, "OCR_MAX_PAGES": "1000"}},
		{name: "too many pages", set: map[string]string{"OCR_BASE_URL": address, "OCR_MAX_PAGES": "1001"}, want: "OCR_MAX_PAGES must be between 1 and 1000"},
		{name: "no place", set: map[string]string{"OCR_BASE_URL": address, "OCR_CONCURRENCY": "0"}, want: "OCR_CONCURRENCY"},
		{name: "one worker", set: map[string]string{"OCR_BASE_URL": address, "INGEST_WORKERS": "1"}},
		{name: "every worker", set: map[string]string{"OCR_BASE_URL": address, "INGEST_WORKERS": "3", "OCR_CONCURRENCY": "3"}, want: "OCR_CONCURRENCY must be at least 1 and below INGEST_WORKERS"},
		{name: "all but one", set: map[string]string{"OCR_BASE_URL": address, "INGEST_WORKERS": "3", "OCR_CONCURRENCY": "2"}},
		{name: "less than one file", set: map[string]string{"OCR_BASE_URL": address, "OCR_QUEUE_MAX_BYTES": "20971519"}, want: "OCR_QUEUE_MAX_BYTES must be at least MAX_UPLOAD_BYTES"},
		{name: "one file", set: map[string]string{"OCR_BASE_URL": address, "OCR_QUEUE_MAX_BYTES": "20971520"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_RAG_FAKE_MODE", "true")
			t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("SERVICE_TOKEN", "synthetic-service-token")
			t.Setenv("VECTOR_STORE", "postgres")
			t.Setenv("S3_BUCKET", "synthetic-bucket")
			t.Setenv("OCR_PROVIDER", "tika")
			for name, value := range tc.set {
				t.Setenv(name, value)
			}
			cfg, err := Load()
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.NotContains(t, err.Error(), "secret")
				return
			}
			require.NoError(t, err)
			if len(tc.set) == 1 {
				require.Equal(t, []any{100, 1, int64(1 << 30)}, []any{cfg.OCRMaxPages, cfg.OCRConcurrency, cfg.OCRQueueMaxBytes})
			}
		})
	}
}

func TestScanQueueOfOneTenantHoldsAFile(t *testing.T) {
	cfg := &Config{OCRProvider: "tika", OCRBaseURL: "http://tika:9998", OCRMaxPages: 100, OCRConcurrency: 1, IngestWorkers: 2, MaxUploadBytes: 100, OCRQueueMaxBytes: 199}
	require.NoError(t, cfg.validateTika())
	cfg.AuthzMode = AuthzModeGrants
	require.ErrorContains(t, cfg.validateTika(), "OCR_QUEUE_MAX_BYTES must be at least twice MAX_UPLOAD_BYTES with AUTHZ_MODE=grants")
	cfg.OCRQueueMaxBytes = 200
	require.NoError(t, cfg.validateTika())
}
