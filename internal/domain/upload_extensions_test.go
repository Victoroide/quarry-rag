package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUploadExtensionsAreLowerCaseWithADot(t *testing.T) {
	for _, extension := range UploadExtensions {
		require.Equal(t, strings.ToLower(extension), extension)
		require.True(t, strings.HasPrefix(extension, "."), extension)
		require.True(t, IsUploadExtension(strings.ToUpper(extension)), extension)
	}
	require.False(t, IsUploadExtension(""))
	require.False(t, IsUploadExtension(".png"))
}

func TestUploadExtensionsText(t *testing.T) {
	text := UploadExtensionsText()
	for _, extension := range UploadExtensions {
		require.Contains(t, text, strings.TrimPrefix(extension, "."))
	}
	require.True(t, strings.HasSuffix(text, " or "+strings.TrimPrefix(UploadExtensions[len(UploadExtensions)-1], ".")))
}

func TestPictureExtensionsAreLowerCaseWithADotAndNotUploadExtensions(t *testing.T) {
	for _, extension := range PictureExtensions {
		require.True(t, strings.HasPrefix(extension, "."), extension)
		require.Equal(t, strings.ToLower(extension), extension)
		require.False(t, IsUploadExtension(extension), "the folder program and the MCP server leave pictures out: %s", extension)
	}
	require.Equal(t, []string{"png", "jpg", "jpeg", "tif", "tiff"}, PictureFormatNames())
}
