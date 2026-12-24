// Package main cuts stored documents again with the current chunk settings,
// without their original files and without taking them out of the answers.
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
	"strings"
	"syscall"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

func main() {
	signal.Ignore(syscall.SIGPIPE)
	if err := run(); err != nil && !errors.Is(err, flag.ErrHelp) {
		slog.Error("recut", "error", err)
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
	if settingsErr := validateSettings(opts, cfg); settingsErr != nil {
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
	return execute(ctx, cfg, pg, opts, embedder.NewSingleAttempt, os.Stdout)
}

type newEmbedder func(context.Context, *config.Config) (domain.EmbeddingProvider, error)

// execute runs one invocation and always writes its report once documents are read.
func execute(ctx context.Context, cfg *config.Config, pg *pgstore.Client, opts options, connect newEmbedder, out io.Writer) error {
	generation := cfg.ActiveVectorGeneration()
	store, target := cfg.VectorTarget()
	pg.SetAuthzMode(cfg.AuthzMode)
	if err := pg.PinExistingVectorGeneration(ctx, generation, store, target, "", cfg.EmbeddingSettings()); err != nil {
		return fmt.Errorf("pin the active vector index: %w", err)
	}
	var storeOptions []pgstore.VectorOption
	if cfg.KeywordSearch {
		storeOptions = append(storeOptions, pgstore.WithChunkWords())
	}
	vectors, err := pgstore.OpenGenerationVectorStore(ctx, pg, cfg.EmbeddingDimensions, generation, storeOptions...)
	if err != nil {
		return fmt.Errorf("open the active vector index: %w", err)
	}
	if words := vectors.Words(); words != nil && opts.Apply {
		if writerErr := words.CheckWriter(ctx); writerErr != nil {
			return writerErr
		}
	}
	vectors.RouteCompletion()
	staged, retired, err := pg.InactiveGenerations(ctx)
	if err != nil {
		return err
	}
	if opts.Apply && len(staged) > 0 && !opts.AllowStaged {
		return fmt.Errorf("the vector index %s is staged, and every document that is cut now has to be staged again; activate it first, or go on with -allow-staged", strings.Join(staged, ", "))
	}
	if opts.Apply {
		if err := pg.CheckExchangeRights(ctx); err != nil {
			return err
		}
	}
	r := &recutter{corpus: pg, cut: pipeline.NewConfiguredChunkStage(cfg), compareModel: cfg.EmbeddingModelCheck, opts: opts}
	r.report = report{
		Applied: opts.Apply, Generation: generation, Staged: staged, Retired: retired,
		Settings: settings{Size: cfg.ChunkTokenSize, Overlap: cfg.ChunkOverlap, InputProfile: cfg.EmbeddingInputProfile != nil, LineBoundaries: cfg.PreserveSourceLineBoundaries},
	}
	if opts.Apply && opts.MaxEmbedCalls > 0 {
		provider, connectErr := connect(ctx, cfg)
		if connectErr != nil {
			return fmt.Errorf("embedding provider: %w", connectErr)
		}
		r.meter = &meteredEmbedder{provider: provider, limit: int64(opts.MaxEmbedCalls)}
		r.embed = pipeline.NewEmbedStage(r.meter, cfg.EmbedConcurrency)
	}
	runErr := r.run(ctx)
	if encodeErr := json.NewEncoder(out).Encode(r.report); encodeErr != nil {
		return errors.Join(runErr, fmt.Errorf("write report: %w", encodeErr))
	}
	return runErr
}
