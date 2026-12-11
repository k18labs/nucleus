package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
)

const (
	sampleCount = 20
	blockSize   = 64 * 1024
)

type repeatReader struct {
	remaining int64
	block     []byte
}

func newRepeatReader(size int64) *repeatReader {
	block := make([]byte, blockSize)
	for i := range block {
		block[i] = byte((i*31 + 17) % 251)
	}
	return &repeatReader{remaining: size, block: block}
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), r.remaining)
	for written := 0; written < int(n); {
		part := min(int(n)-written, len(r.block))
		copy(p[written:written+part], r.block[:part])
		written += part
	}
	r.remaining -= n
	return int(n), nil
}

type result struct {
	PayloadBytes int64   `json:"payload_bytes"`
	Samples      int     `json:"samples"`
	P50MS        float64 `json:"p50_ms"`
	P95MS        float64 `json:"p95_ms"`
	P99MS        float64 `json:"p99_ms"`
	AverageMiBPS float64 `json:"average_mib_per_second"`
	Errors       int     `json:"errors"`
	HeapPeak     uint64  `json:"observed_go_heap_inuse_bytes_proxy"`
}

type report struct {
	Operation string `json:"operation"`
	result
}

func main() {
	ctx := context.Background()
	base, err := os.MkdirTemp("", "nucleus-storage-bench-")
	check(err)
	defer os.RemoveAll(base)
	root := filepath.Join(base, "objects")
	store, err := local.New(root)
	check(err)
	defer func() { check(store.Close()) }()

	for _, size := range []int64{1 << 20, 64 << 20} {
		for _, operation := range []string{"upload", "download"} {
			out := run(ctx, store, size, operation)
			encoded, err := json.Marshal(report{Operation: operation, result: out})
			check(err)
			fmt.Println(string(encoded))
		}
	}
}

func run(ctx context.Context, store *local.Adapter, size int64, operation string) result {
	latencies := make([]time.Duration, 0, sampleCount)
	var total time.Duration
	var heapPeak uint64
	for i := 0; i < sampleCount+2; i++ { // two warm-up operations per size and path
		key := storage.BlobKey{ProjectID: "benchmark", ID: uuid.NewString()}
		started := time.Now()
		staged, err := store.Stage(ctx, key, newRepeatReader(size), size)
		check(err)
		check(store.Commit(ctx, staged, key))
		if staged.Size() != size {
			check(fmt.Errorf("staged %d bytes, want %d", staged.Size(), size))
		}
		uploadElapsed := time.Since(started)
		if operation == "download" {
			started = time.Now()
			file, err := store.Open(ctx, key)
			check(err)
			digest := sha256.New()
			n, readErr := io.Copy(digest, file)
			closeErr := file.Close()
			check(errors.Join(readErr, closeErr))
			if n != size || !equalDigest(digest, staged.Digest()) {
				check(fmt.Errorf("download integrity mismatch: bytes=%d want=%d", n, size))
			}
			elapsed := time.Since(started)
			if i >= 2 {
				latencies = append(latencies, elapsed)
				total += elapsed
			}
		} else if i >= 2 {
			latencies = append(latencies, uploadElapsed)
			total += uploadElapsed
		}
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		heapPeak = max(heapPeak, mem.HeapInuse)
		check(store.Remove(ctx, key))
	}
	if len(latencies) != sampleCount {
		check(fmt.Errorf("collected %d latency samples", len(latencies)))
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	return result{
		PayloadBytes: size,
		Samples:      len(latencies),
		P50MS:        percentile(latencies, .50).Seconds() * 1000,
		P95MS:        percentile(latencies, .95).Seconds() * 1000,
		P99MS:        percentile(latencies, .99).Seconds() * 1000,
		AverageMiBPS: float64(size*int64(len(latencies))) / total.Seconds() / (1 << 20),
		HeapPeak:     heapPeak,
	}
}

func percentile(values []time.Duration, p float64) time.Duration {
	index := int(math.Ceil(float64(len(values))*p)) - 1
	return values[max(0, min(index, len(values)-1))]
}

func equalDigest(h hash.Hash, expected [32]byte) bool {
	return string(h.Sum(nil)) == string(expected[:])
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
