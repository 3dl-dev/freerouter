package bedrock

// translate_image_test.go covers the OpenAI→Converse MULTIMODAL image mapping (parity epic #4):
// an OpenAI `image_url` content part carrying a data: URI must map to a Bedrock Converse image
// block with the decoded bytes + format; a remote http(s) image and a malformed data URI are
// rejected (Converse has no remote-image support). These exercise the real, unexported
// translation functions directly (white-box, no AWS network).

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// mustJSON marshals v to a json.RawMessage or fails the test.
func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestContentToBlocks_ImageDataURI(t *testing.T) {
	png := []byte{0x89, 0x50, 0x4e, 0x47} // \x89PNG
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	content := adapter.Message{Content: mustJSON(t, []map[string]any{
		{"type": "text", "text": "describe this"},
		{"type": "image_url", "image_url": map[string]any{"url": uri}},
	})}.Content

	blocks, err := contentToBlocks(content)
	if err != nil {
		t.Fatalf("contentToBlocks: %v", err)
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want 2 (text + image)", len(blocks))
	}
	if _, ok := blocks[0].(*brtypes.ContentBlockMemberText); !ok {
		t.Fatalf("block[0] = %T, want text", blocks[0])
	}
	img, ok := blocks[1].(*brtypes.ContentBlockMemberImage)
	if !ok {
		t.Fatalf("block[1] = %T, want image", blocks[1])
	}
	if img.Value.Format != brtypes.ImageFormatPng {
		t.Fatalf("image format = %q, want png", img.Value.Format)
	}
	src, ok := img.Value.Source.(*brtypes.ImageSourceMemberBytes)
	if !ok {
		t.Fatalf("image source = %T, want bytes", img.Value.Source)
	}
	if string(src.Value) != string(png) {
		t.Fatalf("image bytes not preserved: got %v, want %v", src.Value, png)
	}
}

func TestContentToBlocks_RemoteImageRejected(t *testing.T) {
	content := adapter.Message{Content: mustJSON(t, []map[string]any{
		{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/cat.png"}},
	})}.Content
	if _, err := contentToBlocks(content); err == nil {
		t.Fatal("remote http(s) image_url was accepted; Converse has no remote-image support")
	}
}

func TestContentToBlocks_MalformedDataURIRejected(t *testing.T) {
	content := adapter.Message{Content: mustJSON(t, []map[string]any{
		{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64"}}, // no comma
	})}.Content
	if _, err := contentToBlocks(content); err == nil {
		t.Fatal("malformed data URI (no comma) was accepted")
	}
}
