package functionworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/functionabi"
)

func TestExecuteCapabilityFreeEchoABI(t *testing.T) {
	input := []byte(`{"message":"hello"}`)
	if functionabi.ValidateArtifact(echoModule) != nil {
		t.Fatal("bad test artifact")
	}
	if _, err := functionabi.ParseInvocationManifest(invocationManifest(512, 1000)); err != nil {
		t.Fatalf("bad invocation manifest: %v", err)
	}
	out, err := Execute(context.Background(), echoModule, invocationManifest(512, 1000), input)
	if err != nil || string(out) != string(input) {
		t.Fatalf("Execute() = %q, %v", out, err)
	}
}

func TestExecuteRejectsMalformedAndImportedModule(t *testing.T) {
	for _, artifact := range [][]byte{nil, []byte("not wasm"), importedModule, importedMemoryModule} {
		if _, err := Execute(context.Background(), artifact, invocationManifest(512, 1000), []byte(`{}`)); err == nil {
			t.Errorf("Execute(%d bytes) unexpectedly succeeded", len(artifact))
		}
	}
}

func TestValidateCompilesCoreModuleAndRejectsImports(t *testing.T) {
	manifest := invocationManifest(512, 1000)
	if err := Validate(context.Background(), echoModule, manifest); err != nil {
		t.Fatalf("Validate(valid module) = %v", err)
	}
	for name, artifact := range map[string][]byte{
		"truncated section": append(append([]byte(nil), echoModule...), 1, 0x80),
		"host import":       importedModule,
		"imported memory":   importedMemoryModule,
	} {
		t.Run(name, func(t *testing.T) {
			if err := Validate(context.Background(), artifact, manifest); !errors.Is(err, ErrInvalidModule) {
				t.Fatalf("Validate(%s) = %v, want invalid module", name, err)
			}
		})
	}
}

func TestExecuteContainsGuestOutOfBoundsTrap(t *testing.T) {
	if _, err := Execute(context.Background(), outOfBoundsModule, invocationManifest(512, 1000), []byte(`{}`)); !errors.Is(err, ErrInvocation) {
		t.Fatalf("out-of-bounds guest load error = %v, want bounded invocation failure", err)
	}
}

func TestExecuteEnforcesManifestMemoryAndOutputLimits(t *testing.T) {
	if _, err := Execute(context.Background(), echoModule, invocationManifestPages(1, 512, 1000), []byte(`{}`)); !errors.Is(err, ErrInvalidModule) {
		t.Fatalf("one-page invocation manifest error = %v", err)
	}
	if _, err := Execute(context.Background(), echoModule, invocationManifestPages(2, 4, 1000), []byte(`{"message":"too long"}`)); !errors.Is(err, ErrInvocation) {
		t.Fatalf("output above manifest limit error = %v", err)
	}
}

func TestExecuteRejectsInitialMemoryAboveManifestCap(t *testing.T) {
	// A guest with a three-page initial memory exceeds the two-page invocation
	// cap. Reject it before writing input or invoking guest code.
	module := memorySizeModule(3)
	if functionabi.ValidateArtifact(module) != nil {
		t.Fatal("bad memory-limit test artifact")
	}
	if _, err := Execute(context.Background(), module, invocationManifestPages(2, 16, 1000), []byte(`{}`)); !errors.Is(err, ErrInvalidModule) {
		t.Fatalf("initial memory above manifest cap error = %v", err)
	}
}

func TestExecuteEnforcesGuestMemoryGrowthCap(t *testing.T) {
	// Host input setup grows the initial one-page guest to two pages. The guest
	// then grows to the three-page manifest ceiling and confirms the next grow
	// fails by returning JSON true.
	out, err := Execute(context.Background(), memoryGrowthBoundaryModule(), invocationManifestPages(3, 16, 1000), []byte(`{}`))
	if err != nil || string(out) != `true` {
		t.Fatalf("guest growth at manifest ceiling = %q, %v; want true", out, err)
	}
}

func TestExecuteStopsInfiniteWASMAtDeadline(t *testing.T) {
	start := time.Now()
	if _, err := Execute(context.Background(), loopModule, invocationManifest(512, 20), []byte(`{}`)); !errors.Is(err, ErrInvocation) {
		t.Fatalf("Execute(loop) = %v, want bounded invocation error", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("loop cancellation took %s", time.Since(start))
	}
}

func TestExecuteStopsInfiniteWASMStartFunctionAtDeadline(t *testing.T) {
	start := time.Now()
	if _, err := Execute(context.Background(), startLoopModule, invocationManifest(512, 20), []byte(`{}`)); !errors.Is(err, ErrInvalidModule) {
		t.Fatalf("Execute(module with looping start function) = %v, want bounded instantiation failure", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("start function cancellation took %s", time.Since(start))
	}
}

func invocationManifest(output, timeout int) []byte {
	return invocationManifestPages(2, output, timeout)
}
func invocationManifestPages(pages, output, timeout int) []byte {
	return []byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":` + itoa(pages) + `,"timeout_ms":` + itoa(timeout) + `,"max_output_bytes":` + itoa(output) + `,"max_host_calls":0}`)
}
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// Minimal Core v1 module: exported memory and run(i32,i32)->i64, which packs
// output_ptr in the high 32 bits and output_len in the low 32 bits.
var echoModule = probeModule

// Imports a host function and must be rejected before instantiation.
var importedModule = []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0, 2, 12, 1, 3, 'e', 'n', 'v', 4, 'h', 'o', 's', 't', 0, 0}

// Imports a memory without importing functions; the worker must still reject
// the artifact before instantiation because all guest memory is host-owned.
var importedMemoryModule = []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0,
	1, 4, 1, 0x60, 0, 0,
	2, 13, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0, 2}

