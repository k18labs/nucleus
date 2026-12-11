package realtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/k18labs/nucleus/internal/testauth"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
)

const ticketPassword = "a long passphrase for realtime tests"

type ticketFixture struct {
	db          *sql.DB
	auth        *auth.Service
	accessToken string
	projectID   string
	sessionID   string
}

func newTicketFixture(t testing.TB) ticketFixture {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(ctx, dbx.New(db, dbx.SQLite), tokenPath, time.Hour); err != nil {
		t.Fatal(err)
	}
	bootstrapToken, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authService.EnrollOperator(ctx, string(bootstrapToken), "owner@example.test", ticketPassword); err != nil {
		t.Fatal(err)
	}
	credentials, err := testauth.AuthenticateOperator(ctx, authService, "owner@example.test", ticketPassword)
	if err != nil {
		t.Fatal(err)
	}
	principal, err := authService.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := authService.ResolvePlatformScope(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	project, err := admin.NewService(dbx.New(db, dbx.SQLite), authService).CreateProject(ctx, platform, "Realtime test", "realtime-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authService.ResolveProjectScope(ctx, principal, project.ID); err != nil {
		t.Fatal(err)
	}
	return ticketFixture{db: db, auth: authService, accessToken: credentials.AccessToken, projectID: project.ID, sessionID: credentials.SessionID}
}

func newTestTickets(t *testing.T, fixture ticketFixture, config TicketConfig) *Tickets {
	t.Helper()
	tickets, err := NewTickets(fixture.auth, config)
	if err != nil {
		t.Fatal(err)
	}
	return tickets
}

func TestTicketCanBeConsumedOnlyOnce(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 8, PerSessionLimit: 2})
	issued, err := tickets.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if len(issued.Value) != 43 || !issued.ExpiresAt.After(time.Now()) {
		t.Fatalf("invalid ticket response: %+v", issued)
	}
	identity, err := tickets.Consume(t.Context(), issued.Value)
	if err != nil || !identity.Valid() || identity.ProjectScope().ProjectID() != f.projectID {
		t.Fatalf("Consume() = %v, %v", identity, err)
	}
	if got := fmt.Sprintf("%+v %#v %#v", identity, issued, tickets); strings.Contains(got, issued.Value) || strings.Contains(got, f.accessToken) {
		t.Fatalf("string formatting exposed a ticket or access token: %q", got)
	}
	if _, err := tickets.Consume(t.Context(), issued.Value); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("replay error = %v, want ErrInvalidTicket", err)
	}
}

func TestHubBoundsConnectionsAndClosesCleanly(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 8, PerSessionLimit: 2})
	issued, err := tickets.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	id, err := tickets.Consume(t.Context(), issued.Value)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.MaxConnections = 1
	hub, err := NewHub(f.auth, database.NewService(database.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)), policy.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite))), outbox.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)), projects.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)), tickets, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := hub.Open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Open(t.Context(), id); !errors.Is(err, ErrTicketLimit) {
		t.Fatalf("second connection error = %v, want capacity limit", err)
	}
	if got := hub.Stats().Connections; got != 1 {
		t.Fatalf("active connections = %d, want 1", got)
	}
	if err := hub.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := hub.Stats().Connections; got != 0 {
		t.Fatalf("connections after close = %d, want zero", got)
	}
	select {
	case _, ok := <-conn.Messages():
		if ok {
			t.Fatal("connection message channel remains open")
		}
	default:
		t.Fatal("connection channel was not closed")
	}
}

func TestTicketExpiresAndCleanupRemovesIt(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: time.Second, GlobalLimit: 4, PerSessionLimit: 2})
	now := time.Now().UTC()
	tickets.now = func() time.Time { return now }
	issued, err := tickets.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	now = issued.ExpiresAt
	if got := tickets.Cleanup(now); got != 1 {
		t.Fatalf("Cleanup() removed %d tickets, want 1", got)
	}
	if _, err := tickets.Consume(t.Context(), issued.Value); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("expired ticket error = %v, want ErrInvalidTicket", err)
	}
}

