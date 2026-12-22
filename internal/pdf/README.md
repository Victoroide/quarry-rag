# PDF Reader

This package is a copy of the Go module `github.com/ledongthuc/pdf` at version `v0.0.0-20261209143936-5d80f2d4399e`. Only `internal/extractor` and tests import it.

## Contents

- **Copied**: the seven source files, the fourteen upstream test files, `LICENSE` and the three files in `testdata/`.
- **Added**: `limits.go`, which holds the limits on PDF structure, `limits_test.go` and this file.
- **Left out**: `examples/`, `pdfpasswd/`, `.github/`, and the upstream `go.mod`, `go.sum` and `README.md`.
- **License**: BSD 3-Clause, in `LICENSE`. The file is included with the licenses of the container image and the server release archives.

## Differences from Upstream

- `name.go`: the comment on line 1 has different wording.
- `read.go`, structure limits: calls into `limits.go` where the reader opens a file, stores a cross-reference entry, decodes a cross-reference stream, loads an object from an object stream, resolves an object and opens a stream. `NewReaderEncrypted` passes its work to `openReader`.
- `read.go`, filters: `Value.Reader` resolves the names and parameters of all filters before it creates the first decoder.
- `read.go`, entries: the highest number of cross-reference entries is 1,048,576 instead of 8,388,608. In a classic table the limit is checked only for entries that are stored.

Record every further change to a copied file in this list. Keep new code in separate files so that the copy stays comparable with upstream. `.golangci.yml` names the copied files with lint findings; all other files in this directory are linted.

## Upkeep

- Read every upstream change within 14 days of its notice.
- Port a security-relevant upstream fix in a patch release, and every other change before each minor release.
- Until automated checks exist, compare this directory with upstream by hand before each release.
