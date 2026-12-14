package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/queues"
	"github.com/k18labs/nucleus/internal/storage"
)

func TestRenderHTTPUsesBoundedLabelsAndCumulativeHistograms(t *testing.T) {
	metrics := New()
	metrics.ObserveHTTP("GET", 200, 7*time.Millisecond)
	metrics.ObserveHTTP("DELETE /v1/projects/private/records/secret", 500, 2*time.Second)
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, want := range []string{
		`method="GET",status="2xx"} 1`,
		`method="OTHER",status="5xx"} 1`,
		`method="GET",status="2xx",le="0.010"} 1`,
		`method="GET",status="2xx",le="+Inf"} 1`,
		"# TYPE nucleus_http_request_duration_seconds histogram",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "private") || strings.Contains(text, "secret") || strings.Count(text, "# TYPE nucleus_http_request_duration_seconds ") != 1 {
		t.Fatalf("metrics output leaks cardinality or repeats type declaration:\n%s", text)
	}
}

func TestAllHistogramBucketsAreCumulativeAndBoundedByCount(t *testing.T) {
	metrics := New()
	metrics.ObserveHTTP("GET", 200, 7*time.Millisecond)
	metrics.ObserveHTTP("GET", 500, 2*time.Second)
	metrics.ObserveTransaction(2*time.Millisecond, true)
	metrics.ObserveTransaction(2*time.Second, false)
	metrics.ObserveGRPC("/nucleus.v1.AuthService/GetMe", "OK", 2*time.Millisecond)
	metrics.ObserveGRPC("/nucleus.v1.AuthService/GetMe", "OK", 2*time.Second)
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	for _, family := range []string{
		"nucleus_http_request_duration_seconds_bucket",
		"nucleus_db_transaction_duration_seconds_bucket",
		"nucleus_grpc_request_duration_seconds_bucket",
	} {
		previous := make(map[string]uint64)
		infinityCounts := make(map[string]uint64)
		for _, line := range strings.Split(output.String(), "\n") {
			if !strings.HasPrefix(line, family+"{") {
				continue
			}
			labels := line[strings.IndexByte(line, '{')+1 : strings.IndexByte(line, '}')]
			valueText := line[strings.LastIndexByte(line, ' ')+1:]
			var value uint64
			if _, err := fmt.Sscan(valueText, &value); err != nil {
				t.Fatalf("parse bucket %q: %v", line, err)
			}
			if value < previous[labels] {
				t.Fatalf("non-cumulative bucket in %s: previous=%d line=%q", family, previous[labels], line)
			}
			previous[labels] = value
			if strings.Contains(labels, `le="+Inf"`) {
				series := strings.Split(labels, ",le=")[0]
				infinityCounts[series] = value
			}
		}
		if len(infinityCounts) == 0 {
			t.Fatalf("family %s has no buckets", family)
		}
		for labels, count := range infinityCounts {
			want := uint64(2)
			if family == "nucleus_http_request_duration_seconds_bucket" {
				want = 1
			}
			if count != want {
				t.Fatalf("family %s labels %q ended at %d; want %d", family, labels, count, want)
			}
		}
	}
}

func TestHTTPStatusClassesAggregateIntoOneSeries(t *testing.T) {
	metrics := New()
	metrics.ObserveHTTP("POST", 201, time.Millisecond)
	metrics.ObserveHTTP("POST", 204, 2*time.Millisecond)
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(output.String(), `nucleus_http_requests_total{method="POST",status="2xx"} 2`); got != 1 {
		t.Fatalf("2xx aggregation sample count = %d; output:\n%s", got, output.String())
	}
	if strings.Contains(output.String(), `status="201"`) || strings.Contains(output.String(), `status="204"`) {
		t.Fatal("individual HTTP status values unexpectedly appear as labels")
	}
}

func TestRenderHTTPNilCollectorReturnsError(t *testing.T) {
	var metrics *Metrics
	if err := metrics.RenderHTTP(&strings.Builder{}); err == nil {
		t.Fatal("expected nil metrics collector error")
	}
}

