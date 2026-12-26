package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/config"
	s3store "github.com/Victoroide/quarry-rag/internal/store/s3"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// startBucket returns a storage client whose objects are kept in memory. Its
// server refuses to see the token of the service.
func startBucket(t *testing.T) *s3store.Client {
	t.Helper()
	var objects sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(fmt.Sprint(r.Header, r.URL), testToken) || r.Header.Get("X-Service-Token") != "" {
			t.Error("the bucket sees the service token")
		}
		if r.Method == http.MethodPut {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			objects.Store(r.URL.Path, data)
			w.Header().Set("ETag", `"synthetic"`)
			return
		}
		data, ok := objects.Load(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(w, bytes.NewReader(data.([]byte)))
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", server.URL)
	bucket, err := s3store.New(t.Context(), &config.Config{AWSRegion: "us-east-1", AWSAccessKeyID: "synthetic", AWSSecretKey: "synthetic", S3Bucket: "originals"})
	require.NoError(t, err)
	return bucket
}

// startInstallation returns a client and a function that runs a command against
// a service with a database, and with a bucket if it is wanted.
func startInstallation(t *testing.T, bucket bool) (service *client.Client, command func(...string) result) {
	t.Helper()
	address := startService(t, true, func(deps *api.RouterDeps) {
		deps.Config.DocumentTextDownload = true
		if bucket {
			deps.S3Client = startBucket(t)
		}
	})
	service, err := client.New(address, client.WithServiceToken(testToken), client.WithExactMetadataNumbers())
	require.NoError(t, err)
	env := map[string]string{"QUARRY_URL": address, "QUARRY_SERVICE_TOKEN": testToken}
	return service, func(args ...string) result {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), args, environment{
			getenv: func(name string) string { return env[name] }, stdout: &stdout, stderr: &stderr,
			pause: func(ctx context.Context, _ time.Duration) error { return pause(ctx, 10*time.Millisecond) },
		})
		return result{code, stdout.String(), stderr.String()}
	}
}

// uploads has one file of every format, and names that a file system changes or refuses.
func uploads(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{
		"deck.pptx":  string(testutil.PPTXPackage(t, testutil.PPTXTitle("Budget")+testutil.PPTXBox("A box on the first slide."))),
		"report.pdf": string(testutil.PDFWithPageStreams("BT /F1 12 Tf 72 700 Td (The report names the numbers of the first quarter.) Tj ET")),
		"book.xlsx": string(testutil.XLSXBook{Names: []string{"Prices", "Notes"}, Sheets: []string{
			testutil.XLSXRows([]string{"Prices | EUR"}, []string{"Region", "#2023", "#2024"}, []string{"North", "#1.5", "=1+1"}, nil, []string{"Later"}, []string{"Region", "Sales"}, []string{"007", "#8"}),
			testutil.XLSXRows([]string{"Only"}, []string{"lines"}),
		}}.Data(t)),
		"page.html":    "<!doctype html><title>Page</title><p>A page with a paragraph.</p>",
		"page.htm":     "<meta charset=iso-8859-1><p>Caf\xe9 in another encoding</p>",
		"notes.md":     "# Notes\r\n\r\nWith line ends of Windows.",
		"Notes.md":     "# Notes\n\nThe name differs only in case.",
		"b.markdown":   "# More",
		"prices.csv":   "Article;Net price;Article\r\nA17;16,50;\"two\r\nlines, \"\"quoted\"\"\"\r\n;;\r\nA18;1;\r\n",
		"names.tsv":    "\tName, first\nx\tEva\n",
		"one.CSV":      "Name\nEva\n",
		"latin.csv":    "Gr\xf6\xdfe;Preis\n1;2\x80\n",
		"latin.md":     "Gr\xf6\xdfe",
		"latin":        "Gr\xf6\xdfe without an extension",
		"latin.log":    "Gr\xf6\xdfe with an unknown one",
		"Caf\u00e9.md": "composed", "Cafe\u0301.md": "decomposed",
		`..\..\up.txt`: "backslashes", "...txt": "dots", "CON.txt": "a reserved name", "a:b*?.txt": "characters", "two\nlines.txt": "a line break",
		strings.Repeat("x", 1020) + ".txt": "the longest name",
	}
	for _, name := range []string{"scripts.doc", "scripts.docx"} {
		data, err := fs.ReadFile(os.DirFS(filepath.Join("..", "..", "internal", "extractor", "testdata")), name)
		require.NoError(t, err)
		files[name] = string(data)
	}
	return files
}

