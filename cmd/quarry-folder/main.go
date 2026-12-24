// Package main compares a folder with the documents that Quarry stores for it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/google/uuid"
)

const usage = `quarry-folder compares a folder with the documents that Quarry stores for it.

  quarry-folder init --collection NAME [--doc-type TYPE] [--folder UUID] DIR
      Prepare a folder: write its settings file, ` + settingsName + `.
      The collection must belong to this folder alone.
      --folder makes a lost settings file again.

  quarry-folder plan [--delete-up-to N] [--max-file-bytes N] [--json] DIR
      Show what differs. Nothing is changed.

The address and the token of the service come from QUARRY_URL and
QUARRY_SERVICE_TOKEN, the limit for one request from QUARRY_TIMEOUT (90s).

Exit status: 0 no difference, 1 differences, 2 the command could not run.
`

const (
	exitInStep    = 0
	exitDifferent = 1
	exitFailed    = 2
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	commands := map[string]func(context.Context, []string, func(string) string, io.Writer) (int, error){
		"init": runInit, "plan": runPlan,
	}
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	command, ok := commands[name]
	if !ok {
		if name == "help" || name == "-h" || name == "--help" {
			_, _ = io.WriteString(stdout, usage)
			return exitInStep
		}
		_, _ = io.WriteString(stderr, usage)
		return exitFailed
	}
	code, err := command(ctx, args[1:], getenv, stdout)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = io.WriteString(stdout, usage)
		return exitInStep
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "quarry-folder:", printableLines(err.Error()))
		return exitFailed
	}
	return code
}

// parseFolder reads the options of a command and opens the folder that follows them.
func parseFolder(flags *flag.FlagSet, args []string) (*os.Root, error) {
	flags.SetOutput(io.Discard)
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	if flags.NArg() != 1 {
		return nil, errors.New("name one folder, after the options")
	}
	return os.OpenRoot(flags.Arg(0))
}

func connect(getenv func(string) string) (*client.Client, error) {
	address := getenv("QUARRY_URL")
	if address == "" {
		return nil, errors.New("QUARRY_URL is required")
	}
	// The forms of the address and the token are those of quarry-mcp.
	if !strings.Contains(address, "://") {
		if host, port, err := net.SplitHostPort(address); err != nil || host == "" || port == "" {
			return nil, errors.New("QUARRY_URL must be an HTTP address or host:port")
		}
		address = (&url.URL{Scheme: "http", Host: address}).String()
	}
	token := strings.TrimSpace(getenv("QUARRY_SERVICE_TOKEN"))
	if strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, errors.New("QUARRY_SERVICE_TOKEN must not contain whitespace or control characters")
	}
	timeout := 90 * time.Second
	if value := getenv("QUARRY_TIMEOUT"); value != "" {
		var err error
		if timeout, err = time.ParseDuration(value); err != nil || timeout < time.Second || timeout > 10*time.Minute {
			return nil, errors.New("QUARRY_TIMEOUT must be between 1s and 10m")
		}
	}
	api, err := client.New(address, client.WithServiceToken(token), client.WithTimeout(timeout), client.WithExactMetadataNumbers())
	if err != nil {
		return nil, fmt.Errorf("QUARRY_URL: %w", err)
	}
	return api, nil
}

// openCollection lists the collection of a folder and refuses one of others.
func openCollection(ctx context.Context, getenv func(string) string, s settings) (inventory, error) {
	api, err := connect(getenv)
	if err != nil {
		return inventory{}, err
	}
	stored, err := listDocuments(ctx, api, s)
	if err != nil {
		return inventory{}, err
	}
	err = stored.checkCollection(s.Collection)
	return stored, err
}

func runInit(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) (int, error) {
	s := settings{Version: settingsVersion, Folder: uuid.New(), Metadata: map[string]any{}}
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.StringVar(&s.Collection, "collection", "", "")
	flags.StringVar(&s.DocType, "doc-type", "", "")
	flags.TextVar(&s.Folder, "folder", s.Folder, "")
	root, err := parseFolder(flags, args)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	err = s.normalize()
	if err != nil {
		return 0, err
	}
	if _, statErr := root.Lstat(settingsName); statErr == nil {
		return 0, fmt.Errorf("the folder already has a %s", settingsName)
	}
	stored, err := openCollection(ctx, getenv, s)
	if err != nil {
		return 0, err
	}
	err = writeSettings(root, s)
	if err != nil {
		return 0, err
	}
	_, err = fmt.Fprintf(stdout, "Wrote %s for the collection %q, which holds %d documents of this folder.\n", settingsName, s.Collection, len(stored.documents))
	return exitInStep, err
}

func runPlan(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) (int, error) {
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	deleteUpTo := flags.Int("delete-up-to", 0, "")
	maxFileBytes := flags.Int64("max-file-bytes", defaultMaxFileBytes, "")
	asJSON := flags.Bool("json", false, "")
	root, err := parseFolder(flags, args)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	if *deleteUpTo < 0 || *maxFileBytes < 1 {
		return 0, errors.New("--delete-up-to must not be negative, and --max-file-bytes must be positive")
	}
	s, err := readSettings(root)
	if err != nil {
		return 0, err
	}
	stored, err := openCollection(ctx, getenv, s)
	if err != nil {
		return 0, err
	}
	folder, err := readFolder(ctx, root, *maxFileBytes)
	if err != nil {
		return 0, err
	}
	actions := comparison{folder: folder, documents: stored.documents, docType: s.DocType, deleteUpTo: *deleteUpTo}.decide()
	r := newReport(s, folder, stored.foreign, actions)
	if *asJSON {
		err = r.writeJSON(stdout)
	} else {
		err = r.writeText(stdout)
	}
	if len(actions) > 0 {
		return exitDifferent, err
	}
	return exitInStep, err
}
