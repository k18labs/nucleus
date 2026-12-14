package conformance_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
	"github.com/k18labs/nucleus/internal/secrets"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

type recordLoadJob struct{ scheduled time.Time }

// TestRecordLoadAtFixedRate is an opt-in loopback service load measurement.
// Configure it with NUCLEUS_RUN_LOADTEST=1, NUCLEUS_LOAD_SECONDS and
// NUCLEUS_LOAD_RPS. It measures end-to-end latency including client queueing.
func TestRecordLoadAtFixedRate(t *testing.T) {
	if testing.Short() || strings.TrimSpace(getenv("NUCLEUS_RUN_LOADTEST")) != "1" {
		t.Skip("set NUCLEUS_RUN_LOADTEST=1 to run the fixed-rate service measurement")
	}
	seconds, err := strconv.Atoi(defaultEnv("NUCLEUS_LOAD_SECONDS", "10"))
	if err != nil || seconds < 1 || seconds > 300 {
		t.Fatal("NUCLEUS_LOAD_SECONDS must be an integer in 1..300")
	}
	rps, err := strconv.Atoi(defaultEnv("NUCLEUS_LOAD_RPS", "100"))
	if err != nil || rps < 1 || rps > 10000 {
		t.Fatal("NUCLEUS_LOAD_RPS must be an integer in 1..10000")
	}
	workers := min(max(rps/10, 8), 64)
	f := startFixture(t)
	t.Log("database=SQLite")
	f.login()
	f.grant()
	root := "/v1/projects/alpha/collections"
	collection := f.call("POST", root, `{"name":"load","schema":{"fields":{"text":{"type":"string"}}}}`, nil, 201, "")["id"].(string)
	rows := root + "/" + collection + "/records"
	data := `{"text":"` + strings.Repeat("x", 1024) + `"}`
	body := `{"data":` + data + `}`
	if tr, ok := f.http.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	f.http.Transport = &http.Transport{MaxConnsPerHost: workers, MaxIdleConns: workers, MaxIdleConnsPerHost: workers, IdleConnTimeout: 90 * time.Second}
	t.Cleanup(f.http.CloseIdleConnections)
	client := v1.NewDatabaseServiceClient(f.conn)
	ctx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("authorization", "Bearer "+f.token))
	for _, transport := range []string{"REST", "gRPC"} {
		for _, operation := range []string{"read", "write"} {
			name := transport + "/" + operation
			t.Run(name, func(t *testing.T) {
				records := make([]string, workers)
				for i := range records {
					records[i] = f.call("POST", rows, body, nil, 201, "")["id"].(string)
				}
				measureRecordLoad(t, sqliteLoadTarget{f}, client, ctx, transport, operation, collection, rows, records, body, data, rps, workers, time.Duration(seconds)*time.Second)
			})
		}
	}
}

func TestPostgresRecordLoadAtFixedRate(t *testing.T) {
	if testing.Short() || getenv("NUCLEUS_RUN_POSTGRES_LOADTEST") != "1" {
		t.Skip("set NUCLEUS_RUN_POSTGRES_LOADTEST=1 to run the PostgreSQL fixed-rate measurement")
	}
	seconds, err := strconv.Atoi(defaultEnv("NUCLEUS_LOAD_SECONDS", "10"))
	if err != nil || seconds < 1 || seconds > 300 {
		t.Fatal("NUCLEUS_LOAD_SECONDS must be an integer in 1..300")
	}
	rps, err := strconv.Atoi(defaultEnv("NUCLEUS_LOAD_RPS", "100"))
	if err != nil || rps < 1 || rps > 10000 {
		t.Fatal("NUCLEUS_LOAD_RPS must be an integer in 1..10000")
	}
	workers := min(max(rps/10, 8), 64)
	f, exec := startPostgresLoadFixture(t)
	t.Log("database=PostgreSQL")
	f.loginLoad()
	grantLoad(t, exec, f.projectID)
	root := "/v1/projects/" + f.projectID + "/collections"
	collection := f.callLoad("POST", root, `{"name":"load","schema":{"fields":{"text":{"type":"string"}}}}`, 201)["id"].(string)
	rows := root + "/" + collection + "/records"
	data := `{"text":"` + strings.Repeat("x", 1024) + `"}`
	body := `{"data":` + data + `}`
	if tr, ok := f.http.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	f.http.Transport = &http.Transport{MaxConnsPerHost: workers, MaxIdleConns: workers, MaxIdleConnsPerHost: workers, IdleConnTimeout: 90 * time.Second}
	t.Cleanup(f.http.CloseIdleConnections)
	client := v1.NewDatabaseServiceClient(f.conn)
	ctx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("authorization", "Bearer "+f.token))
	for _, transport := range []string{"REST", "gRPC"} {
		for _, operation := range []string{"read", "write"} {
			t.Run(transport+"/"+operation, func(t *testing.T) {
				records := make([]string, workers)
				for i := range records {
					records[i] = f.callLoad("POST", rows, body, 201)["id"].(string)
				}
				measureRecordLoad(t, postgresLoadTarget{f}, client, ctx, transport, operation, collection, rows, records, body, data, rps, workers, time.Duration(seconds)*time.Second)
			})
		}
	}
}

