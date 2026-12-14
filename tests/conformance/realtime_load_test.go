package conformance_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ws "github.com/coder/websocket"
)

type realtimeLoadDelivery struct {
	resourceID string
	arrived    time.Time
}

// TestRealtimeDeliveryAtFixedRate is an opt-in end-to-end realtime load run.
// It exercises the REST ticket and write APIs, 100 authenticated WebSocket
// subscribers, the outbox dispatcher, authorization, serialization, and client
// reads. Configure it with NUCLEUS_RUN_REALTIME_LOADTEST=1 and optionally
// NUCLEUS_REALTIME_LOAD_SECONDS (1..30).
func TestRealtimeDeliveryAtFixedRate(t *testing.T) {
	if testing.Short() || strings.TrimSpace(getenv("NUCLEUS_RUN_REALTIME_LOADTEST")) != "1" {
		t.Skip("set NUCLEUS_RUN_REALTIME_LOADTEST=1 to run the 100-subscriber realtime measurement")
	}
	seconds, err := strconv.Atoi(defaultEnv("NUCLEUS_REALTIME_LOAD_SECONDS", "10"))
	if err != nil || seconds < 1 || seconds > 30 {
		t.Fatal("NUCLEUS_REALTIME_LOAD_SECONDS must be an integer in 1..30")
	}
	pollInterval, err := time.ParseDuration(defaultEnv("NUCLEUS_REALTIME_POLL_INTERVAL", "50ms"))
	if err != nil || pollInterval < 10*time.Millisecond || pollInterval > time.Minute {
		t.Fatal("NUCLEUS_REALTIME_POLL_INTERVAL must be a duration in 10ms..1m")
	}
	const subscribers = 100
	const targetEventsPerSecond = 100
	f := startFixtureWithPollInterval(t, pollInterval)
	f.login()
	f.grant()
	collectionPath := "/v1/projects/alpha/collections"
	collection := f.call("POST", collectionPath, `{"name":"realtime-load","schema":{"fields":{"text":{"type":"string"}}}}`, nil, http.StatusCreated, "")["id"].(string)
	rowsPath := collectionPath + "/" + collection + "/records"
	wsURL := "ws" + strings.TrimPrefix(f.url, "http") + "/v1/realtime"
	connections := make([]*ws.Conn, 0, subscribers)
	defer func() {
		for _, connection := range connections {
			_ = connection.CloseNow()
		}
	}()
	connectCtx, cancelConnect := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancelConnect()
	for i := 0; i < subscribers; i++ {
		issued := f.call("POST", "/v1/projects/alpha/realtime/tickets", "", nil, http.StatusCreated, "")
		ticket := issued["ticket"].(string)
		connection, _, err := ws.Dial(connectCtx, wsURL, &ws.DialOptions{
			HTTPHeader:   http.Header{"Origin": []string{"http://localhost:8080"}},
			Subprotocols: []string{"nucleus.v1", "nucleus.auth." + ticket},
		})
		if err != nil {
			t.Fatalf("connect subscriber %d: %v", i, err)
		}
		connections = append(connections, connection)
		subscription := fmt.Sprintf(`{"type":"subscribe","request_id":"load-%d","subscription_id":"load-%d","collection_id":%q}`, i, i, collection)
		if err := connection.Write(connectCtx, ws.MessageText, []byte(subscription)); err != nil {
			t.Fatalf("subscribe client %d: %v", i, err)
		}
		_, raw, err := connection.Read(connectCtx)
		if err != nil {
			t.Fatalf("read subscription marker for client %d: %v", i, err)
		}
		var marker struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &marker); err != nil || marker.Type != "subscribed" {
			t.Fatalf("client %d subscription marker = %s, %v", i, raw, err)
		}
	}

	eventCount := targetEventsPerSecond * seconds
	deliveries := make(chan realtimeLoadDelivery, eventCount*subscribers)
	readerErrors := make(chan error, subscribers)
	readerCtx, cancelReaders := context.WithCancel(t.Context())
	defer cancelReaders()
	var readers sync.WaitGroup
	for clientIndex, connection := range connections {
		readers.Add(1)
		go func(clientIndex int, connection *ws.Conn) {
			defer readers.Done()
			for i := 0; i < eventCount; i++ {
				_, raw, err := connection.Read(readerCtx)
				if err != nil {
					select {
					case readerErrors <- fmt.Errorf("client %d read event %d: %w", clientIndex, i, err):
					default:
					}
					return
				}
				var frame struct {
					Type           string `json:"type"`
					SubscriptionID string `json:"subscription_id"`
					EventID        string `json:"event_id"`
					ResourceID     string `json:"resource_id"`
				}
				if json.Unmarshal(raw, &frame) != nil || frame.Type != "event" || frame.EventID == "" || frame.ResourceID == "" {
					select {
					case readerErrors <- fmt.Errorf("client %d received non-event frame at event %d: %s", clientIndex, i, raw):
					default:
					}
					return
				}
				deliveries <- realtimeLoadDelivery{resourceID: frame.ResourceID, arrived: time.Now()}
				ack, _ := json.Marshal(struct {
					Type           string `json:"type"`
					RequestID      string `json:"request_id"`
					SubscriptionID string `json:"subscription_id"`
					EventID        string `json:"event_id"`
				}{Type: "ack", RequestID: "ack-" + frame.EventID, SubscriptionID: frame.SubscriptionID, EventID: frame.EventID})
				if err := connection.Write(readerCtx, ws.MessageText, ack); err != nil {
					select {
					case readerErrors <- fmt.Errorf("client %d ack event %d: %w", clientIndex, i, err):
					default:
					}
					return
				}
			}
		}(clientIndex, connection)
	}

	data := `{"text":"` + strings.Repeat("x", 1024) + `"}`
	body := `{"data":` + data + `}`
	interval := time.Second / targetEventsPerSecond
	started := time.Now()
	starts := make(map[string]time.Time, eventCount)
	for slot := 0; slot < eventCount; slot++ {
		target := started.Add(time.Duration(slot) * interval)
		if delay := time.Until(target); delay > 0 {
			time.Sleep(delay)
		}
		created := f.call("POST", rowsPath, body, nil, http.StatusCreated, "")
		resourceID := created["id"].(string)
		starts[resourceID] = target
	}
	sourceWall := time.Since(started)
	createdAt := make(map[string]time.Time, eventCount)
	rows, err := f.db.QueryContext(t.Context(), `SELECT resource_id, created_at FROM outbox WHERE collection_id=? AND event_type='record.created' ORDER BY sequence`, collection)
	if err != nil {
		t.Fatalf("read persisted event timestamps: %v", err)
	}
	for rows.Next() {
		var resourceID, timestamp string
		if err := rows.Scan(&resourceID, &timestamp); err != nil {
			_ = rows.Close()
			t.Fatalf("scan persisted event timestamp: %v", err)
		}
		created, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil {
			_ = rows.Close()
			t.Fatalf("parse persisted event timestamp: %v", err)
		}
		createdAt[resourceID] = created
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("iterate persisted event timestamps: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close persisted event timestamp rows: %v", err)
	}
	if len(createdAt) != eventCount {
		t.Fatalf("persisted event timestamps = %d; want %d", len(createdAt), eventCount)
	}
	latencies := make([]time.Duration, 0, eventCount*subscribers)
	postCreateLatencies := make([]time.Duration, 0, eventCount*subscribers)
	counts := make(map[string]int, eventCount)
	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	for len(latencies) < eventCount*subscribers {
		select {
		case delivery := <-deliveries:
			target, ok := starts[delivery.resourceID]
			if !ok {
				t.Fatalf("received event for unexpected resource %q", delivery.resourceID)
			}
			latencies = append(latencies, delivery.arrived.Sub(target))
			created, ok := createdAt[delivery.resourceID]
			if !ok {
				t.Fatalf("persisted event timestamp missing for resource %q", delivery.resourceID)
			}
			postCreateLatencies = append(postCreateLatencies, delivery.arrived.Sub(created))
			counts[delivery.resourceID]++
		case readerErr := <-readerErrors:
			t.Fatalf("realtime WebSocket reader failed after %d/%d frames: %v", len(latencies), eventCount*subscribers, readerErr)
		case <-deadline.C:
			t.Fatalf("realtime delivery timeout: received %d/%d frames", len(latencies), eventCount*subscribers)
		}
	}
	deliveryWall := time.Since(started)
	cancelReaders()
	for _, connection := range connections {
		_ = connection.CloseNow()
	}
	readers.Wait()
	for resourceID := range starts {
		if counts[resourceID] != subscribers {
			t.Fatalf("resource %s reached %d subscribers; want %d", resourceID, counts[resourceID], subscribers)
		}
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	sort.Slice(postCreateLatencies, func(i, j int) bool { return postCreateLatencies[i] < postCreateLatencies[j] })
	p50, p95, p99 := nearestRankDuration(latencies, 50), nearestRankDuration(latencies, 95), nearestRankDuration(latencies, 99)
	achievedEvents := float64(eventCount) / sourceWall.Seconds()
	achievedDeliveries := float64(len(latencies)) / deliveryWall.Seconds()
	eventDeliveryP95 := nearestRankDuration(postCreateLatencies, 95)
	t.Logf("realtime subscribers=%d target_events_per_second=%d poll_interval=%s achieved_source_events_per_second=%.1f achieved_deliveries_per_second=%.1f events=%d deliveries=%d source_wall=%s delivery_wall=%s schedule_to_delivery_p50=%s schedule_to_delivery_p95=%s schedule_to_delivery_p99=%s event_created_to_delivery_p50=%s event_created_to_delivery_p95=%s event_created_to_delivery_p99=%s", subscribers, targetEventsPerSecond, pollInterval, achievedEvents, achievedDeliveries, eventCount, len(latencies), sourceWall.Round(time.Millisecond), deliveryWall.Round(time.Millisecond), p50, p95, p99, nearestRankDuration(postCreateLatencies, 50), eventDeliveryP95, nearestRankDuration(postCreateLatencies, 99))
	if eventDeliveryP95 > 250*time.Millisecond {
		t.Errorf("event-created-to-delivery p95 %s exceeds design target 250ms", eventDeliveryP95)
	}
	minimumSourceRate := float64(targetEventsPerSecond) * 0.99
	if achievedEvents < minimumSourceRate {
		t.Errorf("source rate %.1f events/s is below the minimum offered-load rate %.1f events/s", achievedEvents, minimumSourceRate)
	}
}