type observingWriter struct {
	metrics *Metrics
	wrote   bool
}

func (w *observingWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		w.metrics.ObserveHTTP("POST", 201, time.Millisecond)
	}
	return io.Discard.Write(p)
}

func TestRenderHTTPDoesNotHoldCollectorLockWhileWriting(t *testing.T) {
	metrics := New()
	metrics.ObserveHTTP("GET", 200, time.Millisecond)
	done := make(chan error, 1)
	go func() { done <- metrics.RenderHTTP(&observingWriter{metrics: metrics}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("render deadlocked while writer recorded a metric")
	}
}

type queueStatsStub struct {
	stats queues.QueueStats
	err   error
}

type storageStatsErrorStub struct{ err error }

func (s storageStatsErrorStub) StorageStats(context.Context, time.Time) (storage.QuotaStats, error) {
	return storage.QuotaStats{}, s.err
}

func (s queueStatsStub) QueueStats(context.Context, time.Time) (queues.QueueStats, error) {
	return s.stats, s.err
}

func TestRenderHTTPIncludesAggregateQueueMetrics(t *testing.T) {
	metrics := New()
	metrics.SetQueueSource(queueStatsStub{stats: queues.QueueStats{Pending: 3, Leased: 2, OldestPending: 1500 * time.Millisecond}})
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"nucleus_queue_pending_jobs 3", "nucleus_queue_leased_jobs 2", "nucleus_queue_oldest_pending_age_seconds 1.500000000"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("metrics output missing %q:\n%s", want, output.String())
		}
	}
}

func TestRenderHTTPIncludesAllConfiguredRuntimeSources(t *testing.T) {
	metrics := New()
	metrics.SetQueueSource(queueStatsStub{stats: queues.QueueStats{Pending: 3, Leased: 2}})
	metrics.SetStorageSource(storageStatsStub{stats: storage.QuotaStats{CommittedBytes: 10, ReservedBytes: 4, QuotaBytes: 100}})
	metrics.SetWorkerSource(workerStatsStub{stats: queues.WorkerStats{Active: 2, Limit: 4, Running: true}})
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"nucleus_queue_pending_jobs 3",
		"nucleus_storage_committed_bytes 10",
		"nucleus_worker_active 2",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("metrics output missing %q:\n%s", want, output.String())
		}
	}
}

func TestRenderHTTPDoesNotWritePartialOutputWhenRuntimeSourceFails(t *testing.T) {
	for _, source := range []string{"queue", "storage"} {
		t.Run(source, func(t *testing.T) {
			metrics := New()
			if source == "queue" {
				metrics.SetQueueSource(queueStatsStub{err: errors.New("queue database unavailable")})
			} else {
				metrics.SetStorageSource(storageStatsErrorStub{err: errors.New("storage database unavailable")})
			}
			var output strings.Builder
			if err := metrics.RenderHTTP(&output); err == nil {
				t.Fatal("RenderHTTP succeeded despite runtime source failure")
			}
			if output.Len() != 0 {
				t.Fatalf("RenderHTTP wrote partial exposition before failing: %q", output.String())
			}
		})
	}
}

func TestObserveTransactionRendersAggregateOutcomeAndLatency(t *testing.T) {
	metrics := New()
	metrics.ObserveTransaction(2*time.Millisecond, true)
	metrics.ObserveTransaction(20*time.Millisecond, false)
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, want := range []string{
		`nucleus_db_transactions_total{outcome="committed"} 1`,
		`nucleus_db_transactions_total{outcome="rolled_back"} 1`,
		`nucleus_db_transaction_duration_seconds_count 2`,
		`nucleus_db_transaction_duration_seconds_bucket{le="0.025"} 2`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics output missing %q:\n%s", want, text)
		}
	}
}

type storageStatsStub struct{ stats storage.QuotaStats }

