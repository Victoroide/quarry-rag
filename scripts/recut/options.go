package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/google/uuid"
)

type options struct {
	Apply       bool
	AllowStaged bool
	// Collection limits the run to one collection; nil selects all of them, and the empty name is the default one.
	Collection *string
	// Outdated limits the run to documents whose extraction version is below the current number.
	Outdated      bool
	After         string
	Size, Overlap int
	MaxDocuments  int
	MaxEmbedCalls int
	Timeout       time.Duration
}

func parseOptions(args []string, output io.Writer) (options, error) {
	var opts options
	flags := flag.NewFlagSet("recut", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.BoolVar(&opts.Apply, "apply", false, "exchange the chunks; without it the command only reads and reports")
	flags.BoolVar(&opts.AllowStaged, "allow-staged", false, "with -apply, go on although a new vector index is staged, which then needs the changed documents again")
	collection := flags.String("collection", "", "cut only the documents of this collection; an empty value names the default collection")
	flags.BoolVar(&opts.Outdated, "outdated", false, "cut only the documents that outdated_extraction=true lists")
	flags.StringVar(&opts.After, "after", "", "continue after this document UUID")
	flags.IntVar(&opts.Size, "size", 0, "with -apply, the expected CHUNK_TOKEN_SIZE")
	flags.IntVar(&opts.Overlap, "overlap", 0, "with -apply, the expected CHUNK_OVERLAP")
	flags.IntVar(&opts.MaxDocuments, "max-documents", 1000, "maximum documents read in one run")
	flags.IntVar(&opts.MaxEmbedCalls, "max-embed-calls", 0, "maximum embedding provider calls; zero forbids them")
	flags.DurationVar(&opts.Timeout, "timeout", 30*time.Minute, "maximum duration of the run")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	set := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["collection"] {
		opts.Collection = collection
	}
	switch {
	case flags.NArg() != 0:
		return opts, errors.New("no positional arguments are accepted")
	case opts.MaxDocuments < 1 || opts.MaxEmbedCalls < 0 || opts.Timeout <= 0:
		return opts, errors.New("provide -max-documents and -timeout greater than zero and -max-embed-calls of zero or more")
	case opts.Apply && (!set["size"] || !set["overlap"]):
		return opts, errors.New("-apply needs -size and -overlap, the chunk size and overlap that you expect")
	}
	if opts.After != "" {
		id, err := uuid.Parse(opts.After)
		if err != nil || id.String() != opts.After {
			return opts, errors.New("-after must be a canonical document UUID")
		}
	}
	return opts, nil
}

// validateSettings refuses a run that cannot give the chunks that the servers give.
func validateSettings(opts options, cfg *config.Config) error {
	switch {
	case cfg.FakeMode:
		return errors.New("recut needs a stored corpus; offline fake mode keeps none")
	case cfg.VectorStore != "postgres":
		return errors.New("recut needs VECTOR_STORE=postgres: Pinecone cannot change vectors in one transaction with the chunks in PostgreSQL, so a document would be missing from answers in between; upload the documents again under new IDs instead")
	case opts.Apply && (opts.Size != cfg.ChunkTokenSize || opts.Overlap != cfg.ChunkOverlap):
		return fmt.Errorf("-size %d and -overlap %d differ from CHUNK_TOKEN_SIZE=%d and CHUNK_OVERLAP=%d; run the command with the settings of the servers", opts.Size, opts.Overlap, cfg.ChunkTokenSize, cfg.ChunkOverlap)
	}
	return nil
}
