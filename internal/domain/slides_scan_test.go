package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScanSections(t *testing.T) {
	require.Nil(t, ScanSections("one page\nof text\n\nwithout a border"))
	require.Nil(t, ScanSections(""))
	require.Equal(t, []LayoutSection{{Page: 1, Text: "first"}, {Page: 3, Text: "third"}}, ScanSections("first"+SlideBreak+SlideBreak+"third"))
}

func TestScanLimits(t *testing.T) {
	require.Equal(t, ScanLimits{Files: 250, Bytes: 1000}, NewScanLimits(1000, 1000), "a quarter of the queue")
	require.Equal(t, ScanLimits{Files: 1, Bytes: 1000}, NewScanLimits(7, 1000), "rounded down")
	require.Equal(t, ScanLimits{Files: 1, Bytes: 1000}, NewScanLimits(1, 1000), "at least one")
	require.Equal(t, ScanLimits{Files: 125, Bytes: 500}, NewScanLimits(1000, 1000).Tenant(), "half for one tenant")
	require.Equal(t, 1, NewScanLimits(4, 1000).Tenant().Files, "at least one")
}
