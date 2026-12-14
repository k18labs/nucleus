// Package functionworker is linked only into the small nucleus-worker binary.
package functionworker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/k18labs/nucleus/internal/functionabi"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

const (
	InputMemoryOffset uint32 = 1 << 16
	MaxInputBytes     uint32 = 1 << 20
)

// probeModule is a capability-free Core v1 identity function used to verify
// that the embedded runtime works under the installed worker sandbox.
var probeModule = []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 7, 1, 0x60, 2, 0x7f, 0x7f, 1, 0x7e, 3, 2, 1, 0, 5, 3, 1, 0, 1, 7, 16, 2, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0, 3, 'r', 'u', 'n', 0, 0, 10, 14, 1, 12, 0, 0x20, 0, 0xad, 0x42, 0x20, 0x86, 0x20, 1, 0xad, 0x84, 0x0b}

var (
	ErrUnavailable   = errors.New("function worker unavailable")
	ErrCapacity      = errors.New("function worker capacity exhausted")
	ErrInvalidModule = errors.New("invalid function module")
	ErrInvocation    = errors.New("function invocation failed")
)

// Execute runs a capability-free Core WebAssembly v1 module. The ABI accepts
// (i32 input_ptr, i32 input_len) and returns one i64: output_ptr in the high
// 32 bits and output_len in the low 32 bits.
// Linear memory page zero is reserved for module data; input starts at 65536.
func Execute(parent context.Context, artifact, manifestRaw, input []byte) ([]byte, error) {
	if parent == nil || functionabi.ValidateArtifact(artifact) != nil || uint64(len(input)) > uint64(MaxInputBytes) || !json.Valid(input) {
		return nil, ErrInvalidModule
	}
	manifest, err := functionabi.ParseInvocationManifest(manifestRaw)
	if err != nil {
		return nil, ErrInvalidModule
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(manifest.TimeoutMS)*time.Millisecond)
	defer cancel()
	config := wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV1).WithMemoryLimitPages(manifest.MemoryPages).WithCloseOnContextDone(true).WithDebugInfoEnabled(false)
	r := wazero.NewRuntimeWithConfig(ctx, config)
	defer r.Close(context.Background())
	compiled, err := r.CompileModule(ctx, artifact)
	if err != nil {
		return nil, ErrInvalidModule
	}
	defer compiled.Close(context.Background())
	if len(compiled.ImportedFunctions()) != 0 || len(compiled.ImportedMemories()) != 0 {
		return nil, ErrInvalidModule
	}
	module, err := r.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithStartFunctions())
	if err != nil {
		return nil, ErrInvalidModule
	}
	defer module.Close(context.Background())
	mem := module.ExportedMemory("memory")
	fn := module.ExportedFunction(manifest.Entrypoint)
	if mem == nil || fn == nil {
		return nil, ErrInvalidModule
	}
	definition := fn.Definition()
	params, results := definition.ParamTypes(), definition.ResultTypes()
	if len(params) != 2 || params[0] != api.ValueTypeI32 || params[1] != api.ValueTypeI32 || len(results) != 1 || results[0] != api.ValueTypeI64 {
		return nil, ErrInvalidModule
	}
	need := uint64(InputMemoryOffset) + uint64(len(input))
	pages, ok := mem.Grow(0)
	if !ok {
		return nil, ErrInvocation
	}
	if pages > manifest.MemoryPages {
		return nil, ErrInvocation
	}
	currentBytes := uint64(pages) * 65536
	if need > currentBytes {
		extra := (need - currentBytes + 65535) / 65536
		if extra > uint64(manifest.MemoryPages-pages) {
			return nil, ErrInvocation
		}
		if _, ok = mem.Grow(uint32(extra)); !ok {
			return nil, ErrInvocation
		}
	}
	if !mem.Write(InputMemoryOffset, input) {
		return nil, ErrInvocation
	}
	callCtx := ctx
	values, err := fn.Call(callCtx, uint64(InputMemoryOffset), uint64(len(input)))
	if err != nil || len(values) != 1 {
		return nil, ErrInvocation
	}
	outputPtr, outputLen := uint32(values[0]>>32), uint32(values[0])
	if outputLen == 0 || outputLen > manifest.MaxOutput {
		return nil, ErrInvocation
	}
	end := uint64(outputPtr) + uint64(outputLen)
	if end > uint64(mem.Size()) {
		return nil, ErrInvocation
	}
	view, ok := mem.Read(outputPtr, outputLen)
	if !ok {
		return nil, ErrInvocation
	}
	output := append([]byte(nil), view...)
	if !json.Valid(output) {
		return nil, ErrInvocation
	}
	return output, nil
}

// Validate compiles the full module with the pinned wazero Core v1 decoder in
// the restricted worker process and rejects all host imports before any
// instantiation. This is suitable for worker-side validation only; metadata
// creation outside the worker must continue to treat artifacts as untrusted.
func Validate(parent context.Context, artifact, manifestRaw []byte) error {
	if parent == nil || functionabi.ValidateArtifact(artifact) != nil {
		return ErrInvalidModule
	}
	if _, err := functionabi.ParseInvocationManifest(manifestRaw); err != nil {
		return ErrInvalidModule
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(functionabi.MaxTimeoutMS)*time.Millisecond)
	defer cancel()
	config := wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV1).WithMemoryLimitPages(functionabi.MaxMemoryPages).WithCloseOnContextDone(true).WithDebugInfoEnabled(false)
	r := wazero.NewRuntimeWithConfig(ctx, config)
	defer r.Close(context.Background())
	compiled, err := r.CompileModule(ctx, artifact)
	if err != nil {
		return ErrInvalidModule
	}
	defer compiled.Close(context.Background())
	if len(compiled.ImportedFunctions()) != 0 || len(compiled.ImportedMemories()) != 0 {
		return ErrInvalidModule
	}
	return nil
}
