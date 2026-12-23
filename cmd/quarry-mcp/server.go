package main

import (
	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/mcptools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newServer(cfg config) (*mcp.Server, error) {
	opts := []client.Option{client.WithServiceToken(cfg.token), client.WithTimeout(cfg.timeout), client.WithExactMetadataNumbers()}
	if cfg.subjectTokenFile != "" {
		opts = append(opts, client.WithSubjectCredentialProvider(subjectTokenFile(cfg.subjectTokenFile)))
	}
	api, err := client.New(cfg.baseURL, opts...)
	if err != nil {
		return nil, err
	}
	s, err := mcptools.New(api, mcptools.Options{Token: cfg.token, ReadOnly: cfg.readOnly})
	if err != nil {
		return nil, err
	}
	if !cfg.readOnly && len(cfg.fileRoots) > 0 {
		registerIngestFileTool(s, api, cfg)
	}
	return s, nil
}
