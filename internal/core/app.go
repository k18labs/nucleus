// Package core wires the standalone nucleus process lifecycle.
package core

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/k18labs/nucleus/console"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/database"
	functionservice "github.com/k18labs/nucleus/internal/functions"
	"github.com/k18labs/nucleus/internal/gateway"
	grpcapi "github.com/k18labs/nucleus/internal/gateway/grpc"
	"github.com/k18labs/nucleus/internal/gateway/rest"
	wsadapter "github.com/k18labs/nucleus/internal/gateway/websocket"
	"github.com/k18labs/nucleus/internal/observability"
	"github.com/k18labs/nucleus/internal/operator_mfa"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/queues"
	"github.com/k18labs/nucleus/internal/realtime"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
	s3storage "github.com/k18labs/nucleus/internal/storage/s3"
	"google.golang.org/grpc"
)

const shutdownTimeout = 5 * time.Second

// DatabaseLock is a non-blocking cross-process lock associated with one
// canonical local SQLite database path.
type DatabaseLock struct {
	file *flock.Flock
	once sync.Once
	err  error
}

// AcquireDatabaseLock acquires the single-server lock for path without
// waiting. Call Close to release it on every exit path.
func AcquireDatabaseLock(path string) (*DatabaseLock, error) {
	canonical, err := canonicalDatabasePath(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(canonical), 0o700); err != nil {
		return nil, fmt.Errorf("create database lock directory: %w", err)
	}
	lockFile := flock.New(canonical+".lock", flock.SetPermissions(0o600))
	locked, err := lockFile.TryLock()
	if err != nil {
		_ = lockFile.Close()
		return nil, fmt.Errorf("acquire database lock: %w", err)
	}
	if !locked {
		_ = lockFile.Close()
		return nil, fmt.Errorf("database %q is already in use by another nucleus process", canonical)
	}
	return &DatabaseLock{file: lockFile}, nil
}

// Close releases the database lock. It is safe to call more than once.
func (l *DatabaseLock) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		l.err = errors.Join(l.file.Unlock(), l.file.Close())
	})
	return l.err
}

func canonicalDatabasePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("canonical database path: path must not be blank")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("canonical database path: %w", err)
	}
	absPath = filepath.Clean(absPath)
	missing := make([]string, 0, 4)
	candidate := absPath
	for {
		resolved, resolveErr := filepath.EvalSymlinks(candidate)
		if resolveErr == nil {
			absPath = resolved
			break
		}
		if !errors.Is(resolveErr, os.ErrNotExist) {
			return "", fmt.Errorf("canonical database path: %w", resolveErr)
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", fmt.Errorf("canonical database path: no existing ancestor for %q", candidate)
		}
		missing = append(missing, filepath.Base(candidate))
		candidate = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		absPath = filepath.Join(absPath, missing[i])
	}
	if runtime.GOOS == "windows" {
		absPath = strings.ToLower(absPath)
	}
	return absPath, nil
}

// App owns the standalone listeners, database, repositories, and instance lock.
type App struct {
	storageLock           *StorageLock
	httpHandlers          sync.RWMutex
	blobs                 storage.BlobStore
	storage               *storage.Service
	secrets               *secrets.Service
	tickets               *realtime.Tickets
	realtimeHub           *realtime.Hub
	wsHandler             *wsadapter.Handler
	hubCancel             context.CancelFunc
	hubDone               chan struct{}
	storageRecoveryCancel context.CancelFunc
	storageRecoveryDone   chan struct{}
	queues                *embeddedQueues
	api                   *rest.Handler
	operatorMFA           *operator_mfa.Service
	server                *http.Server
	grpcServer            *grpc.Server
	grpcListener          net.Listener
	listener              net.Listener
	db                    *sql.DB
	repositories          *dbx.DB
	projects              projects.Repository
	lock                  *DatabaseLock
	postgresLock          *postgresLocalLock
	logger                *slog.Logger
	ready                 atomic.Bool
	close                 sync.Once
	closeErr              error
}

// Start validates the listeners, opens and migrates the configured database,
// wires local services, then opens the REST and gRPC listeners.
func Start(ctx context.Context, cfg config.Config, logger *slog.Logger) (*App, error) {
	return start(ctx, cfg, logger, gateway.NewCredentialLimiter(time.Now), builtInQueueHandlers())
}

