package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"testing"

	"github.com/yasyf/cc-context/internal/semsearch/index"
)

type matchAnswerTexts map[string]string

func (s matchAnswerTexts) Text(_ context.Context, id string) (string, error) { return s[id], nil }

type matchAnswerEmbedder struct{}

func (matchAnswerEmbedder) Dims() int { return 2 }

func (matchAnswerEmbedder) Encode(_ context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, 0}
	}
	return vectors, nil
}

func TestMatchAnswersExcludesAfterChunkTopK(t *testing.T) {
	source := matchAnswerTexts{}
	corpus := index.OwnedAnswerCorpus{Binding: "binding", Generation: "generation", Source: source}
	for _, id := range []string{"aaaaaaa", "bbbbbbb", "ccccccc"} {
		text := "# Identical title\n\nalpha beta"
		source[id] = text
		digest := sha256.Sum256([]byte(text))
		corpus.Documents = append(corpus.Documents, index.OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: hex.EncodeToString(digest[:])})
	}
	root := t.TempDir()
	got, err := MatchAnswers(t.Context(), matchAnswerEmbedder{}, corpus, root, "alpha", []string{"aaaaaaa"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bbbbbbb"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("postfilter got=%v want=%v", got, want)
	}
	got, err = MatchAnswers(t.Context(), matchAnswerEmbedder{}, corpus, root, "alpha", []string{" AAAAAAA ", "aaaaaaa-extra", "aaaaaaa1"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"aaaaaaa", "bbbbbbb"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("literal excludes got=%v want=%v", got, want)
	}
}

func TestMatchAnswersNonPositiveKUsesExistingDefault(t *testing.T) {
	source := matchAnswerTexts{}
	corpus := index.OwnedAnswerCorpus{Binding: "default-k", Generation: "generation", Source: source}
	for _, id := range []string{"aaaaaaa", "bbbbbbb", "ccccccc", "ddddddd", "eeeeeee", "fffffff"} {
		text := "# Identical title\n\nalpha beta\n"
		source[id] = text
		digest := sha256.Sum256([]byte(text))
		corpus.Documents = append(corpus.Documents, index.OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: hex.EncodeToString(digest[:])})
	}
	root := t.TempDir()
	want, err := MatchAnswers(t.Context(), matchAnswerEmbedder{}, corpus, root, "alpha", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 5 {
		t.Fatalf("default top-k got=%v", want)
	}
	for _, k := range []int{0, -1} {
		got, err := MatchAnswers(t.Context(), matchAnswerEmbedder{}, corpus, root, "alpha", nil, k)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("k=%d got=%v want=%v error=%v", k, got, want, err)
		}
	}
}

type failOnEncodeEmbedder struct{}

func (failOnEncodeEmbedder) Dims() int { return 2 }

func (failOnEncodeEmbedder) Encode(context.Context, []string) ([][]float32, error) {
	panic("Encode called when no published generation exists")
}

func TestMatchAnswersPublished(t *testing.T) {
	source := matchAnswerTexts{}
	corpus := index.OwnedAnswerCorpus{Binding: "published-only", Generation: "gen-1", Source: source}
	for _, id := range []string{"aaaaaaa", "bbbbbbb"} {
		text := "# Title\n\nalpha beta"
		source[id] = text
		digest := sha256.Sum256([]byte(text))
		corpus.Documents = append(corpus.Documents, index.OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: hex.EncodeToString(digest[:])})
	}
	root := t.TempDir()

	got, err := MatchAnswersPublished(t.Context(), failOnEncodeEmbedder{}, corpus, root, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("cold MatchAnswersPublished = (%v, %v), want (nil, nil)", got, err)
	}

	if err := BuildOwnedAnswers(t.Context(), matchAnswerEmbedder{}, corpus, root); err != nil {
		t.Fatal(err)
	}

	got, err = MatchAnswersPublished(t.Context(), matchAnswerEmbedder{}, corpus, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"aaaaaaa", "bbbbbbb"}) {
		t.Fatalf("warm MatchAnswersPublished = (%v, %v), want [aaaaaaa bbbbbbb]", got, err)
	}

	addedText := "# Added\n\nalpha beta"
	source["ccccccc"] = addedText
	addedDigest := sha256.Sum256([]byte(addedText))
	staleAfterAdd := index.OwnedAnswerCorpus{
		Binding:    corpus.Binding,
		Generation: "gen-2",
		Documents:  append(append([]index.OwnedAnswerDocument(nil), corpus.Documents...), index.OwnedAnswerDocument{ID: "ccccccc", Path: "ccccccc.md", TextDigest: hex.EncodeToString(addedDigest[:])}),
		Source:     source,
	}
	got, err = MatchAnswersPublished(t.Context(), matchAnswerEmbedder{}, staleAfterAdd, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"aaaaaaa", "bbbbbbb"}) {
		t.Fatalf("after-add MatchAnswersPublished = (%v, %v), want [aaaaaaa bbbbbbb]", got, err)
	}

	staleAfterDelete := index.OwnedAnswerCorpus{
		Binding:    corpus.Binding,
		Generation: "gen-3",
		Documents:  []index.OwnedAnswerDocument{corpus.Documents[1]},
		Source:     source,
	}
	got, err = MatchAnswersPublished(t.Context(), matchAnswerEmbedder{}, staleAfterDelete, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"bbbbbbb"}) {
		t.Fatalf("after-delete MatchAnswersPublished = (%v, %v), want [bbbbbbb]", got, err)
	}

	movedBinding := index.OwnedAnswerCorpus{
		Binding:    "published-only-next",
		Generation: "gen-1",
		Documents:  []index.OwnedAnswerDocument{corpus.Documents[1]},
		Source:     source,
	}
	got, err = MatchAnswersPublished(t.Context(), matchAnswerEmbedder{}, movedBinding, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"bbbbbbb"}) {
		t.Fatalf("moved-binding MatchAnswersPublished = (%v, %v), want [bbbbbbb]", got, err)
	}

	otherFilter := index.OwnedAnswerCorpus{
		Binding:    "published-only-next",
		Filter:     `{"labels":["scope:other"]}`,
		Generation: "gen-4",
		Documents:  corpus.Documents,
		Source:     source,
	}
	got, err = MatchAnswersPublished(t.Context(), failOnEncodeEmbedder{}, otherFilter, root, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("other-filter MatchAnswersPublished = (%v, %v), want (nil, nil)", got, err)
	}
}
