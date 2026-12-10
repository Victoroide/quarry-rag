package postgres

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// passfileEscaper escapes the separator and escape characters of a password
// file field.
var passfileEscaper = strings.NewReplacer(`\`, `\\`, `:`, `\:`)

func TestNewClientReadsRegularPassfile(t *testing.T) {
	isolatePostgresEnvironment(t)
	base, err := url.Parse(startTestDatabase(t))
	require.NoError(t, err)
	password, ok := base.User.Password()
	require.True(t, ok, "the test database connection string carries a password")
	database := strings.TrimPrefix(base.Path, "/")

	for _, tc := range []struct {
		name, password string
		wantRejected   bool
	}{
		{name: "matching password", password: password},
		{name: "wrong password", password: password + "-wrong", wantRejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := strings.Join([]string{
				passfileEscaper.Replace(base.Hostname()), passfileEscaper.Replace(base.Port()),
				passfileEscaper.Replace(database), passfileEscaper.Replace(base.User.Username()),
				passfileEscaper.Replace(tc.password),
			}, ":")
			passfile := filepath.Join(t.TempDir(), "passfile")
			require.NoError(t, os.WriteFile(passfile, []byte(line+"\n"), 0o600))

			connection := *base
			connection.User = url.User(base.User.Username())
			query := connection.Query()
			query.Set("passfile", passfile)
			connection.RawQuery = query.Encode()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			client, err := NewClient(ctx, connection.String())
			if tc.wantRejected {
				require.Nil(t, client)
				require.ErrorContains(t, err, "postgres: ping:")
				require.NotContains(t, err.Error(), tc.password)
				return
			}
			require.NoError(t, err)
			defer func() { require.NoError(t, client.Close(ctx)) }()
			require.NoError(t, client.Ping(ctx))
		})
	}
}