func start(ctx context.Context, cfg config.Config, logger *slog.Logger, limiter *gateway.CredentialLimiter, handlers *queues.Registry) (_ *App, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Limits.RequestBytes <= 0 {
		return nil, fmt.Errorf("request byte limit must be positive")
	}
	if cfg.Storage.Driver != config.StorageLocal && cfg.Storage.Driver != config.StorageS3 {
		return nil, errors.New("start nucleus: storage.driver must be local or s3")
	}
	if cfg.Database.Driver == config.DatabasePostgres && cfg.Database.MaxOpenConns < 2 {
		return nil, fmt.Errorf("start nucleus: database.max_open_conns must be at least 2 with PostgreSQL serving")
	}
	publicOrigin, err := cfg.Server.PublicOrigin()
	if err != nil {
		return nil, err
	}
	tlsConfig, err := cfg.Server.ListenerTLS(cfg.Server.Listen)
	if err != nil {
		return nil, err
	}
	grpcTLS, err := cfg.Server.ListenerTLS(cfg.Server.GRPCListen)
	if err != nil {
		return nil, err
	}
	// Validate installation secret material before migrations or storage
	// recovery can make any changes to the configured state.
	keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load secret keyring: %w", err)
	}
	lock, err := LockSQLiteDatabase(cfg.Database)
	if err != nil {
		return nil, err
	}
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = lock.Close()
		}
	}()

	db, err := OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		return nil, err
	}
	cleanupDB := true
	defer func() {
		if cleanupDB {
			_ = db.Close()
		}
	}()
	var pgLock *postgresLocalLock
	if cfg.Database.Driver == config.DatabasePostgres {
		pgLock, err = lockPostgresLocalStorage(ctx, db.pool)
		if err != nil {
			return nil, err
		}
		startupCtx, cancelStartup := context.WithCancelCause(ctx)
		stopStartupOnLockLoss := context.AfterFunc(pgLock.ctx, func() { cancelStartup(context.Cause(pgLock.ctx)) })
		ctx = startupCtx
		defer func() {
			stopStartupOnLockLoss()
			cancelStartup(nil)
			if cleanupDB {
				_ = pgLock.Close()
				if errors.Is(context.Cause(pgLock.ctx), errPostgresLocalLockLost) {
					err = errPostgresLocalLockLost
				}
			}
		}()
	}
	if err := db.Migrate(ctx); err != nil {
		return nil, err
	}
	if pgLock != nil {
		if err := pgLock.verify(ctx); err != nil {
			return nil, err
		}
	}

	var blobs storage.BlobStore
	var storageLock *StorageLock
	switch cfg.Storage.Driver {
	case config.StorageLocal:
		if strings.TrimSpace(cfg.Storage.Path) == "" {
			return nil, fmt.Errorf("storage path must not be blank")
		}
		root, err := filepath.Abs(cfg.Storage.Path)
		if err != nil {
			return nil, err
		}
		blobs, err = local.New(root)
		if err != nil {
			return nil, err
		}
		storageLock, err = AcquireStorageLock(root)
		if err != nil {
			_ = blobs.Close()
			return nil, err
		}
		if pgLock != nil {
			rootID, err := local.EnsureRootIdentity(root)
			if err != nil {
				_ = blobs.Close()
				_ = storageLock.Close()
				return nil, fmt.Errorf("read local storage root identity: %w", err)
			}
			if err := bindPostgresLocalStorage(ctx, db.pool, rootID); err != nil {
				_ = blobs.Close()
				_ = storageLock.Close()
				return nil, err
			}
		}
	case config.StorageS3:
		blobs, err = s3storage.New(ctx, cfg.Storage.S3Config(cfg.Limits.StorageMaxObjectBytes, cfg.Limits.StorageReservationTTL), nil)
		if err != nil {
			return nil, err
		}
	}
	cleanupBlobs := true
	defer func() {
		if cleanupBlobs {
			_ = blobs.Close()
			_ = storageLock.Close()
		}
	}()
	// Startup owns the database lifecycle lock before listeners are opened, so
	// every prior process has stopped writing and old upload stages are abandoned.
	if _, err = blobs.Reconcile(ctx, nil); err != nil {
		return nil, fmt.Errorf("recover storage staging: %w", err)
	}
	limits := storage.Limits{
		MaxObjectBytes:       cfg.Limits.StorageMaxObjectBytes,
		BucketQuotaBytes:     cfg.Limits.StorageBucketQuotaBytes,
		ProjectQuotaBytes:    cfg.Limits.StorageProjectQuotaBytes,
		MaxConcurrentUploads: cfg.Limits.StorageMaxConcurrentUploads,
		ReservationTTL:       cfg.Limits.StorageReservationTTL,
	}
	repositoryDB := db.Repositories()
	secretService, err := secrets.NewService(repositoryDB, keyring)
	if err != nil {
		return nil, fmt.Errorf("initialize secret service: %w", err)
	}
	policies := policy.NewSQLiteRepository(repositoryDB)
	storageRepository := storage.NewSQLiteRepository(repositoryDB, limits)
	if repositoryDB.Dialect() == dbx.Postgres {
		storageRepository = storage.NewPostgresRepository(repositoryDB, limits)
	}
	files, err := storage.NewService(storageRepository, blobs, policies, audit.NewRepository(repositoryDB), limits, publicOrigin)
	if err != nil {
		return nil, err
	}
	catalog := projects.NewSQLiteRepository(repositoryDB)
	if err := recoverUploads(ctx, catalog, files); err != nil {
		return nil, fmt.Errorf("recover storage uploads: %w", err)
	}
	if cleaner, ok := blobs.(interface {
		ReconcileQuiescent(context.Context) (storage.RecoveryReport, error)
	}); ok {
		if _, err := cleaner.ReconcileQuiescent(ctx); err != nil {
			return nil, fmt.Errorf("remove abandoned S3 staging: %w", err)
		}
	}
	passwords, err := auth.NewDefaultPasswordManager(2)
	if err != nil {
		return nil, err
	}
	authService, err := auth.NewService(repositoryDB, passwords)
	if err != nil {
		return nil, err
	}
	operatorMFAService := operator_mfa.NewService(keyring, nil)
	functionService, err := functionservice.NewService(repositoryDB, authService)
	if err != nil {
		return nil, fmt.Errorf("initialize function service: %w", err)
	}
	dataService := database.NewService(database.NewSQLiteRepository(repositoryDB), policies)
	tickets, err := realtime.NewTickets(authService, realtime.TicketConfig{TTL: cfg.Realtime.TicketTTL, GlobalLimit: cfg.Realtime.TicketLimit, PerSessionLimit: cfg.Realtime.TicketsPerSession})
	if err != nil {
		return nil, err
	}
	realtimeHub, err := realtime.NewHub(authService, dataService, outbox.NewSQLiteRepository(repositoryDB), catalog, tickets, realtime.ConfigFrom(cfg.Realtime), logger)
	if err != nil {
		return nil, err
	}
	wsHandler, err := wsadapter.New(tickets, realtimeHub, publicOrigin, cfg.Realtime.MaxFrameBytes, cfg.Realtime.QueueEvents)
	if err != nil {
		return nil, err
	}
	cursors, err := gateway.NewCursors()
	if err != nil {
		return nil, err
	}
	administration := admin.NewService(repositoryDB, authService)
	api := rest.New(authService, dataService, cursors, limiter, cfg.Limits.RequestBytes, administration, publicOrigin, files)
	metrics := observability.New()
	metrics.ObserveHTTP("GET", http.StatusOK, 0)
	metrics.SetRuntimeSources(db.pool, realtimeHub)
	repositoryDB.SetTransactionObserver(metrics.ObserveTransaction)
	queueRepo, err := queues.NewRepository(repositoryDB, cfg.Queues.ProjectConcurrencyLimit)
	if err != nil {
		return nil, fmt.Errorf("initialize queue metrics repository: %w", err)
	}
	metrics.SetQueueSource(queueRepo)
	metrics.SetStorageSource(storageRepository)
	api.SetMetrics(metrics)
	api.SetOperatorMFA(operatorMFAService)
	api.SetSecrets(secretService)
	api.SetFunctions(functionService)
	api.SetRealtimeTickets(tickets)
	var embedded *embeddedQueues
	if cfg.Database.Driver == config.DatabaseSQLite && !handlers.Empty() {
		runtime, err := newQueueRuntime(repositoryDB, cfg.Queues, handlers)
		if err != nil {
			return nil, err
		}
		embedded, err = runtime.startEmbedded(ctx)
		if err != nil {
			return nil, fmt.Errorf("initialize embedded queues: %w", err)
		}
		metrics.SetWorkerSource(embedded)
		defer func() {
			if cleanupDB {
				_ = embedded.stop()
			}
		}()
	}
	listener, err := listen(cfg.Server.Listen, tlsConfig)
	if err != nil {
		return nil, err
	}
	grpcListener, err := listen(cfg.Server.GRPCListen, grpcTLS)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	defer func() {
		if cleanupDB {
			_ = listener.Close()
			_ = grpcListener.Close()
		}
	}()
	if tlsConfig != nil {
		listener = tls.NewListener(listener, tlsConfig)
	}
	grpcServer := grpcapi.NewWithServicesAndMetrics(authService, dataService, cursors, limiter, cfg.Limits.RequestBytes, grpcTLS, logger, administration, publicOrigin, files, functionService, secretService, metrics, operatorMFAService)
	app := &App{
		queues:       embedded,
		api:          api,
		operatorMFA:  operatorMFAService,
		storageLock:  storageLock,
		blobs:        blobs,
		storage:      files,
		secrets:      secretService,
		tickets:      tickets,
		realtimeHub:  realtimeHub,
		wsHandler:    wsHandler,
		listener:     listener,
		grpcListener: grpcListener,
		grpcServer:   grpcServer,
		db:           db.pool,
		repositories: repositoryDB,
		projects:     catalog,
		lock:         lock,
		postgresLock: pgLock,
		logger:       logger,
	}
	mux := http.NewServeMux()
	mux.Handle("/console/", console.Handler())
	mux.Handle("/v1/realtime", wsHandler)
	mux.Handle("/metrics", api)
	mux.Handle("/v1/", api)
	mux.HandleFunc("/health/live", healthHandler(func() bool { return true }))
	mux.HandleFunc("/health/ready", healthHandler(app.acceptingRequests))
	app.server = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			app.httpHandlers.RLock()
			defer app.httpHandlers.RUnlock()
			if !app.acceptingRequests() && r.URL.Path != "/health/live" {
				http.Error(w, "shutting down", http.StatusServiceUnavailable)
				return
			}
			mux.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       gateway.HandlerTimeout,
		WriteTimeout:      gateway.HandlerTimeout,
		IdleTimeout:       30 * time.Second,
	}
	if pgLock != nil {
		if err := pgLock.verify(ctx); err != nil {
			return nil, err
		}
	}
	hubCtx, hubCancel := context.WithCancel(context.Background())
	app.hubCancel = hubCancel
	app.hubDone = make(chan struct{})
	hubStarted := make(chan struct{})
	go func() {
		close(hubStarted)
		err := realtimeHub.Run(hubCtx)
		if err != nil && !errors.Is(err, context.Canceled) {
			app.ready.Store(false)
			logger.Error("realtime dispatcher stopped", "error", postgres.RedactServerError(err))
		}
		close(app.hubDone)
	}()
	<-hubStarted
	if cause := context.Cause(ctx); cause != nil {
		hubCancel()
		<-app.hubDone
		return nil, cause
	}
	if embedded != nil {
		select {
		case <-embedded.done:
			hubCancel()
			<-app.hubDone
			return nil, errors.Join(errors.New("embedded queue runtime stopped during startup"), embedded.err)
		default:
		}
	}
	recoveryCtx, recoveryCancel := context.WithCancel(context.Background())
	app.storageRecoveryCancel = recoveryCancel
	app.storageRecoveryDone = make(chan struct{})
	go func() {
		defer close(app.storageRecoveryDone)
		runStorageDeletionRecovery(recoveryCtx, catalog, files, logger)
	}()
	app.ready.Store(true)
	cleanupBlobs = false
	cleanupDB = false
	cleanupLock = false
	if embedded != nil {
		go func() {
			<-embedded.done
			if embedded.err != nil {
				app.ready.Store(false)
				logger.Error("embedded queue runtime stopped", "error", embedded.err)
				_ = app.Close()
			}
		}()
	}
	if pgLock != nil {
		context.AfterFunc(pgLock.ctx, func() {
			if err := context.Cause(pgLock.ctx); errors.Is(err, errPostgresLocalLockLost) {
				app.ready.Store(false)
				logger.Error("database instance ownership lost", "error", err)
				_ = app.Close()
			}
		})
	}
	if app.acceptingRequests() {
		logger.Info("nucleus started", "operation", "start", "outcome", "ready", "listen", listener.Addr().String(), "grpc_listen", grpcListener.Addr().String(), "database_driver", cfg.Database.Driver)
	}
	return app, nil
}

