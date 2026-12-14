package realtime

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/outbox"
)

// BenchmarkHubPollReplayEvent measures one SQLite outbox event moving through
// the live hub poll and per-connection authorization path.
func BenchmarkHubPollReplayEvent(b *testing.B) {
	cfg := DefaultConfig()
	cfg.ReplayPageSize = 100
	h := newHubHarness(b, cfg)
	c := h.open(b)
	if marker := h.subscribe(b, c, "bench", "", nil); marker.Type != "subscribed" {
		b.Fatalf("subscription marker=%+v", marker)
	}
	const sampleBatch = 100
	durations := make([]time.Duration, 0, (b.N+sampleBatch-1)/sampleBatch)
	b.ResetTimer()
	var sampleTotal time.Duration
	var sampleEvents int
	for i := 0; i < b.N; i++ {
		r := h.record(b, fmt.Sprintf("bench-%d", i))
		h.append(b, r, outbox.EventRecordCreated)
		started := time.Now()
		if err := h.hub.poll(b.Context()); err != nil {
			b.Fatal(err)
		}
		message := readMessage(b, c)
		sampleTotal += time.Since(started)
		sampleEvents++
		if message.Type != string(outbox.EventRecordCreated) {
			b.Fatalf("poll message type=%q", message.Type)
		}
		if sampleEvents == sampleBatch || i == b.N-1 {
			durations = append(durations, sampleTotal/time.Duration(sampleEvents))
			sampleTotal = 0
			sampleEvents = 0
		}
	}
	b.StopTimer()
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	for _, percentile := range []int{50, 95, 99} {
		index := (len(durations) - 1) * percentile / 100
		b.ReportMetric(float64(durations[index].Nanoseconds()), fmt.Sprintf("p%d-ns", percentile))
	}
	var total time.Duration
	for _, duration := range durations {
		total += duration
	}
	if total > 0 {
		b.ReportMetric(float64(len(durations))/total.Seconds(), "poll-events/s")
	}
}

// BenchmarkHubConnectionAtCapacity keeps the dispatcher hub at its configured
// connection limit while replacing one closed connection per measured op.
func BenchmarkHubConnectionAtCapacity(b *testing.B) {
	cfg := DefaultConfig()
	cfg.MaxConnections = 64
	h := newHubHarness(b, cfg)
	connections := make([]*Connection, cfg.MaxConnections)
	for i := range connections {
		connections[i] = h.open(b)
	}
	if got := h.hub.Stats().Connections; got != cfg.MaxConnections {
		b.Fatalf("active connections=%d, want configured cap %d", got, cfg.MaxConnections)
	}
	const sampleBatch = 100
	durations := make([]time.Duration, 0, (b.N+sampleBatch-1)/sampleBatch)
	b.ResetTimer()
	var sampleTotal time.Duration
	var sampleEvents int
	for i := 0; i < b.N; i++ {
		index := i % len(connections)
		started := time.Now()
		connections[index].Close()
		connection, err := h.hub.Open(b.Context(), h.id)
		if err != nil {
			b.Fatal(err)
		}
		connections[index] = connection
		sampleTotal += time.Since(started)
		sampleEvents++
		if got := h.hub.Stats().Connections; got != cfg.MaxConnections {
			b.Fatalf("active connections=%d during replacement, want %d", got, cfg.MaxConnections)
		}
		if sampleEvents == sampleBatch || i == b.N-1 {
			durations = append(durations, sampleTotal/time.Duration(sampleEvents))
			sampleTotal = 0
			sampleEvents = 0
		}
	}
	b.StopTimer()
	for _, connection := range connections {
		connection.Close()
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	for _, percentile := range []int{50, 95, 99} {
		index := (len(durations) - 1) * percentile / 100
		b.ReportMetric(float64(durations[index].Nanoseconds()), fmt.Sprintf("p%d-ns", percentile))
	}
	var total time.Duration
	for _, duration := range durations {
		total += duration
	}
	if total > 0 {
		b.ReportMetric(float64(len(durations))/total.Seconds(), "connection-cycles/s")
	}
}
