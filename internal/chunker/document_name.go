package chunker

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/clipperhouse/uax29/v2/graphemes"
)

const (
	// maxNameTokens bounds the name of a document by the estimate of EstimateTokens.
	maxNameTokens = 64
	// namedChunkVersion stands in the IDs of chunks whose vectors hold a name. Another way to
	// put the name into a vector needs another version, because a reindex knows a vector by its ID.
	namedChunkVersion = "quarry.chunk.name.v1\x00"
)

// DocumentName returns the name that the vectors of a document hold beside the text of each
// chunk: the name of the file without its ending, a line break, and the first line of the text
// that has a letter. A document without one of them has the other, and one without both has
// the empty name. text is the stored text and fileType the stored type, which is empty for a
// text sent as JSON. The same document always gets the same name.
func DocumentName(fileName, text, fileType string) string {
	name := limitName(fileTitle(fileName), maxNameTokens)
	return limitName(strings.TrimSpace(name+"\n"+firstLine(text, fileType)), maxNameTokens)
}

// FitName shortens a name by whole words until it takes at most a quarter of each limit of the
// profile, so that every chunk keeps room for its text. It can leave nothing.
func FitName(ctx context.Context, name string, profile *embeddinginput.Profile) (string, error) {
	for tokens := maxNameTokens; name != ""; tokens-- {
		name = limitName(name, tokens)
		err := profile.AllowsPrefix(ctx, domain.EmbeddingInput(name, ""))
		if !errors.Is(err, embeddinginput.ErrInputLimit) {
			return name, err
		}
	}
	return "", nil
}

// fileTitle returns the name of a file without its ending. Only the endings that the service takes
// are cut, so that "Manual 1.2" and "Report v1.2b" stay whole.
func fileTitle(fileName string) string {
	name := textutil.NormalizeCell(fileName)
	ending := path.Ext(name)
	known := domain.IsUploadExtension(ending) || slices.Contains(domain.PictureExtensions, strings.ToLower(ending))
	if !known || len(ending) == len(name) {
		return name
	}
	return strings.TrimSpace(strings.TrimSuffix(name, ending))
}

// firstLine returns the first line of a stored text that has a letter. A table has none: its first line
// holds the names of its columns, and that of a workbook the name of its first sheet only.
func firstLine(text, fileType string) string {
	switch fileType {
	case "csv", "xlsx", "ods":
		return ""
	case "eml": // As in ForMessage, a tag that is still there is what the writer means.
	default:
		text = stripMarkup(text, fileType != "" && fileType != "text")
	}
	for line := range strings.FieldsFuncSeq(text, isLineEnd) {
		if strings.ContainsFunc(line, unicode.IsLetter) {
			return textutil.NormalizeCell(line)
		}
	}
	return ""
}

func isLineEnd(r rune) bool {
	switch r {
	case '\n', '\r', '\f', '\v', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// limitName cuts a name after the last whole word within so many estimated tokens. Scripts without
// spaces between words are cut between characters. A first word above the limit leaves nothing.
func limitName(name string, tokens int) string {
	var estimate tokenEstimate
	end, inWord := 0, false
	for clusters := graphemes.FromString(name); clusters.Next(); {
		first, _ := utf8.DecodeRuneInString(clusters.Value())
		startsInWord := (unicode.IsLetter(first) || unicode.IsDigit(first)) && !textutil.IsDenseScript(first)
		if !inWord || !startsInWord {
			end = clusters.Start()
		}
		inWord = startsInWord
		for _, r := range clusters.Value() {
			estimate.addRune(r)
		}
		if estimate.count() > tokens {
			return strings.TrimSpace(name[:end])
		}
	}
	return name
}

// NameChunks puts the name of the document into the IDs of its chunks, so that a vector with
// another name has another ID. Without a name the IDs stay as they are.
func NameChunks(chunks []domain.Chunk, name string) {
	if name == "" {
		return
	}
	for i := range chunks {
		chunks[i].ID = domain.ChunkID(chunkID(namedChunkVersion+name+"\x00"+string(chunks[i].ID), chunks[i].Index))
	}
}