func (a *App) acceptingRequests() bool {
	return a.ready.Load() && (a.postgresLock == nil || a.postgresLock.ctx.Err() == nil)
}

func listen(address string, security *tls.Config) (net.Listener, error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen on %q: %w", address, err)
	}
	if security == nil && !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		_ = listener.Close()
		return nil, fmt.Errorf("cleartext listener resolved outside loopback")
	}
	return listener, nil
}

// GRPCAddr is the bound gRPC listener address, including its assigned port.
func (a *App) GRPCAddr() net.Addr {
	if a == nil || a.grpcListener == nil {
		return nil
	}
	return a.grpcListener.Addr()
}

// Addr is the actual HTTP listener address. It is useful when port zero
// was requested for an ephemeral local listener.
func (a *App) Addr() net.Addr {
	if a == nil || a.listener == nil {
		return nil
	}
	return a.listener.Addr()
}

// Projects returns the installation-local project catalog. No HTTP project
// management routes are exposed by this milestone.
func (a *App) Projects() projects.Repository {
	if a == nil {
		return nil
	}
	return a.projects
}

// Serve serves project and health endpoints until cancellation, an error, or Close.
func (a *App) Serve(ctx context.Context) error {
	if a == nil || a.server == nil || a.listener == nil {
		return fmt.Errorf("serve nucleus: application is not started")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stopWatch := context.AfterFunc(ctx, func() { _ = a.Close() })
	defer stopWatch()
	results := make(chan error, 2)
	go func() { results <- serveError("HTTP", a.server.Serve(a.listener)) }()
	go func() { results <- serveError("gRPC", a.grpcServer.Serve(a.grpcListener)) }()
	first := <-results
	closeErr := a.Close()
	return errors.Join(first, <-results, closeErr)
}

func serveError(transport string, err error) error {
	if err == nil || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) || errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return fmt.Errorf("serve %s: %w", transport, err)
}

