package conformance_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/realtime"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Run the same wire-level lifecycle through one real installation per engine.
// Direct service calls provision bootstrap and policy fixtures for the clients.
func TestPersistenceContract(t *testing.T) {
	for _, engine := range []string{config.DatabaseSQLite, config.DatabasePostgres} {
		t.Run(engine, func(t *testing.T) { runPersistenceContract(t, engine) })
	}
}

func runPersistenceContract(t *testing.T, engine string) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(root, "nucleus.db")
	if engine == config.DatabasePostgres {
		cfg.Database = config.DatabaseConfig{Driver: engine, URL: testdb.PostgresDSN(t), MaxOpenConns: 4, MaxIdleConns: 2, ConnMaxLifetime: time.Minute}
	}
	cfg.Server.Listen, cfg.Server.GRPCListen = "127.0.0.1:0", "127.0.0.1:0"
	cfg.Storage.Path = filepath.Join(root, "objects")
	cfg.Security.KeyFile = filepath.Join(root, "keys", "master.key")
	if _, err := secrets.EnsureKeyring(cfg.Security.KeyFile, nil); err != nil {
		t.Fatal(err)
	}
	cfg.Limits.StorageMaxObjectBytes, cfg.Limits.StorageBucketQuotaBytes = 4, 4
	app, err := core.Start(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	backend, err := core.OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	db := backend.Repositories()
	if err := backend.CheckMigrations(ctx); err != nil {
		t.Fatalf("startup migration catalog: %v", err)
	}
	foreign, err := projects.NewRepository(db).Create(ctx, "Another project", "foreign")
	if err != nil {
		t.Fatal(err)
	}
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	login, err := auth.NewService(db, passwords)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(root, "bootstrap.token")
	if _, err := bootstrap.Ensure(ctx, db, tokenFile, time.Minute); err != nil {
		t.Fatal(err)
	}
	bootstrapToken, err := bootstrap.ReadEnrollmentToken(ctx, db, tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	const email, password = "owner@example.test", "conformance test passphrase"
	if _, err := login.EnrollOperator(ctx, bootstrapToken, email, password); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- app.Serve(ctx) }()
	defer func() {
		cancel()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	conn, err := grpc.NewClient(app.GRPCAddr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	accounts, administration := v1.NewAuthServiceClient(conn), v1.NewAdminServiceClient(conn)
	basic := metadata.AppendToOutgoingContext(ctx, "authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(email+":"+password)))
	credentials, err := accounts.OperatorLogin(basic, &emptypb.Empty{})
	if err != nil || !credentials.GetMfaEnrollmentRequired() {
		t.Fatal(err)
	}
	provisioning, err := accounts.BeginOperatorEnrollment(ctx, &v1.OperatorChallenge{ChallengeToken: credentials.GetLoginChallenge()})
	if err != nil {
		t.Fatal(err)
	}
	provisioningURI, err := url.Parse(provisioning.GetProvisioningUri())
	if err != nil {
		t.Fatal(err)
	}
	otpSecret := provisioningURI.Query().Get("secret")
	enrollmentCode, err := totp.GenerateCodeCustom(otpSecret, time.Now().UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	credentials, err = accounts.CompleteOperatorEnrollment(ctx, &v1.OperatorEnrollmentConfirmation{ChallengeToken: credentials.GetLoginChallenge(), Code: enrollmentCode})
	if err != nil || len(credentials.GetRecoveryCodes()) != 10 {
		t.Fatalf("operator enrollment completion: %v", err)
	}
	firstRecoveryCode := credentials.GetRecoveryCodes()[0]
	loginChallenge, err := accounts.OperatorLogin(basic, &emptypb.Empty{})
	if err != nil || !loginChallenge.GetMfaRequired() {
		t.Fatalf("operator login challenge: %v", err)
	}
	credentials, err = accounts.CompleteOperatorLogin(ctx, &v1.OperatorLoginCompletion{ChallengeToken: loginChallenge.GetLoginChallenge(), Code: firstRecoveryCode})
	if err != nil {
		t.Fatalf("operator recovery-code login: %v", err)
	}
	rotated, err := accounts.OperatorRefresh(bearer(ctx, credentials.GetRefreshToken()), &emptypb.Empty{})
	if err != nil || rotated.GetAccessToken() == credentials.GetAccessToken() {
		t.Fatalf("operator credential rotation failed: %v", err)
	}
	_, err = accounts.OperatorGetMe(bearer(ctx, credentials.GetAccessToken()), &emptypb.Empty{})
	requireRPCStatus(t, err, codes.Unauthenticated)
	owner := bearer(ctx, rotated.GetAccessToken())
	projectRequest := &v1.CreateProjectRequest{Name: "Conformance", Slug: "contract"}
	_, err = administration.CreateProject(owner, projectRequest)
	requireRPCStatus(t, err, codes.PermissionDenied)
	stepUpCode, err := totp.GenerateCodeCustom(otpSecret, time.Now().Add(30*time.Second).UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.OperatorStepUpWithMFA(owner, &v1.OperatorStepUpRequest{Password: password, Code: stepUpCode}); err != nil {
		t.Fatal(err)
	}
	project, err := administration.CreateProject(owner, projectRequest)
	if err != nil {
		t.Fatal(err)
	}
	_, err = administration.CreateProject(owner, projectRequest)
	requireRPCStatus(t, err, codes.Aborted)
	_, err = accounts.GetMe(owner, &v1.ProjectRequest{ProjectId: foreign.ID})
	requireRPCStatus(t, err, codes.NotFound)
	actor, err := login.ValidateAccess(ctx, rotated.GetAccessToken())
	if err != nil {
		t.Fatal(err)
	}
	scope, err := login.ResolveProjectScope(ctx, actor, project.GetId())
	if err != nil || scope.RoleID() != "owner" {
		t.Fatalf("project owner scope: %q, %v", scope.RoleID(), err)
	}
	data := v1.NewDatabaseServiceClient(conn)
	collection, err := data.CreateCollection(owner, &v1.CreateCollectionRequest{ProjectId: project.GetId(), Name: "items", SchemaJson: []byte(`{"fields":{"title":{"type":"string"}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	create := &v1.CreateRecordRequest{ProjectId: project.GetId(), CollectionId: collection.GetId(), DataJson: []byte(`{"title":"first"}`)}
	_, err = data.CreateRecord(owner, create)
	requireRPCStatus(t, err, codes.PermissionDenied)
	adminService := admin.NewService(db, login)
	for _, action := range []string{"record.read", "record.write", "record.delete"} {
		rules := []admin.PolicyRule{{Effect: policy.EffectAllow, Expression: json.RawMessage(`{"op":"true"}`)}}
		if _, err := adminService.ReplacePolicy(ctx, scope, collection.GetId(), action, 0, rules); err != nil {
			t.Fatal(err)
		}
	}
	ticketBody := requestHTTP(t, ctx, app, http.MethodPost, "/v1/projects/"+project.GetId()+"/realtime/tickets", rotated.GetAccessToken(), http.StatusCreated)
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(ticketBody, &ticket); err != nil || ticket.Ticket == "" {
		t.Fatalf("realtime ticket missing: %v", err)
	}
	socket, _, err := websocket.Dial(ctx, "ws://"+app.Addr().String()+"/v1/realtime", &websocket.DialOptions{
		Subprotocols: []string{"nucleus.v1", "nucleus.auth." + ticket.Ticket},
		HTTPHeader:   http.Header{"Origin": []string{cfg.Server.PublicURL}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	if err := wsjson.Write(ctx, socket, map[string]string{"type": "subscribe", "request_id": "subscribe-1", "subscription_id": "items", "collection_id": collection.GetId()}); err != nil {
		t.Fatal(err)
	}
	var message realtime.Message
	if err := wsjson.Read(ctx, socket, &message); err != nil || message.Type != "subscribed" {
		t.Fatalf("realtime subscription: %+v, %v", message, err)
	}
	record, err := data.CreateRecord(owner, create)
	if err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, socket, &message); err != nil || message.Type != "event" || message.ResourceID != record.GetId() || message.Sequence != 1 {
		t.Fatalf("realtime record event: %+v, %v", message, err)
	}
	update := &v1.UpdateRecordRequest{ProjectId: project.GetId(), CollectionId: collection.GetId(), RecordId: record.GetId(), ExpectedVersion: proto.Int64(record.GetVersion()), DataJson: []byte(`{"title":"updated"}`)}
	updated, err := data.UpdateRecord(owner, update)
	if err != nil || updated.GetVersion() != record.GetVersion()+1 {
		t.Fatalf("optimistic update version: %d, %v", updated.GetVersion(), err)
	}
	_, err = data.UpdateRecord(owner, update)
	requireRPCStatus(t, err, codes.Aborted)
	_, err = data.DeleteRecord(owner, &v1.DeleteRecordRequest{ProjectId: project.GetId(), CollectionId: collection.GetId(), RecordId: record.GetId(), ExpectedVersion: proto.Int64(updated.GetVersion())})
	if err != nil {
		t.Fatal(err)
	}
	floor, events, err := outbox.NewSQLiteRepository(db).ReadReplayPage(ctx, scope, 0, 10)
	if err != nil || floor != 0 || len(events) != 3 || events[0].EventID != message.EventID || events[1].Type != outbox.EventRecordUpdated || events[2].Type != outbox.EventRecordDeleted {
		t.Fatalf("durable replay after record mutations: floor=%d events=%+v err=%v", floor, events, err)
	}
	checkStorageContract(t, ctx, owner, app, v1.NewStorageServiceClient(conn), project.GetId(), foreign.ID, rotated.GetAccessToken())
	audit, err := administration.ListProjectAudit(owner, &v1.ProjectPageRequest{ProjectId: project.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range audit.GetItems() {
		if event.GetProjectId() != project.GetId() {
			t.Fatal("project audit returned a foreign event")
		}
		seen[event.GetAction()] = true
	}
	for _, action := range []string{"collection.create", "bucket.create", "object.create"} {
		if !seen[action] {
			t.Errorf("project audit is missing %s", action)
		}
	}
}

func checkStorageContract(t *testing.T, ctx, owner context.Context, app *core.App, client v1.StorageServiceClient, project, foreign, token string) {
	t.Helper()
	bucket, err := client.CreateBucket(owner, &v1.CreateBucketRequest{ProjectId: project, Name: "objects"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListObjects(owner, &v1.ListObjectsRequest{ProjectId: foreign, BucketId: bucket.GetId()})
	requireRPCStatus(t, err, codes.NotFound)
	request := &v1.CreateUploadRequest{ProjectId: project, BucketId: bucket.GetId(), ExpectedSize: 4}
	reservation, err := client.CreateUpload(owner, request)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CreateUpload(owner, request)
	requireRPCStatus(t, err, codes.ResourceExhausted)
	stream, err := client.CompleteUpload(owner)
	if err != nil {
		t.Fatal(err)
	}
	start := &v1.CompleteUploadStart{ProjectId: project, BucketId: bucket.GetId(), UploadId: reservation.GetId(), ObjectKey: "sample"}
	if err := stream.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Start{Start: start}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Chunk{Chunk: &v1.CompleteUploadChunk{Data: []byte("data")}}}); err != nil {
		t.Fatal(err)
	}
	object, err := stream.CloseAndRecv()
	if err != nil || object.GetSize() != 4 {
		t.Fatalf("streamed object completion: size=%d, %v", object.GetSize(), err)
	}
	path := "/v1/projects/" + project + "/buckets/" + bucket.GetId() + "/objects/" + object.GetId()
	if got := string(requestHTTP(t, ctx, app, http.MethodGet, path, token, http.StatusOK)); got != "data" {
		t.Fatalf("HTTP object download = %q", got)
	}
}

func requestHTTP(t *testing.T, ctx context.Context, app *core.App, method, path, token string, want int) []byte {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, method, "http://"+app.Addr().String()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Close = true
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != want {
		t.Fatalf("%s %s returned HTTP %d, want %d", method, path, response.StatusCode, want)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func bearer(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

func requireRPCStatus(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if status.Code(err) != want {
		t.Fatalf("gRPC status = %v, want %s", err, want)
	}
}
