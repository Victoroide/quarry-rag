// Package main keeps the documents of a folder in step with its files, and copies
// a collection into a folder and from there into another installation.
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
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/google/uuid"
)

var usage = `quarry-folder keeps the documents that Quarry stores for a folder in step with its files.

  quarry-folder init --collection NAME [--doc-type TYPE] [--folder UUID] DIR
      Prepare a folder: write its settings file, ` + settingsName + `.
      The collection must belong to this folder alone.
      --folder makes a lost settings file again.

  quarry-folder plan [--collection NAME] [--delete-up-to N] [--max-file-bytes N] [--json] DIR
      Show what differs. Nothing is changed.
      --collection refuses a settings file with another collection. Use it when
      others can write to the folder.

  quarry-folder apply [--collection NAME] [--delete-up-to N] [--time-limit DURATION]
                      [--max-file-bytes N] [--json] DIR
      Upload new, changed and moved files, wait until the service has processed
      them, and then delete the documents that they replace. Change the metadata
      of stored documents after a change of the settings file. The time limit is 1h.
      Documents of removed files stay, unless --delete-up-to allows as many
      deletions as are needed. With a lower number none of them is deleted.

  quarry-folder export --collection NAME [--new-source] DIR
      Copy every document of a collection into a folder of its own, with its
      name, metadata and ID. The next run copies only what is new, and stops
      if the service has none of the documents as they were copied.
      --new-source goes on then, after all documents were stored again.
      An empty NAME stands for the documents without a collection.

  quarry-folder import [--collection NAME] [--time-limit DURATION] DIR
      Store the documents of such a copy under the same IDs in the service that
      QUARRY_URL names, and wait until it has processed them, 1h at most.
      --collection refuses a copy of another collection.

The address and the token of the service come from QUARRY_URL and
QUARRY_SERVICE_TOKEN, the limit for one request from QUARRY_TIMEOUT (90s).

Files with these extensions count, in any case and in all subfolders: ` + domain.UploadExtensionsText() + `.
Other files are skipped. Files and folders that leave_out in the settings file names are left out.

Exit status: 0 no difference is left, 1 differences or errors are left, 2 the command could not run.
`

const (
	exitInStep    = 0
	exitDifferent = 1
	exitFailed    = 2
)

// environment is what a command uses of the system around it.
type environment struct {
	getenv         func(string) string
	stdout, stderr io.Writer
	pause          func(context.Context, time.Duration) error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], environment{getenv: os.Getenv, stdout: os.Stdout, stderr: os.Stderr, pause: pause})
	stop()
	os.Exit(code)
}

// run carries out one command. A command that returns an error can return the
// exit status too; otherwise it is that of a command that could not run.
func run(ctx context.Context, args []string, env environment) int {
	commands := map[string]func(context.Context, []string, environment) (int, error){
		"init": runInit, "plan": runPlan, "apply": runApply, "export": runExport, "import": runImport,
	}
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	command, ok := commands[name]
	if !ok {
		if name == "help" || name == "-h" || name == "--help" {
			_, _ = io.WriteString(env.stdout, usage)
			return exitInStep
		}
		_, _ = io.WriteString(env.stderr, usage)
		return exitFailed
	}
	code, err := command(ctx, args[1:], env)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = io.WriteString(env.stdout, usage)
		return exitInStep
	}
	if err != nil {
		_, _ = fmt.Fprintln(env.stderr, "quarry-folder:", printableLines(err.Error()))
		if code == exitInStep {
			return exitFailed
		}
	}
	return code
}

// parseFolder reads the options of a command and opens the folder that follows them.
func parseFolder(flags *flag.FlagSet, args []string) (*os.Root, error) {
	name, err := parseArguments(flags, args)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(name)
}

func parseArguments(flags *flag.FlagSet, args []string) (folder string, err error) {
	flags.SetOutput(io.Discard)
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if flags.NArg() != 1 {
		return "", errors.New("name one folder, after the options")
	}
	return flags.Arg(0), nil
}

// connect returns a client for the service and the time limit for one request.
func connect(getenv func(string) string) (api *client.Client, timeout time.Duration, err error) {
	address := getenv("QUARRY_URL")
	if address == "" {
		return nil, 0, errors.New("QUARRY_URL is required")
	}
	// The forms of the address and the token are those of quarry-mcp.
	if !strings.Contains(address, "://") {
		if host, port, splitErr := net.SplitHostPort(address); splitErr != nil || host == "" || port == "" {
			return nil, 0, errors.New("QUARRY_URL must be an HTTP address or host:port")
		}
		address = (&url.URL{Scheme: "http", Host: address}).String()
	}
	token := strings.TrimSpace(getenv("QUARRY_SERVICE_TOKEN"))
	if strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, 0, errors.New("QUARRY_SERVICE_TOKEN must not contain whitespace or control characters")
	}
	timeout = 90 * time.Second
	if value := getenv("QUARRY_TIMEOUT"); value != "" {
		if timeout, err = time.ParseDuration(value); err != nil || timeout < time.Second || timeout > 10*time.Minute {
			return nil, 0, errors.New("QUARRY_TIMEOUT must be between 1s and 10m")
		}
	}
	api, err = client.New(address, client.WithServiceToken(token), client.WithTimeout(timeout), client.WithExactMetadataNumbers())
	if err != nil {
		return nil, 0, fmt.Errorf("QUARRY_URL: %w", err)
	}
	return api, timeout, nil
}