func (s storageStatsStub) StorageStats(context.Context, time.Time) (storage.QuotaStats, error) {
	return s.stats, nil
}

func TestRenderHTTPIncludesAggregateStorageQuotaMetrics(t *testing.T) {
	metrics := New()
	metrics.SetStorageSource(storageStatsStub{stats: storage.QuotaStats{CommittedBytes: 10, ReservedBytes: 4, QuotaBytes: 100}})
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"nucleus_storage_committed_bytes 10", "nucleus_storage_reserved_bytes 4", "nucleus_storage_quota_bytes 100"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("metrics output missing %q:\n%s", want, output.String())
		}
	}
}

type workerStatsStub struct{ stats queues.WorkerStats }

func (s workerStatsStub) WorkerStats() queues.WorkerStats { return s.stats }

func TestRenderHTTPIncludesWorkerCapacityMetrics(t *testing.T) {
	metrics := New()
	metrics.SetWorkerSource(workerStatsStub{stats: queues.WorkerStats{Active: 2, Limit: 4, Running: true}})
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"nucleus_worker_active 2", "nucleus_worker_capacity 4", "nucleus_worker_running 1"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("metrics output missing %q:\n%s", want, output.String())
		}
	}
}

func TestObserveGRPCNormalizesInvalidMethodAndCode(t *testing.T) {
	metrics := New()
	metrics.ObserveGRPC(`/service/method?project=secret`, "attacker-controlled-status", time.Millisecond)
	var output strings.Builder
	if err := metrics.RenderHTTP(&output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `method="unknown",code="Unknown"`) || strings.Contains(output.String(), "secret") || strings.Contains(output.String(), "attacker-controlled-status") {
		t.Fatalf("unbounded RPC labels in exposition:\n%s", output.String())
	}
}

func TestMetricsCardinalityIsBoundedForArbitraryInputs(t *testing.T) {
	metrics := New()
	for i := 0; i < 10000; i++ {
		metrics.ObserveHTTP("GET", 100+i%500, time.Millisecond)
		metrics.ObserveGRPC("/attacker.Service/Method"+strconv.Itoa(i), "OK", time.Millisecond)
	}
	if got := len(metrics.requests); got != 5 {
		t.Fatalf("HTTP metric key count = %d, want one key for each status class", got)
	}
	if got := len(metrics.rpcs); got != 1 {
		t.Fatalf("gRPC metric key count = %d, want one coalesced unknown method", got)
	}
	if normalizeRPCMethod("/nucleus.v1.AuthService/GetMe") == "unknown" {
		t.Fatal("registered RPC method was coalesced")
	}
}

func TestRPCMetricAllowlistCoversProtoContract(t *testing.T) {
	proto, err := os.ReadFile("../../api/proto/nucleus/v1/database.proto")
	if err != nil {
		t.Fatal(err)
	}
	services := regexp.MustCompile(`(?s)service\s+([A-Za-z][A-Za-z0-9_]*)\s*\{(.*?)\}`).FindAllSubmatch(proto, -1)
	if len(services) == 0 {
		t.Fatal("no services found in database.proto")
	}
	rpc := regexp.MustCompile(`rpc\s+([A-Za-z][A-Za-z0-9_]*)\s*\(`)
	contractMethods := make(map[string]struct{})
	for _, service := range services {
		serviceName := string(service[1])
		for _, method := range rpc.FindAllSubmatch(service[2], -1) {
			fullMethod := "/nucleus.v1/" + serviceName + "/" + string(method[1])
			fullMethod = strings.Replace(fullMethod, "/nucleus.v1/", "/nucleus.v1.", 1)
			if _, ok := rpcMethods[fullMethod]; !ok {
				t.Errorf("proto RPC %s is missing from bounded metrics allowlist", fullMethod)
			}
			contractMethods[fullMethod] = struct{}{}
		}
	}
	for method := range rpcMethods {
		if _, ok := contractMethods[method]; !ok {
			t.Errorf("bounded metrics allowlist contains stale RPC %s", method)
		}
	}
}
