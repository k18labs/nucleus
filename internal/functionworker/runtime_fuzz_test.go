package functionworker

import (
	"context"
	"testing"
	"time"
)

// FuzzUntrustedModule exercises full Core v1 compilation, import rejection,
// instantiation, ABI calls, trap handling, and output-range checks with
// bounded artifacts, memory and execution time.
func FuzzUntrustedModule(f *testing.F) {
	f.Add(echoModule)
	f.Add(importedModule)
	f.Add([]byte("not wasm"))
	f.Fuzz(func(t *testing.T, artifact []byte) {
		if len(artifact) > 700<<10 {
			t.Skip()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = Validate(ctx, artifact, invocationManifestPages(2, 64, 25))
		_, _ = Execute(ctx, artifact, invocationManifestPages(2, 64, 25), []byte(`{}`))
	})
}
