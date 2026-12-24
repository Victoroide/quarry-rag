package extractor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// scannedPDF has pages without text and a page tree that declares count pages.
func scannedPDF(pages, count int) []byte {
	var body strings.Builder
	body.WriteString("%PDF-1.4\n")
	offsets := []int{}
	object := func(text string) {
		offsets = append(offsets, body.Len())
		fmt.Fprintf(&body, "%d 0 obj\n%s\nendobj\n", len(offsets), text)
	}
	object("<</Type/Catalog/Pages 2 0 R>>")
	kids := make([]string, pages)
	for i := range kids {
		kids[i] = fmt.Sprintf("%d 0 R", i+3)
	}
	object(fmt.Sprintf("<</Type/Pages/Count %d/Kids[%s]>>", count, strings.Join(kids, " ")))
	for range kids {
		object("<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]>>")
	}
	start := body.Len()
	fmt.Fprintf(&body, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&body, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&body, "trailer<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, start)
	return []byte(body.String())
}

func TestScanTellsItsPages(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	sandbox, err := NewSandbox(SandboxConfig{Executable: executable})
	require.NoError(t, err)
	for way, extract := range map[string]func(context.Context, []byte) error{
		"in process": func(ctx context.Context, data []byte) error {
			_, extractErr := New(FileTypePDF).Extract(ctx, bytes.NewReader(data))
			return extractErr
		},
		"in a child": func(ctx context.Context, data []byte) error {
			_, extractErr := sandbox.Extract(ctx, FileTypePDF, data)
			return extractErr
		},
	} {
		for name, tc := range map[string]struct {
			pages, count, want int
		}{"one": {1, 1, 1}, "many": {120, 120, 120}, "wrong count": {3, 2, 0}} {
			t.Run(way+"/"+name, func(t *testing.T) {
				scanErr := extract(t.Context(), scannedPDF(tc.pages, tc.count))
				require.ErrorIs(t, scanErr, ErrNoText)
				require.Equal(t, "extractor: pdf: "+ErrNoText.Error(), scanErr.Error(), "the text of the error stays the same")
				require.Equal(t, tc.want, ScanPages(scanErr))
			})
		}
	}
	require.Zero(t, ScanPages(errors.New("another error")))
	require.Zero(t, ScanPages(nil))
}