func TestTicketConsumeIsSingleWinnerUnderRace(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 4, PerSessionLimit: 2})
	issued, err := tickets.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := tickets.Consume(t.Context(), issued.Value); err == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			} else if !errors.Is(err, ErrInvalidTicket) {
				t.Errorf("Consume() error = %v, want ErrInvalidTicket", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if winners != 1 {
		t.Fatalf("ticket consume winners = %d, want 1", winners)
	}
}

func TestTicketRejectsRevokedSession(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 4, PerSessionLimit: 2})
	issued, err := tickets.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), "UPDATE sessions SET revoked_at=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), f.sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tickets.Consume(t.Context(), issued.Value); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("Consume(revoked) error = %v, want ErrInvalidTicket", err)
	}
	if _, err := tickets.Consume(t.Context(), issued.Value); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("ticket was not consumed after failed revalidation: %v", err)
	}
}

func TestTicketRejectsChangedProjectMembership(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 4, PerSessionLimit: 2})
	issued, err := tickets.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM memberships WHERE project_id=?", f.projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := tickets.Consume(t.Context(), issued.Value); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("Consume(after membership removal) error = %v, want ErrInvalidTicket", err)
	}
}

func TestTicketRejectsCrossProjectScope(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 4, PerSessionLimit: 2})
	if _, err := tickets.Issue(t.Context(), f.accessToken, "another-project"); !errors.Is(err, auth.ErrProjectAccessDenied) {
		t.Fatalf("Issue(other project) error = %v, want project denial", err)
	}
	issued, err := tickets.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := tickets.Consume(t.Context(), issued.Value)
	if err != nil || identity.ProjectScope().ProjectID() != f.projectID {
		t.Fatalf("ticket scope = %q, %v; want %q", identity.ProjectScope().ProjectID(), err, f.projectID)
	}
}

func TestTicketCapsGlobalAndPerSession(t *testing.T) {
	f := newTicketFixture(t)
	perSession := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 4, PerSessionLimit: 1})
	if _, err := perSession.Issue(t.Context(), f.accessToken, f.projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := perSession.Issue(t.Context(), f.accessToken, f.projectID); !errors.Is(err, ErrTicketLimit) {
		t.Fatalf("second ticket for same session error = %v, want ErrTicketLimit", err)
	}

	global := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 1, PerSessionLimit: 1})
	first, err := global.Issue(t.Context(), f.accessToken, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := testauth.AuthenticateOperator(t.Context(), f.auth, "owner@example.test", ticketPassword)
	if err != nil {
		t.Fatal(err)
	}
	if credentials.SessionID == f.sessionID {
		t.Fatal("second login reused the existing session ID")
	}
	if _, err := global.Issue(t.Context(), credentials.AccessToken, f.projectID); !errors.Is(err, ErrTicketLimit) {
		t.Fatalf("ticket beyond global cap error = %v, want ErrTicketLimit", err)
	}
	if _, err := global.Consume(t.Context(), first.Value); err != nil {
		t.Fatal(err)
	}
}

func TestTicketRejectsMalformedAndUnknownTokens(t *testing.T) {
	f := newTicketFixture(t)
	tickets := newTestTickets(t, f, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 4, PerSessionLimit: 2})
	for _, raw := range []string{"", "short", strings.Repeat("!", 43), strings.Repeat("A", 43)} {
		if _, err := tickets.Consume(t.Context(), raw); !errors.Is(err, ErrInvalidTicket) {
			t.Errorf("Consume(%q) error = %v, want ErrInvalidTicket", raw, err)
		}
	}
}

func TestNewTicketsRejectsInvalidBounds(t *testing.T) {
	f := newTicketFixture(t)
	for _, cfg := range []TicketConfig{
		{TTL: 0, GlobalLimit: 1, PerSessionLimit: 1},
		{TTL: 61 * time.Second, GlobalLimit: 1, PerSessionLimit: 1},
		{TTL: time.Second, GlobalLimit: 0, PerSessionLimit: 1},
		{TTL: time.Second, GlobalLimit: 4097, PerSessionLimit: 1},
		{TTL: time.Second, GlobalLimit: 1, PerSessionLimit: 2},
	} {
		if _, err := NewTickets(f.auth, cfg); err == nil {
			t.Errorf("NewTickets(%+v) succeeded for invalid bounds", cfg)
		}
	}
}

func TestConfigDefaultsRealtimeTicketBounds(t *testing.T) {
	cfg := config.Default()
	want := config.Default().Realtime
	if cfg.Realtime != want {
		t.Fatalf("default realtime config = %+v, want %+v", cfg.Realtime, want)
	}
}