type postgresLoadFixture struct {
	t                 *testing.T
	url, token        string
	projectID, userID string
	db                *sql.DB
	conn              *grpc.ClientConn
	http              *http.Client
}

func startPostgresLoadFixture(t *testing.T) (*postgresLoadFixture, func(context.Context, string, ...any) (sql.Result, error)) {
	t.Helper()
	cfg := config.Default()
	cfg.Database = config.DatabaseConfig{Driver: config.DatabasePostgres, URL: testdb.PostgresDSN(t), MaxOpenConns: 12, MaxIdleConns: 8, ConnMaxLifetime: 5 * time.Minute}
	cfg.Storage.Path = filepath.Join(t.TempDir(), "objects")
	cfg.Security.KeyFile = filepath.Join(t.TempDir(), "keys", "master.key")
	if _, err := secrets.EnsureKeyring(cfg.Security.KeyFile, nil); err != nil {
		t.Fatal(err)
	}
	cfg.Server.Listen, cfg.Server.GRPCListen = "127.0.0.1:0", "127.0.0.1:0"
	app, err := core.Start(t.Context(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	dsn := cfg.Database.URL
	db, err := postgres.Open(t.Context(), postgres.Config{DSN: dsn, MaxOpenConns: 12, MaxIdleConns: 8, ConnMaxLifetime: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	appDB, err := core.OpenDatabase(t.Context(), cfg.Database, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := appDB.Close(); err != nil {
			t.Error(err)
		}
	})
	exec := appDB.Repositories().ExecContext
	seed := func(q string, args ...any) {
		if _, err := exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	projectID, userID := "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	seed(`INSERT INTO projects VALUES(?,'alpha','Alpha','active','now'),(?,'beta','Beta','active','now')`, projectID, "00000000-0000-4000-8000-000000000003")
	pw, err := auth.NewDefaultPasswordManager(1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := pw.Hash(t.Context(), "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	seed(`INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at) VALUES(?,?,'reader@example.test',?,'now','active','now')`, projectID, userID, hash)
	seed(`INSERT INTO roles VALUES(?,'editor','editor','["collection.create","collection.read","record.read","record.write","record.delete"]',1)`, projectID)
	seed(`INSERT INTO memberships VALUES(?,'user',?,'editor','now')`, projectID, userID)
	conn, err := grpc.NewClient(app.GRPCAddr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return &postgresLoadFixture{t: t, url: "http://" + app.Addr().String(), projectID: projectID, userID: userID, db: db, conn: conn, http: client}, exec
}

func grantLoad(t *testing.T, exec func(context.Context, string, ...any) (sql.Result, error), projectID string) {
	for _, action := range []string{"collection.create", "collection.read", "record.read", "record.write", "record.delete"} {
		if _, err := exec(t.Context(), `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,?,?,?,'allow','{"op":"true"}',1,'now')`, projectID, action, strings.Split(action, ".")[0], action); err != nil {
			t.Fatal(err)
		}
	}
}
func (f *postgresLoadFixture) loginLoad() {
	f.token = f.callLoad("POST", "/v1/projects/"+f.projectID+"/auth/login", `{"email":"reader@example.test","password":"a long test password"}`, 200)["access_token"].(string)
}
func (f *postgresLoadFixture) callLoad(method, path, body string, want int) map[string]any {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if f.token != "" {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}
	resp, err := f.http.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		f.t.Fatalf("%s %s: got %d want %d: %s", method, path, resp.StatusCode, want, raw)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

type loadTarget interface {
	testContext() context.Context
	baseURL() string
	bearerToken() string
	projectID() string
	httpClient() *http.Client
}
type sqliteLoadTarget struct{ f *fixture }

func (c sqliteLoadTarget) testContext() context.Context { return c.f.t.Context() }
func (c sqliteLoadTarget) baseURL() string              { return c.f.url }
func (c sqliteLoadTarget) bearerToken() string          { return c.f.token }
func (c sqliteLoadTarget) projectID() string            { return "alpha" }
func (c sqliteLoadTarget) httpClient() *http.Client     { return c.f.http }

type postgresLoadTarget struct{ f *postgresLoadFixture }

func (c postgresLoadTarget) testContext() context.Context { return c.f.t.Context() }
func (c postgresLoadTarget) baseURL() string              { return c.f.url }
func (c postgresLoadTarget) bearerToken() string          { return c.f.token }
func (c postgresLoadTarget) projectID() string            { return c.f.projectID }
func (c postgresLoadTarget) httpClient() *http.Client     { return c.f.http }

func measureRecordLoad(t *testing.T, f loadTarget, client v1.DatabaseServiceClient, ctx context.Context, transport, operation, collection, rows string, records []string, body, data string, rps, workers int, duration time.Duration) {
	interval := time.Second / time.Duration(rps)
	if interval <= 0 {
		t.Fatal("request rate exceeds scheduler resolution")
	}
	capacity := rps*int(duration/time.Second) + workers
	jobs := make(chan recordLoadJob, capacity)
	latencies := make([]time.Duration, 0, capacity)
	var mu sync.Mutex
	var firstErr error
	var ready sync.WaitGroup
	ready.Add(workers)
	var done sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		done.Add(1)
		go func(worker int) {
			defer done.Done()
			version := int64(1)
			ready.Done()
			for job := range jobs {
				var err error
				if transport == "REST" {
					err = callLoadREST(f, operation, rows+"/"+records[worker], body, version)
					if err == nil && operation == "write" {
						version++
					}
				} else if operation == "read" {
					_, err = client.GetRecord(ctx, &v1.GetRecordRequest{ProjectId: f.projectID(), CollectionId: collection, RecordId: records[worker]})
				} else {
					var updated *v1.Record
					updated, err = client.UpdateRecord(ctx, &v1.UpdateRecordRequest{ProjectId: f.projectID(), CollectionId: collection, RecordId: records[worker], DataJson: []byte(data), ExpectedVersion: proto.Int64(version)})
					if err == nil {
						version = updated.Version
					} else {
						err = fmt.Errorf("worker %d record %s expected version %d: %w", worker, records[worker], version, err)
					}
				}
				elapsed := time.Since(job.scheduled)
				mu.Lock()
				latencies = append(latencies, elapsed)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(worker)
	}
	ready.Wait()
	start := time.Now()
	lastScheduled := start
	expectedSlots := rps * int(duration/time.Second)
	scheduledSlots := 0
	for slot := 0; slot < expectedSlots; slot++ {
		scheduled := start.Add(time.Duration(slot) * interval)
		if delay := time.Until(scheduled); delay > 0 {
			time.Sleep(delay)
		}
		jobs <- recordLoadJob{scheduled: scheduled}
		lastScheduled = scheduled
		scheduledSlots++
	}
	close(jobs)
	done.Wait()
	wall := time.Since(start)
	scheduleSpan := lastScheduled.Sub(start) + interval
	if firstErr != nil {
		t.Fatalf("%s %s request failed after %d scheduled requests: %v", transport, operation, len(latencies), firstErr)
	}
	if len(latencies) == 0 {
		t.Fatal("load run completed no requests")
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := nearestRankDuration(latencies, 50)
	p95 := nearestRankDuration(latencies, 95)
	p99 := nearestRankDuration(latencies, 99)
	completedRPS := float64(len(latencies)) / wall.Seconds()
	offeredRPS := float64(scheduledSlots) / scheduleSpan.Seconds()
	t.Logf("transport=%s operation=%s target_rps=%d offered_rps=%.1f completed_rps=%.1f requests=%d expected_slots=%d scheduled_slots=%d omitted_slots=%d workers=%d schedule_duration=%s completion_duration=%s p50=%s p95=%s p99=%s", transport, operation, rps, offeredRPS, completedRPS, len(latencies), expectedSlots, scheduledSlots, expectedSlots-scheduledSlots, workers, scheduleSpan.Round(time.Millisecond), wall.Round(time.Millisecond), p50, p95, p99)
	latencyTarget := 25 * time.Millisecond
	if operation == "read" {
		latencyTarget = 10 * time.Millisecond
	}
	if scheduledSlots != expectedSlots {
		t.Errorf("scheduled %d/%d request slots", scheduledSlots, expectedSlots)
	}
	if offeredRPS < float64(rps)*0.99 {
		t.Errorf("offered %.1f requests/s, below 99%% target %.1f", offeredRPS, float64(rps)*0.99)
	}
	if p95 > latencyTarget {
		t.Errorf("p95 %s exceeds %s %s target", p95, operation, latencyTarget)
	}
}

func callLoadREST(f loadTarget, operation, path, body string, version int64) error {
	method := http.MethodGet
	requestBody := ""
	if operation == "write" {
		method, requestBody = http.MethodPatch, body
	}
	req, err := http.NewRequestWithContext(f.testContext(), method, f.baseURL()+path, strings.NewReader(requestBody))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+f.bearerToken())
	req.Header.Set("Content-Type", "application/json")
	if operation == "write" {
		req.Header.Set("If-Match", strconv.Quote(strconv.FormatInt(version, 10)))
	}
	resp, err := f.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Request-ID") == "" {
		return fmt.Errorf("REST %s returned status %d", operation, resp.StatusCode)
	}
	if operation == "write" {
		var result struct {
			Version int64 `json:"version"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return err
		}
		if result.Version != version+1 {
			return fmt.Errorf("REST update version %d, want %d", result.Version, version+1)
		}
	} else if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	return nil
}

func nearestRankDuration(values []time.Duration, percentile int) time.Duration {
	index := (percentile*len(values)+99)/100 - 1
	return values[index]
}

func getenv(key string) string { return strings.TrimSpace(os.Getenv(key)) }

func defaultEnv(key, fallback string) string {
	if value := getenv(key); value != "" {
		return value
	}
	return fallback
}
