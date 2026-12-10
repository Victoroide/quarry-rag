package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestLiveOptionsRequireExplicitCapsAndMutations(t *testing.T) {
	base := []string{"--live", "--collection", "evaluation", "--targets", "targets.json", "--ledger-dir", "ledgers"}
	for _, tc := range [][]string{
		base, append([]string{"--create"}, base...), append([]string{"--max-requests=1"}, base...),
		append([]string{"--create", "--max-requests=1", "--poll-deadline=24h"}, base...),
		{"--create"}, {"--delete"}, {"--cleanup=ledger.json", "--live", "--max-requests=1"},
		{"--max-spend=-1"}, {"--max-spend=NaN"},
	} {
		_, err := parseOptions(tc, "1")
		require.Error(t, err, tc)
	}
	args := append([]string{"--create", "--max-requests=1"}, base...)
	_, err := parseOptions(args, "")
	require.Error(t, err)
	opts, err := parseOptions(args, "1")
	require.NoError(t, err)
	require.Equal(t, 1, opts.MaxRequests)
}

func TestRankBoundFollowsQueryMaximum(t *testing.T) {
	live := []string{"--live", "--create", "--max-requests=1", "--collection", "evaluation", "--targets", "targets.json", "--ledger-dir", "ledgers"}
	const rankError = "invalid arguments, rank or budget"
	for _, tc := range []struct {
		name string
		k    string
		want int
	}{
		{name: "at maximum", k: fmt.Sprint(domain.MaxQueryChunks), want: domain.MaxQueryChunks},
		{name: "one", k: "1", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := parseOptions(append([]string{"-k=" + tc.k}, live...), "1")
			require.NoError(t, err)
			require.Equal(t, tc.want, opts.K)
		})
	}
	for _, tc := range []struct{ name, k string }{
		{name: "above maximum", k: fmt.Sprint(domain.MaxQueryChunks + 1)},
		{name: "zero", k: "0"},
		{name: "negative", k: "-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseOptions(append([]string{"-k=" + tc.k}, live...), "1")
			require.EqualError(t, err, rankError)
		})
	}
	t.Run("out of range", func(t *testing.T) {
		_, err := parseOptions(append([]string{"-k=99999999999999999999"}, live...), "1")
		require.Error(t, err)
	})
	t.Run("offline rejects nondefault", func(t *testing.T) {
		_, err := parseOptions([]string{fmt.Sprintf("-k=%d", domain.MaxQueryChunks)}, "")
		require.EqualError(t, err, "offline mode accepts --include-snippets or --annotate-report with --reviews")
	})
}

func FuzzDecodeTargetSettings(f *testing.F) {
	f.Add("[]")
	f.Add("[{}]")
	f.Add(`[{"name":"staging","dimensions":128}]`)
	f.Add(`[{"service_token":"private-value"}]`)
	f.Fuzz(func(_ *testing.T, data string) {
		var cfg []targetConfig
		err := decodeLimited(strings.NewReader(data), &cfg)
		if err == nil {
			for _, target := range cfg {
				_ = target.validate()
			}
		}
	})
}
