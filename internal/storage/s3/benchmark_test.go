package s3

import (
	"io"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/storage"
)

// BenchmarkRustFSBlobTransfer reports adapter write and full-read throughput
// against the pinned local RustFS fixture. Set the S3_TEST_* variables used by
// the integration tests and run with -benchmem for allocation measurements.
func BenchmarkRustFSBlobTransfer(b *testing.B) {
	a, _ := newRustFSFixture(b)
	for _, size := range []int64{1 << 20, 64 << 20} {
		b.Run(sizeLabel(size)+"/stage_commit", func(b *testing.B) {
			b.SetBytes(size)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				key := storage.BlobKey{ProjectID: "benchmark", ID: uuid.NewString()}
				staged, err := a.Stage(b.Context(), key, &generatedStageSource{remaining: size}, size)
				if err != nil {
					b.Fatal("RustFS stage failed")
				}
				if err := a.Commit(b.Context(), staged, key); err != nil {
					b.Fatal("RustFS commit failed")
				}
				b.StopTimer()
				if err := a.Remove(b.Context(), key); err != nil {
					b.Fatal("RustFS cleanup failed")
				}
				b.StartTimer()
			}
		})
		b.Run(sizeLabel(size)+"/download", func(b *testing.B) {
			key := storage.BlobKey{ProjectID: "benchmark", ID: uuid.NewString()}
			staged, err := a.Stage(b.Context(), key, &generatedStageSource{remaining: size}, size)
			if err != nil {
				b.Fatal("RustFS download fixture stage failed")
			}
			if err := a.Commit(b.Context(), staged, key); err != nil {
				b.Fatal("RustFS download fixture commit failed")
			}
			defer func() {
				if err := a.Remove(b.Context(), key); err != nil {
					b.Error("RustFS download fixture cleanup failed")
				}
			}()
			b.SetBytes(size)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				body, err := a.Open(b.Context(), key)
				if err != nil {
					b.Fatal("RustFS open failed")
				}
				if _, err := io.Copy(io.Discard, body); err != nil {
					_ = body.Close()
					b.Fatal("RustFS read failed")
				}
				if err := body.Close(); err != nil {
					b.Fatal("RustFS response close failed")
				}
			}
		})
	}
}

func sizeLabel(size int64) string {
	if size%(1<<20) == 0 {
		return strconv.FormatInt(size/(1<<20), 10) + "MiB"
	}
	return "custom"
}
