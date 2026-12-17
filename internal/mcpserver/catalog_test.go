package mcpserver

import (
	"encoding/json"
	"testing"
)

func TestContentBlockMarshalJSONEmitsEmptyText(t *testing.T) {
	t.Parallel()

	emptyText, err := json.Marshal(ContentBlock{Type: "text", Text: ""})
	if err != nil {
		t.Fatalf("Marshal empty text block: %v", err)
	}
	if want := `{"type":"text","text":""}`; string(emptyText) != want {
		t.Fatalf("Marshal(empty text) = %s, want %s", emptyText, want)
	}

	nonEmptyText, err := json.Marshal(ContentBlock{Type: "text", Text: "hello"})
	if err != nil {
		t.Fatalf("Marshal non-empty text block: %v", err)
	}
	if want := `{"type":"text","text":"hello"}`; string(nonEmptyText) != want {
		t.Fatalf("Marshal(text) = %s, want %s", nonEmptyText, want)
	}

	img, err := json.Marshal(ContentBlock{Type: "image", Data: "AQID", MimeType: "image/png"})
	if err != nil {
		t.Fatalf("Marshal image block: %v", err)
	}
	if want := `{"type":"image","data":"AQID","mime_type":"image/png"}`; string(img) != want {
		t.Fatalf("Marshal(image) = %s, want %s", img, want)
	}
}
