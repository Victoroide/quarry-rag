package awsconf

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
)

func awsTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	for _, key := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(key, "")
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	return &config.Config{AWSRegion: "us-east-1", AWSMaxAttempts: 4}
}

func TestStaticCredentialsWhenKeysProvided(t *testing.T) {
	cfg := awsTestConfig(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "env-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	cfg.AWSAccessKeyID, cfg.AWSSecretKey, cfg.AWSSessionToken = "static-key", "static-secret", "static-token"
	loaded, err := Load(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := loaded.Credentials.Retrieve(t.Context())
	if err != nil || creds.AccessKeyID != "static-key" || creds.SecretAccessKey != "static-secret" || creds.SessionToken != "static-token" {
		t.Fatalf("static credentials were not selected: error=%v", err)
	}
	if loaded.Region != "us-east-1" {
		t.Fatalf("region = %q", loaded.Region)
	}
}

func TestDefaultChainWhenKeysAbsent(t *testing.T) {
	cfg := awsTestConfig(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "env-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	t.Setenv("AWS_SESSION_TOKEN", "env-token")
	loaded, err := Load(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := loaded.Credentials.Retrieve(t.Context())
	if err != nil || creds.AccessKeyID != "env-key" || creds.SecretAccessKey != "env-secret" || creds.SessionToken != "env-token" {
		t.Fatalf("environment credentials were not selected: error=%v", err)
	}
}

func TestDefaultChainUsesSharedCredentials(t *testing.T) {
	cfg := awsTestConfig(t)
	credentialsFile := filepath.Join(t.TempDir(), "credentials")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credentialsFile)
	if err := os.WriteFile(credentialsFile, []byte("[default]\naws_access_key_id = shared-key\naws_secret_access_key = shared-secret\naws_session_token = shared-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := loaded.Credentials.Retrieve(t.Context())
	if err != nil || creds.AccessKeyID != "shared-key" || creds.SessionToken != "shared-token" {
		t.Fatalf("shared credentials were not selected: error=%v", err)
	}
}

func TestModelTimeoutIsRetryable(t *testing.T) {
	cfg := awsTestConfig(t)
	loaded, err := Load(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"ModelTimeoutException", "ModelNotReadyException", "ThrottlingException"} {
		if !loaded.Retryer().IsErrorRetryable(&smithy.GenericAPIError{Code: code}) {
			t.Errorf("%s is not retryable", code)
		}
	}
	if loaded.Retryer().IsErrorRetryable(&smithy.GenericAPIError{Code: "ValidationException"}) {
		t.Error("validation failure is retryable")
	}
}

func TestRetryQuotaIsDisabled(t *testing.T) {
	cfg := awsTestConfig(t)
	loaded, err := Load(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := loaded.Retryer()
	for i := range 1000 {
		if _, err := r.GetRetryToken(t.Context(), errors.New("retryable error")); err != nil {
			t.Fatalf("retry %d exhausted quota: %v", i, err)
		}
	}
}

func TestRetryAttemptsAndBackoffAreBounded(t *testing.T) {
	cfg := awsTestConfig(t)
	cfg.AWSMaxAttempts = 7
	loaded, err := Load(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := loaded.Retryer()
	if r.MaxAttempts() != 7 {
		t.Fatalf("max attempts = %d, want 7", r.MaxAttempts())
	}
	for attempt := 1; attempt <= 20; attempt++ {
		delay, err := r.RetryDelay(attempt, errors.New("retryable error"))
		if err != nil || delay < 0 || delay > 10*time.Second {
			t.Fatalf("attempt %d backoff = %s, error = %v", attempt, delay, err)
		}
	}
}

// metadataService starts a local instance metadata service whose role list
// answers status. A status of 0 holds the role list until the client gives up or
// the test ends. The channel reports that the role list was asked for.
func metadataService(t *testing.T, status int) <-chan struct{} {
	t.Helper()
	asked := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" {
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			_, _ = w.Write([]byte("token"))
			return
		}
		select {
		case asked <- struct{}{}:
		default:
		}
		if status == 0 {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	// Cleanups run in reverse order: a held request ends before the server closes.
	t.Cleanup(func() { close(release) })
	t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", server.URL)
	return asked
}

func TestCredentialFailuresAreMarked(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			cfg := awsTestConfig(t)
			cfg.AWSMaxAttempts = 1
			metadataService(t, status)
			loaded, err := Load(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = loaded.Credentials.Retrieve(t.Context())
			if !errors.Is(err, domain.ErrCredentialsUnavailable) {
				t.Fatalf("credential failure is not marked: %v", err)
			}
			if text := err.Error(); !strings.Contains(text, "StatusCode: "+strconv.Itoa(status)) || strings.Contains(text, domain.ErrCredentialsUnavailable.Error()) {
				t.Fatalf("the mark changed the text: %q", text)
			}
		})
	}
	t.Run("metadata service disabled", func(t *testing.T) {
		loaded, err := Load(t.Context(), awsTestConfig(t))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loaded.Credentials.Retrieve(t.Context()); !errors.Is(err, domain.ErrCredentialsUnavailable) {
			t.Fatalf("credential failure is not marked: %v", err)
		}
	})
}

func TestCredentialMarkKeepsTheProviderError(t *testing.T) {
	cause := errors.New("credential service refused")
	provider := markedCredentials{aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{}, cause
	})}
	_, err := provider.Retrieve(t.Context())
	if !errors.Is(err, domain.ErrCredentialsUnavailable) || !errors.Is(err, cause) || err.Error() != cause.Error() {
		t.Fatalf("marked error = %v", err)
	}
	want := aws.Credentials{AccessKeyID: "key", SecretAccessKey: "secret", SessionToken: "token", Source: "test", CanExpire: true, Expires: time.Unix(1, 0)}
	provider = markedCredentials{aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return want, nil
	})}
	got, err := provider.Retrieve(t.Context())
	if err != nil || got != want {
		t.Fatalf("credentials = %+v, error = %v", got, err)
	}
	if sources := provider.ProviderSources(); len(sources) != 0 {
		t.Fatalf("sources of a provider without sources = %v", sources)
	}
}

func TestCredentialsKeepTheirSources(t *testing.T) {
	for _, tc := range []struct {
		name   string
		static bool
		want   aws.CredentialSource
	}{
		{"static keys", true, aws.CredentialSourceCode},
		{"environment", false, aws.CredentialSourceEnvVars},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := awsTestConfig(t)
			if tc.static {
				cfg.AWSAccessKeyID, cfg.AWSSecretKey = "static-key", "static-secret"
			} else {
				t.Setenv("AWS_ACCESS_KEY_ID", "env-key")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
			}
			loaded, err := Load(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			source, ok := loaded.Credentials.(aws.CredentialProviderSource)
			if !ok {
				t.Fatal("the credentials provider does not report its sources")
			}
			if sources := source.ProviderSources(); len(sources) != 1 || sources[0] != tc.want {
				t.Fatalf("sources = %v, want [%v]", sources, tc.want)
			}
		})
	}
}

func TestCanceledCredentialRetrievalKeepsTheCancellation(t *testing.T) {
	cfg := awsTestConfig(t)
	cfg.AWSMaxAttempts = 1
	asked := metadataService(t, 0)
	loaded, err := Load(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-asked
		cancel()
	}()
	_, err = loaded.Credentials.Retrieve(ctx)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, domain.ErrCredentialsUnavailable) {
		t.Fatalf("canceled retrieval = %v", err)
	}
}
