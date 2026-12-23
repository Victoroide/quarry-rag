package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

var (
	errSourceAvailable  = errors.New("an index with the recorded name and host can be opened, so -source-lost is refused; keep both indexes and run -check-active to see whether it still holds the vectors")
	errSourceLossUnsure = errors.New("this does not prove that the recorded index is gone")
)

// sourceLoss records why a verification had no baseline.
type sourceLoss struct {
	Index string `json:"index"`
	Host  string `json:"host"`
	// Answer is what Pinecone said about the recorded index.
	Answer string `json:"answer"`
}

// proveSourceLoss returns nil evidence and an error unless Pinecone itself says
// that the project has no index of the recorded name. An index of that name at
// another host proves nothing: Pinecone does not document that an index keeps
// its host, so it can be the recorded one.
//
// The key of another project gets "not found" too, so the project has to be the
// recorded one. A host names its project, and the staged target stands in for
// the key: the caller opens it at its recorded host with the same key before it
// changes anything.
func (d deps) proveSourceLoss(ctx context.Context, live liveTarget, sourceHost string, dimensions int, target *pgstore.Generation) (*sourceLoss, error) {
	if live.store != "pinecone" || target.Store != "pinecone" {
		return nil, errors.New("-source-lost applies only to a lost Pinecone index that is rebuilt in Pinecone")
	}
	project := pcstore.HostProject(live.target, sourceHost)
	if project == "" {
		return nil, fmt.Errorf("%w: the recorded host %q does not name its project", errSourceLossUnsure, sourceHost)
	}
	_, closeSource, host, err := d.open(ctx, targetSpec{Store: live.store, Target: live.target, Generation: live.generation, Dimensions: dimensions})
	if err == nil {
		closeSource()
		if host == sourceHost {
			return nil, fmt.Errorf("%w: index %q at %q", errSourceAvailable, live.target, host)
		}
		if projectErr := requireProject(project, pcstore.HostProject(live.target, host)); projectErr != nil {
			return nil, projectErr
		}
		return nil, fmt.Errorf("%w: index %q exists at another host, %q; look up its number of records in Pinecone, and only if it is empty, delete it and repeat the command", errSourceLossUnsure, live.target, host)
	}
	if !pcstore.IndexNotFound(err) {
		return nil, fmt.Errorf("%w: %w", errSourceLossUnsure, err)
	}
	if projectErr := requireProject(project, pcstore.HostProject(target.Target, target.Host)); projectErr != nil {
		return nil, projectErr
	}
	return &sourceLoss{Index: live.target, Host: sourceHost, Answer: "not found"}, nil
}

func requireProject(recorded, answered string) error {
	if answered != recorded {
		return fmt.Errorf("%w: the API key belongs to project %q, but the recorded index was in project %q", errSourceLossUnsure, answered, recorded)
	}
	return nil
}

// approvedSourceLoss returns the evidence of a recorded approval that compared
// no baseline, or nil.
func approvedSourceLoss(row *pgstore.Generation) (*sourceLoss, error) {
	var approval struct {
		SourceLost *sourceLoss `json:"source_lost"`
	}
	if len(row.Verification) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(row.Verification, &approval); err != nil {
		return nil, fmt.Errorf("read the recorded approval of generation %q: %w", row.Name, err)
	}
	return approval.SourceLost, nil
}

// confirmSourceLoss repeats the proof before a target without a baseline is
// activated, and returns the reason against it or "".
func (d deps) confirmSourceLoss(ctx context.Context, live liveTarget, target *pgstore.Generation) (string, error) {
	profile, _, host, err := d.sourceProfile(ctx, live)
	if err != nil {
		return "", err
	}
	dimensions := d.cfg.EmbeddingDimensions
	if profile != nil {
		dimensions = profile.Dimensions
	}
	if _, err = d.proveSourceLoss(ctx, live, host, dimensions, target); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return fmt.Sprintf("the approval compared no baseline, and the loss of the old index is not confirmed: %v", err), nil
	}
	return "", nil
}
