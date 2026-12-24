// Package main stores the words of all chunks in a table next to their vectors,
// checks that none is missing, and removes the table again.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

func main() {
	signal.Ignore(syscall.SIGPIPE)
	if err := run(); err != nil && !errors.Is(err, flag.ErrHelp) {
		slog.Error("words", "error", err)
		os.Exit(1)
	}
}

func run() error {
	opts, err := parseOptions(os.Args[1:], os.Stderr)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if settingsErr := validateSettings(cfg, opts); settingsErr != nil {
		return settingsErr
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	pg, err := pgstore.NewCorpusClient(ctx, cfg.DatabaseURL, cfg.DatabaseSchema)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := pg.Close(context.WithoutCancel(ctx)); closeErr != nil {
			slog.Error("close document store", "error", closeErr)
		}
	}()
	if opts.Generation == "" {
		if opts.Generation, err = servedGeneration(ctx, pg, cfg.ActiveVectorGeneration()); err != nil {
			return err
		}
	}
	return execute(ctx, pg, opts, os.Stdout)
}

type options struct {
	Apply, Drop bool
	Generation  string
	Timeout     time.Duration
}

// servedGeneration returns the configured generation if the database serves it. The words of
// another one would look complete, and no search would find them.
func servedGeneration(ctx context.Context, pg *pgstore.Client, configured string) (string, error) {
	state, err := pg.VectorState(ctx)
	if err != nil {
		return "", err
	}
	if state.Active != configured {
		return "", fmt.Errorf("the database serves the vector generation %q, but VECTOR_GENERATION stands for %q; set it as for the servers, or name a generation with -generation", state.Active, configured)
	}
	return configured, nil
}

func parseOptions(args []string, output io.Writer) (options, error) {
	var opts options
	flags := flag.NewFlagSet("words", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.BoolVar(&opts.Apply, "apply", false, "change the database; without it the command only reads and reports")
	flags.BoolVar(&opts.Drop, "drop", false, "remove the table of words instead of filling it")
	flags.StringVar(&opts.Generation, "generation", "", "vector generation whose chunks are meant; the served one by default")
	flags.DurationVar(&opts.Timeout, "timeout", 30*time.Minute, "maximum duration of the run")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	switch {
	case flags.NArg() != 0:
		return opts, errors.New("no positional arguments are accepted")
	case opts.Timeout <= 0:
		return opts, errors.New("provide -timeout greater than zero")
	case opts.Generation != "" && !pgstore.ValidGenerationName(opts.Generation):
		return opts, fmt.Errorf("invalid vector generation %q", opts.Generation)
	}
	return opts, nil
}

func validateSettings(cfg *config.Config, opts options) error {
	switch {
	case cfg.FakeMode:
		return errors.New("words needs a stored corpus; offline fake mode keeps none")
	case cfg.VectorStore != "postgres":
		return errors.New("words needs VECTOR_STORE=postgres, because the words stand next to the vectors in PostgreSQL")
	case opts.Drop && opts.Apply && cfg.KeywordSearch:
		return errors.New("KEYWORD_SEARCH is on, and uploads of a server with it would fail without the table; turn it off and restart the servers first")
	}
	return nil
}

type report struct {
	Applied    bool   `json:"applied"`
	Generation string `json:"generation"`
	Table      string `json:"table"`
	// Exists, Chunks, WithoutWords and Bytes describe the state at the end of the run.
	Exists       bool  `json:"exists"`
	Chunks       int64 `json:"chunks"`
	WithoutWords int64 `json:"chunks_without_words"`
	Bytes        int64 `json:"bytes"`
	// Added counts the chunks whose words this run stored.
	Added    int64  `json:"added"`
	Stopped  string `json:"stopped,omitempty"`
	Complete bool   `json:"complete"`
	NextStep string `json:"next_step,omitempty"`
}

const (
	batchSize = 500
	// maxPasses bounds the runs over all chunks. A pass leaves out chunks that an
	// upload is changing, and misses those that come in behind it.
	maxPasses = 5
	stateTime = 30 * time.Second
)

// execute runs one invocation and always writes its report once the table is found.
func execute(ctx context.Context, pg *pgstore.Client, opts options, out io.Writer) error {
	words, err := pg.ChunkWords(opts.Generation)
	if err != nil {
		return err
	}
	before, err := words.State(ctx)
	if err != nil {
		return err
	}
	rep := report{Applied: opts.Apply, Generation: opts.Generation, Table: words.Table()}
	rep.set(before)
	var runErr error
	switch {
	case opts.Apply && opts.Drop:
		runErr = words.Drop(ctx)
	case opts.Apply:
		runErr = fill(ctx, words, &rep)
	case before.Exists && !opts.Drop:
		runErr = words.Check(ctx)
	}
	if runErr != nil {
		rep.Stopped = "error"
		if ctx.Err() != nil {
			rep.Stopped = "interrupted"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				rep.Stopped, runErr = "time limit", nil
			}
		}
	}
	if opts.Apply {
		// A run that was stopped still tells what is left.
		stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stateTime)
		defer cancel()
		after, stateErr := words.State(stateCtx)
		if stateErr != nil {
			return errors.Join(runErr, stateErr)
		}
		rep.set(after)
	}
	rep.finish(opts)
	if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
		return errors.Join(runErr, fmt.Errorf("write report: %w", encodeErr))
	}
	return runErr
}

// fill makes the table and stores the words that are missing.
func fill(ctx context.Context, words *pgstore.ChunkWords, rep *report) error {
	if err := words.Create(ctx); err != nil {
		return err
	}
	for range maxPasses {
		found := int64(0)
		for after := ""; ; {
			added, last, err := words.AddMissing(ctx, after, batchSize)
			if err != nil {
				return err
			}
			if added == 0 {
				break
			}
			found, after = found+int64(added), last
		}
		rep.Added += found
		state, err := words.State(ctx)
		if err != nil {
			return err
		}
		if state.Missing == 0 {
			break
		}
		select { // The uploads that hold the others need a moment.
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if rep.Added == 0 {
		return nil
	}
	return words.Analyze(ctx)
}

func (r *report) set(state pgstore.WordState) {
	r.Exists, r.Chunks, r.WithoutWords, r.Bytes = state.Exists, state.Chunks, state.Missing, state.Bytes
}

// finish sets the fields that follow from the others.
func (r *report) finish(opts options) {
	if opts.Drop {
		r.Complete = r.Stopped == "" && !r.Exists
		if !r.Complete {
			r.NextStep = "add -apply to remove the table"
			if opts.Apply {
				r.NextStep = "run the command again"
			}
		}
		return
	}
	r.Complete = r.Stopped == "" && r.Exists && r.WithoutWords == 0
	switch {
	case r.Complete:
	case r.Stopped == "error" && !opts.Apply:
		r.NextStep = "remove the table with -drop -apply and build it again"
	case opts.Apply:
		r.NextStep = "run the command again; it goes on with the chunks that have no words yet"
	default:
		r.NextStep = "add -apply to store the missing words"
	}
}
