//go:build js && wasm

package web

import (
	"errors"
	"syscall/js"
	"testing"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

func TestChunkLoadErrorClassification(t *testing.T) {
	jsMismatch := js.Global().Get("Object").New()
	jsMismatch.Set("name", "ChunkVersionMismatchError")
	jsMismatch.Set("chunk", "editor")
	jsMismatch.Set("expected", "chunk-editor.v1.wasm")
	jsMismatch.Set("latest", "chunk-editor.v2.wasm")
	jsMismatch.Set("status", 404)
	jsMismatch.Set("message", `nsgo: chunk "editor" no longer matches the deployed release; reload required`)

	err := chunkLoadError("editor", []js.Value{jsMismatch})
	if !errors.Is(err, core.ErrChunkVersionMismatch) {
		t.Fatalf("chunkLoadError(mismatch) = %v, want ErrChunkVersionMismatch", err)
	}
	mismatch, ok := errors.AsType[*driver.ChunkVersionMismatchError](err)
	if !ok {
		t.Fatalf("chunkLoadError(mismatch) type = %T, want *driver.ChunkVersionMismatchError", err)
	}
	if mismatch.Chunk != "editor" || mismatch.Expected != "chunk-editor.v1.wasm" || mismatch.Latest != "chunk-editor.v2.wasm" || mismatch.Status != 404 {
		t.Fatalf("mismatch = %+v", mismatch)
	}

	jsOther := js.Global().Get("Error").New("network offline")
	otherErr := chunkLoadError("editor", []js.Value{jsOther})
	if errors.Is(otherErr, core.ErrChunkVersionMismatch) {
		t.Fatalf("regular JS error unexpectedly matched ErrChunkVersionMismatch: %v", otherErr)
	}
	if otherErr.Error() != "network offline" {
		t.Fatalf("otherErr = %q, want %q", otherErr.Error(), "network offline")
	}
}