// Close stops accepting requests, drains both transports for at most five seconds,
// then closes storage and the database and releases their locks.
func (a *App) Close() error {
	if a == nil {
		return nil
	}
	a.close.Do(func() {
		a.ready.Store(false)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if a.queues != nil {
			a.queues.cancel()
		}
		if a.hubCancel != nil {
			a.hubCancel()
		}
		if a.storageRecoveryCancel != nil {
			a.storageRecoveryCancel()
		}
		if a.storageRecoveryDone != nil {
			select {
			case <-a.storageRecoveryDone:
			case <-shutdownCtx.Done():
			}
		}
		var realtimeErr error
		if a.hubDone != nil {
			select {
			case <-a.hubDone:
			case <-shutdownCtx.Done():
				realtimeErr = errors.Join(realtimeErr, fmt.Errorf("wait for realtime dispatcher: %w", shutdownCtx.Err()))
			}
		}
		if a.realtimeHub != nil {
			if err := a.realtimeHub.Close(shutdownCtx); err != nil {
				realtimeErr = errors.Join(realtimeErr, fmt.Errorf("close realtime hub: %w", err))
			}
		}
		if a.wsHandler != nil {
			if err := a.wsHandler.Close(shutdownCtx); err != nil {
				realtimeErr = errors.Join(realtimeErr, fmt.Errorf("close WebSocket handlers: %w", err))
			}
		}
		grpcStopped := make(chan struct{})
		go func() {
			a.grpcServer.GracefulStop()
			close(grpcStopped)
		}()
		shutdownErr := a.server.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			shutdownErr = errors.Join(fmt.Errorf("shutdown HTTP server: %w", shutdownErr), a.server.Close())
		}
		select {
		case <-grpcStopped:
		case <-shutdownCtx.Done():
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("stop gRPC server gracefully: %w", shutdownCtx.Err()))
			a.grpcServer.Stop()
			<-grpcStopped
		}
		listenerErr := errors.Join(closeListener(a.listener), closeListener(a.grpcListener))
		var queueErr error
		if a.queues != nil {
			if err := a.queues.stop(); err != nil {
				queueErr = fmt.Errorf("stop embedded queues: %w", err)
			}
		}
		// A forced HTTP close cancels requests but can return while a handler
		// is finishing compensation. Wait until those handlers release their readers.
		a.httpHandlers.Lock()
		blobErr := errors.Join(a.blobs.Close(), a.storageLock.Close())
		postgresLockErr := a.postgresLock.Close()
		dbErr := errors.Join(a.repositories.CloseStatements(), a.db.Close())
		a.httpHandlers.Unlock()
		lockErr := a.lock.Close()
		a.closeErr = errors.Join(realtimeErr, queueErr, shutdownErr, listenerErr, blobErr, postgresLockErr, dbErr, lockErr)
		a.logger.Info("nucleus stopped", "operation", "shutdown", "outcome", outcome(a.closeErr))
	})
	return a.closeErr
}

func closeListener(listener net.Listener) error {
	err := listener.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func healthHandler(healthy func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if !healthy() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	}
}

func outcome(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}
