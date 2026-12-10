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

// AnswerFeedCursor marks a position in the answer change feed.
type AnswerFeedCursor struct {
	Epoch string
	Seq   uint64
}

// AnswerChange carries one answer's membership, hydrated fields, and canonical text.
type AnswerChange struct {
	ID         string
	Member     bool
	TextDigest string
	Title      string
	Body       string
	Text       string
}

// AnswerFeedSource supplies incremental answer changes or full resets from a cursor.
type AnswerFeedSource interface {
	AnswerChanges(ctx context.Context, since AnswerFeedCursor) (changes []AnswerChange, next AnswerFeedCursor, reset bool, err error)
}

// PrimedAnswerReset holds a zero-cursor reset captured while no online store existed.
type PrimedAnswerReset struct {
	Changes []AnswerChange
	Next    AnswerFeedCursor
}

// OnlineAnswerFeed binds a canonical filter identity to an answer change feed.
type OnlineAnswerFeed struct {
	Filter    string
	Source    AnswerFeedSource
	ColdReset *PrimedAnswerReset
}

// OnlineAnswer holds the hydrated answer fields returned to a query caller.
type OnlineAnswer struct {
	ID    string
	Title string
	Body  string
}

// ShortAnswerID returns the 7-character short prefix for full answer IDs.
func ShortAnswerID(id string) string {
	if len(id) > 7 {
		return id[:7]
	}
	return id
}

func answerPath(id string) string {
	return ShortAnswerID(id) + ".md"
}

func chunkAnswerChange(ctx context.Context, change AnswerChange, chunker Chunker) ([]semsearch.Chunk, error) {
	digest := sha256.Sum256([]byte(change.Text))
	if hex.EncodeToString(digest[:]) != change.TextDigest {
		return nil, fmt.Errorf("owned answer canonical text digest mismatch")
	}
	path := answerPath(change.ID)
	var chunks []semsearch.Chunk
	if len(change.Text) <= maxFileBytes && (len(change.Text) >= emptyFileBytes || strings.TrimSpace(change.Text) != "") {
		text := chunk.DecodeReplace([]byte(change.Text))
		chunks = chunker.ChunkFile(ctx, path, DetectLanguage(path), text)
	}
	return chunks, ctx.Err()
}