// Infinite loop in a function with the ABI signature.
var loopModule = []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 7, 1, 0x60, 2, 0x7f, 0x7f, 1, 0x7e, 3, 2, 1, 0, 5, 3, 1, 0, 1, 7, 16, 2, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0, 3, 'r', 'u', 'n', 0, 0, 10, 10, 1, 8, 0, 0x03, 0x40, 0x0c, 0, 0x0b, 0x00, 0x0b}

// A module start section invoking an infinite loop. Start functions execute
// during instantiation even when the host disables conventional _start names.
var startLoopModule = []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0,
	1, 7, 1, 0x60, 2, 0x7f, 0x7f, 1, 0x7e,
	3, 2, 1, 0,
	5, 3, 1, 0, 1,
	7, 16, 2, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0, 3, 'r', 'u', 'n', 0, 0,
	8, 1, 1,
	10, 10, 1, 8, 0, 0x03, 0x40, 0x0c, 0, 0x0b, 0x00, 0x0b}

// Valid Core v1 ABI module that attempts an i32 load at byte 131072, exactly
// past its two initial pages.
var outOfBoundsModule = []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0,
	1, 7, 1, 0x60, 2, 0x7f, 0x7f, 1, 0x7e,
	3, 2, 1, 0,
	5, 3, 1, 0, 2,
	7, 16, 2, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0, 3, 'r', 'u', 'n', 0, 0,
	10, 14, 1, 12, 0, 0x41, 0x80, 0x80, 0x08, 0x28, 2, 0, 0x1a, 0x42, 0, 0x0b}

// memorySizeModule builds a valid ABI module with the requested minimum memory.
func memorySizeModule(minimum uint32) []byte {
	typeSection := []byte{1, 0x60, 2, 0x7f, 0x7f, 1, 0x7e}
	functionSection := []byte{1, 0}
	memorySection := []byte{1, 0}
	memorySection = append(memorySection, wasmULEB(minimum)...)
	exportSection := []byte{2, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0, 3, 'r', 'u', 'n', 0, 0}
	code := []byte{0, 0x20, 0, 0xad, 0x42, 0x20, 0x86, 0x20, 1, 0xad, 0x84, 0x0b}
	codeSection := append([]byte{1}, wasmULEB(uint32(len(code)))...)
	codeSection = append(codeSection, code...)
	module := []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}
	module = appendWasmSection(module, 1, typeSection)
	module = appendWasmSection(module, 3, functionSection)
	module = appendWasmSection(module, 5, memorySection)
	module = appendWasmSection(module, 7, exportSection)
	return appendWasmSection(module, 10, codeSection)
}

func memoryGrowthBoundaryModule() []byte {
	typeSection := []byte{1, 0x60, 2, 0x7f, 0x7f, 1, 0x7e}
	functionSection := []byte{1, 0}
	memorySection := []byte{1, 0, 1} // initial one page, no module maximum
	exportSection := []byte{2, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0, 3, 'r', 'u', 'n', 0, 0}
	code := []byte{0, 0x41, 1, 0x40, 0, 0x1a, 0x41, 1, 0x40, 0, 0x41, 0x7f, 0x46, 0x04, 0x7e,
		0x42, 0x84, 0x80, 0x80, 0x80, 0x80, 0x01,
		0x05, 0x42, 0x85, 0x80, 0x80, 0x80, 0x80, 0x02, 0x0b, 0x0b}
	codeSection := append([]byte{1}, wasmULEB(uint32(len(code)))...)
	codeSection = append(codeSection, code...)
	dataSegment := func(offset byte, value string) []byte {
		out := []byte{0, 0x41, offset, 0x0b}
		out = append(out, wasmULEB(uint32(len(value)))...)
		return append(out, []byte(value)...)
	}
	data := []byte{2}
	data = append(data, dataSegment(8, "true")...)
	data = append(data, dataSegment(16, "false")...)
	module := []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}
	module = appendWasmSection(module, 1, typeSection)
	module = appendWasmSection(module, 3, functionSection)
	module = appendWasmSection(module, 5, memorySection)
	module = appendWasmSection(module, 7, exportSection)
	module = appendWasmSection(module, 10, codeSection)
	return appendWasmSection(module, 11, data)
}

func appendWasmSection(module []byte, id byte, payload []byte) []byte {
	module = append(module, id)
	module = append(module, wasmULEB(uint32(len(payload)))...)
	return append(module, payload...)
}

func wasmULEB(n uint32) []byte {
	var out []byte
	for n >= 0x80 {
		out = append(out, byte(n)|0x80)
		n >>= 7
	}
	return append(out, byte(n))
}