// pin is the collection that the caller expects, or nil without the option.
type pin struct{ collection *string }

// pinCollection adds the option --collection. Whoever can write to the folder
// can change its settings file, and would otherwise choose the collection in
// which the token of the caller replaces and deletes documents.
func pinCollection(flags *flag.FlagSet) *pin {
	p := &pin{}
	// An empty value, as from an unset variable, must not count as no option.
	flags.Func("collection", "", func(value string) error {
		p.collection = &value
		return nil
	})
	return p
}

func (p *pin) readSettings(root *os.Root) (settings, error) {
	s, err := readSettings(root)
	if err != nil {
		return s, err
	}
	return s, p.check(settingsName, s.Collection)
}

// check refuses a file that names another collection than the option.
func (p *pin) check(file, collection string) error {
	if p.collection == nil {
		return nil
	}
	expected, err := textutil.NormalizeLabel(*p.collection)
	if err != nil {
		return fmt.Errorf("--collection %w", err)
	}
	if expected != collection {
		return fmt.Errorf("%s names the collection %q, and --collection %q", file, collection, expected)
	}
	return nil
}

// openCollection lists the collection of a folder and refuses one of others.
func openCollection(ctx context.Context, env environment, s settings) (*client.Client, inventory, error) {
	api, _, err := connect(env.getenv)
	if err != nil {
		return nil, inventory{}, err
	}
	stored, err := listDocuments(ctx, api, s)
	if err != nil {
		return nil, inventory{}, err
	}
	err = stored.checkCollection(s.Collection)
	return api, stored, err
}

func runInit(ctx context.Context, args []string, env environment) (int, error) {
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
	_, stored, err := openCollection(ctx, env, s)
	if err != nil {
		return 0, err
	}
	err = writeSettings(root, s)
	if err != nil {
		return 0, err
	}
	_, err = fmt.Fprintf(env.stdout, "Wrote %s for the collection %q, which holds %d documents of this folder.\n", settingsName, s.Collection, len(stored.documents))
	return exitInStep, err
}

func runPlan(ctx context.Context, args []string, env environment) (int, error) {
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	pinned := pinCollection(flags)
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
	s, err := pinned.readSettings(root)
	if err != nil {
		return 0, err
	}
	_, stored, err := openCollection(ctx, env, s)
	if err != nil {
		return 0, err
	}
	folder, err := readFolder(ctx, root, *maxFileBytes, contents{}, s.leaveOut...)
	if err != nil {
		return 0, err
	}
	actions := comparison{folder: folder, documents: stored.documents, docType: s.DocType, deleteUpTo: *deleteUpTo}.decide()
	err = newReport(s, folder, stored.foreign, actions).write(env.stdout, *asJSON)
	if len(actions) > 0 {
		return exitDifferent, err
	}
	return exitInStep, err
}

func runApply(ctx context.Context, args []string, env environment) (int, error) {
	flags := flag.NewFlagSet("apply", flag.ContinueOnError)
	pinned := pinCollection(flags)
	limit := flags.Duration("time-limit", time.Hour, "")
	deleteUpTo := flags.Int("delete-up-to", 0, "")
	maxFileBytes := flags.Int64("max-file-bytes", defaultMaxFileBytes, "")
	asJSON := flags.Bool("json", false, "")
	root, err := parseFolder(flags, args)
	if err != nil {
		return exitFailed, err
	}
	defer func() { _ = root.Close() }()
	if *limit <= 0 || *maxFileBytes < 1 || *deleteUpTo < 0 {
		return exitFailed, errors.New("--time-limit and --max-file-bytes must be positive, and --delete-up-to must not be negative")
	}
	s, err := pinned.readSettings(root)
	if err != nil {
		return exitFailed, err
	}
	api, stored, err := openCollection(ctx, env, s)
	if err != nil {
		return exitFailed, err
	}
	a := applier{caller: caller{api: api, pause: env.pause, notice: env.stderr}, settings: s, root: root, maxFileBytes: *maxFileBytes, deleteUpTo: *deleteUpTo}
	r, sent, err := a.apply(ctx, stored, *limit)
	if err != nil && !sent {
		return exitFailed, err
	}
	err = errors.Join(err, r.write(env.stdout, *asJSON))
	if err != nil || r.Counts[string(actionError)]+r.Counts[string(actionKeep)] > 0 {
		return exitDifferent, err
	}
	return exitInStep, nil
}
