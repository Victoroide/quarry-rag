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
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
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
	context.AfterFunc(ctx, stop) // A second signal ends the process at once.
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
	return execute(ctx, cfg, pg, opts, providers{embedder: embedder.NewSingleAttempt, index: openIndex}, os.Stdout)
}

// providers connect to the services outside of PostgreSQL, so that tests can replace them.
type providers struct {
	embedder func(context.Context, *config.Config) (domain.EmbeddingProvider, error)
	index    func(context.Context, *config.Config) (*pcstore.Client, error)
}

// openIndex connects to the Pinecone index of the servers. The command counts and repeats its requests itself.
func openIndex(ctx context.Context, cfg *config.Config) (*pcstore.Client, error) {
	single := *cfg
	single.PineconeMaxAttempts = 1
	return pcstore.NewPineconeClient(ctx, &single)
}

// execute runs one invocation and always writes its report once documents are read.
func execute(ctx context.Context, cfg *config.Config, pg *pgstore.Client, opts options, connect providers, out io.Writer) error {
	generation := cfg.ActiveVectorGeneration()
	store, target := cfg.VectorTarget()
	pg.SetAuthzMode(cfg.AuthzMode)
	var hosted *hostedStore
	host := ""
	if store == "pinecone" {
		index, err := connect.index(ctx, cfg)
		if err != nil {
			return fmt.Errorf("open the active vector index: %w", err)
		}
		defer func() { _ = index.Close() }()
		pg.EnableHostedVectorManifests(cfg.HostedVectorManifest)
		hosted, host = newHostedStore(cfg, pg, index), index.Host()
	}
	if err := pg.PinExistingVectorGeneration(ctx, generation, store, target, host, cfg.EmbeddingSettings()); err != nil {
		return fmt.Errorf("pin the active vector index: %w", err)
	}
	if hosted == nil {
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
	}
	staged, retired, err := pg.InactiveGenerations(ctx)
	if err != nil {
		return err
	}
	if opts.Apply && len(staged) > 0 && !opts.AllowStaged {
		return fmt.Errorf("the vector index %s is staged, and every document that is cut now has to be staged again; activate it first, or go on with -allow-staged", strings.Join(staged, ", "))
	}
	r := &recutter{corpus: pg, cut: pipeline.NewConfiguredChunkStage(cfg), compareModel: cfg.EmbeddingModelCheck, opts: opts}
	checkRights := func(ctx context.Context) error { return pg.CheckExchangeRights(ctx, opts.Context != "") }
	if hosted != nil {
		r.corpus, r.hosted, checkRights = hosted, hosted, pg.CheckHostedExchangeRights
	}
	if opts.Apply {
		if err := checkRights(ctx); err != nil {
			return err
		}
	}
	r.report = report{
		Applied: opts.Apply, Generation: generation, Staged: staged, Retired: retired,
		Settings: settings{Size: cfg.ChunkTokenSize, Overlap: cfg.ChunkOverlap, InputProfile: cfg.EmbeddingInputProfile != nil, Context: embeddingContext(cfg)},
	}
	if opts.Apply && opts.MaxEmbedCalls > 0 {
		provider, connectErr := connect.embedder(ctx, cfg)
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