// kept returns what an import has to keep of every document in a collection.
func kept(t *testing.T, service *client.Client, withFile bool) map[string]string {
	t.Helper()
	found := map[string]string{}
	reader := caller{api: service}
	require.NoError(t, reader.eachDocument(t.Context(), "handbook", func(d *client.DocumentIncarnationSummary) error {
		require.Equal(t, statusCompleted, d.Status)
		text, err := service.DocumentText(t.Context(), d.ID)
		require.NoError(t, err)
		if !withFile && (d.FileType == nil || *d.FileType != typeOfTables && *d.FileType != typeOfWorkbooks) {
			d.FileName, d.FileType = nil, nil
		}
		line, err := json.Marshal([]any{d.FileName, d.FileType, d.DocType, d.Metadata, text.SHA256})
		found[d.ID] = string(line)
		return err
	}))
	return found
}

func TestExportAndImportBetweenTwoServices(t *testing.T) {
	for name, bucket := range map[string]bool{"original files": true, "stored text": false} {
		t.Run(name, func(t *testing.T) {
			from, runFrom := startInstallation(t, bucket)
			to, runTo := startInstallation(t, bucket)
			folder, first, second := t.TempDir(), filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")

			// Some documents belong to a synchronized folder, the others were sent by hand.
			require.Equal(t, exitInStep, runFrom("init", "--collection", "handbook", folder).code)
			writeFile(t, folder, "sub/a.md", "A file of the folder.")
			writeFile(t, folder, "b.txt", "Another file of the folder.")
			got := runFrom("apply", folder)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			metadata := map[string]any{"digits": json.Number("12345678901234567890"), "price": json.Number("1.50"), "deep": map[string]any{"list": []any{nil, true, "<&>\u2028"}}}
			files := uploads(t)
			for name, data := range files {
				encoding := ""
				if strings.HasPrefix(name, "latin") {
					encoding = windows1252
				}
				_, err := from.IngestFile(t.Context(), client.FileUpload{
					Reader: strings.NewReader(data), Filename: name, DocType: "contract", Collection: "handbook", DocumentID: uuid.NewString(), Metadata: metadata, Encoding: encoding,
				})
				require.NoError(t, err, name)
			}
			// The same name and content twice.
			for range 2 {
				_, err := from.IngestFile(t.Context(), client.FileUpload{Reader: strings.NewReader("same"), Filename: "same.txt", Collection: "handbook", DocumentID: uuid.NewString()})
				require.NoError(t, err)
			}
			_, err := from.Ingest(t.Context(), client.IngestRequest{Content: " A text\r\nwithout a file.\t\u00e9 ", Collection: "handbook", Metadata: map[string]any{"source_file": "by hand"}})
			require.NoError(t, err)
			_, err = from.Ingest(t.Context(), client.IngestRequest{Content: "Not in the collection."})
			require.NoError(t, err)
			total := len(files) + 5
			require.Eventually(t, func() bool {
				page, listErr := from.ListDocuments(t.Context(), client.ListOptions{})
				if listErr != nil || len(page.Documents) != total+1 {
					return false
				}
				for i := range page.Documents {
					if page.Documents[i].Status != statusCompleted {
						return false
					}
				}
				return true
			}, 20*time.Second, 50*time.Millisecond)

			got = runFrom("export", "--collection", "handbook", first)
			require.Equal(t, result{exitInStep, fmt.Sprintf("Collection handbook: %d copied, 0 unchanged, 0 waiting, 0 errors, 0 deleted meanwhile, 0 files left over.\n", total), ""}, got)
			got = runFrom("export", "--collection", "handbook", first)
			require.Contains(t, got.stdout, fmt.Sprintf(" 0 copied, %d unchanged,", total))

			got = runTo("import", first)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			require.Contains(t, got.stdout, fmt.Sprintf(" %d imported, 0 already there (content not compared),", total))
			require.Equal(t, kept(t, from, bucket), kept(t, to, bucket))
			got = runTo("import", first)
			require.Equal(t, result{exitInStep, fmt.Sprintf("Collection handbook: 0 imported, %d already there (content not compared), 0 not in the copy, 0 errors.\n", total), ""}, got)
			require.Equal(t, exitInStep, runTo("plan", folder).code, "the original folder knows its documents again")

			// A copy of the copy has the same files under the same names.
			require.Equal(t, exitInStep, runTo("export", "--collection", "handbook", second).code)
			before, after := snapshot(t, first), snapshot(t, second)
			delete(before, listName)
			delete(after, listName)
			require.Len(t, before, total)
			require.Equal(t, before, after)
		})
	}
}
