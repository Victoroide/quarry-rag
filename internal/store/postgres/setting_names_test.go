package postgres

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// The name check accepts a superset of PostgreSQL's setting names, so a name
// that passes it must still reach the server and take effect.
func TestSettingNamesReachServer(t *testing.T) {
	isolatePostgresEnv(t)
	base, err := url.Parse(startTestDatabase(t))
	require.NoError(t, err)
	settings := map[string]string{
		"application_name": "quarry_probe",
		"TimeZone":         "UTC",
		"quarry.probe_x":   "1",
		"quarry.probe$x":   "2",
	}
	query := base.Query()
	for name, value := range settings {
		query.Set(name, value)
	}
	base.RawQuery = query.Encode()

	client, err := NewClient(t.Context(), base.String())
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	for name, want := range settings {
		var got string
		require.NoError(t, client.Pool.QueryRow(t.Context(), "SELECT current_setting($1)", name).Scan(&got), name)
		require.Equal(t, want, got, name)
	}
}
