package index

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/chunk"
)

// OwnedAnswerDocument binds an immutable canonical text to its indexed path.
type OwnedAnswerDocument struct {
	ID         string
	Path       string
	TextDigest string
}

// OwnedAnswerText reads canonical Markdown from the still-open source cut.
type OwnedAnswerText interface {
	Text(context.Context, string) (string, error)
}

// OwnedAnswerCorpus carries body-free membership from one validated source cut.
type OwnedAnswerCorpus struct {
	Binding    string
	Filter     string
	Generation string
	Documents  []OwnedAnswerDocument
	Source     OwnedAnswerText
}

func chunkOwnedAnswer(ctx context.Context, source OwnedAnswerText, doc OwnedAnswerDocument, chunker Chunker) ([]semsearch.Chunk, error) {
	text, err := source.Text(ctx, doc.ID)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(text))
	if hex.EncodeToString(digest[:]) != doc.TextDigest {
		return nil, fmt.Errorf("owned answer canonical text digest mismatch")
	}
	var chunks []semsearch.Chunk
	if len(text) <= maxFileBytes && (len(text) >= emptyFileBytes || strings.TrimSpace(text) != "") {
		text = chunk.DecodeReplace([]byte(text))
		chunks = chunker.ChunkFile(ctx, doc.Path, DetectLanguage(doc.Path), text)
	}
	return chunks, ctx.Err()
}
