package s3

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"
)

// waitingCredentials answers a refresh only after the test releases it, behind
// the same cache that the service configuration uses.
func waitingCredentials(release <-chan struct{}) aws.CredentialsProvider {
	return aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		<-release
		return aws.Credentials{AccessKeyID: "fixture-key", SecretAccessKey: "fixture-secret"}, nil
	}))
}

func TestPresignHasItsOwnTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		client := newClient(aws.Config{Region: "us-east-1", Credentials: waitingCredentials(release)}, "fixture-bucket", "")
		for name, sign := range map[string]func() (string, error){
			"default lifetime": func() (string, error) { return client.PresignGet(t.Context(), "documents/report.pdf") },
			"given lifetime": func() (string, error) {
				return client.PresignGetWithTTL(t.Context(), "documents/report.pdf", time.Minute)
			},
		} {
			start := time.Now()
			address, err := sign()
			require.ErrorIs(t, err, context.DeadlineExceeded, name)
			require.Empty(t, address, name)
			require.Equal(t, 5*time.Second, time.Since(start), name)
		}

		close(release)
		synctest.Wait()
		address, err := client.PresignGet(t.Context(), "documents/report.pdf")
		require.NoError(t, err, "signing works again after the refresh")
		require.NotEmpty(t, address)
	})
}

func TestPresignEndsWithTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		client := newClient(aws.Config{Region: "us-east-1", Credentials: waitingCredentials(release)}, "fixture-bucket", "")
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		start := time.Now()
		_, err := client.PresignGetWithTTL(ctx, "documents/report.pdf", time.Minute)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, time.Second, time.Since(start))
		close(release)
	})
}
