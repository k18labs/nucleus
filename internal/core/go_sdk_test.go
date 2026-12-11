package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/secrets"
	nucleussdk "github.com/k18labs/nucleus/sdk/go"
)

func TestGoSDKAuthAndCollectionListAgainstREST(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	origin := "http://" + server.Listener.Addr().String()
	f := newRESTFixtureAt(t, discardLogger(), time.Now, origin)
	f.exec(`UPDATE roles SET permissions_json='["collection.create","collection.read","record.create","record.read","record.write","record.delete"]' WHERE project_id='alpha' AND id='editor'`)
	f.grant()
	server.Config.Handler = f.app.server.Handler
	server.Start()

	client, err := nucleussdk.NewClient(origin, "alpha", nucleussdk.AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := client.Login(context.Background(), "reader@example.test", "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	created := f.request("POST", "/v1/projects/alpha/collections", `{"name":"notes","schema":{"fields":{"title":{"type":"string"}}}}`, map[string]string{"Authorization": "Bearer " + credentials.AccessToken})
	if created.Code != 201 {
		t.Fatalf("create collection returned %d: %s", created.Code, created.Body.String())
	}
	identity, err := client.Me(context.Background(), credentials.AccessToken)
	if err != nil || identity.PrincipalID != "reader" || identity.ProjectID != "alpha" {
		t.Fatalf("Go SDK Me() = %+v, %v", identity, err)
	}
	page, err := client.ListCollections(context.Background(), credentials.AccessToken, 50, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].Name != "notes" || page.Items[0].ID == "" {
		t.Fatalf("Go SDK ListCollections() = %+v, %v", page, err)
	}
	collectionID := page.Items[0].ID
	row, err := client.CreateRecord(context.Background(), credentials.AccessToken, collectionID, map[string]json.RawMessage{"title": json.RawMessage(`"hello"`)})
	if err != nil || row.Version != 1 {
		t.Fatalf("Go SDK CreateRecord() = %+v, %v", row, err)
	}
	read, err := client.GetRecord(context.Background(), credentials.AccessToken, collectionID, row.ID)
	if err != nil || string(read.Data["title"]) != `"hello"` {
		t.Fatalf("Go SDK GetRecord() = %+v, %v", read, err)
	}
	updated, err := client.UpdateRecord(context.Background(), credentials.AccessToken, collectionID, row.ID, row.Version, map[string]json.RawMessage{"title": json.RawMessage(`"updated"`)})
	if err != nil || updated.Version != 2 {
		t.Fatalf("Go SDK UpdateRecord() = %+v, %v", updated, err)
	}
	if _, err := client.UpdateRecord(context.Background(), credentials.AccessToken, collectionID, row.ID, row.Version, map[string]json.RawMessage{"title": json.RawMessage(`"stale"`)}); err == nil {
		t.Fatal("Go SDK accepted stale record version")
	}
	if err := client.DeleteRecord(context.Background(), credentials.AccessToken, collectionID, row.ID, updated.Version); err != nil {
		t.Fatalf("Go SDK DeleteRecord() = %v", err)
	}
	if err := client.Logout(context.Background(), credentials.AccessToken); err != nil {
		t.Fatal(err)
	}
	_, err = client.Me(context.Background(), credentials.AccessToken)
	if err == nil {
		t.Fatal("Go SDK Me succeeded after logout")
	}
}

func TestGoSDKSecretsAgainstREST(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	origin := "http://" + server.Listener.Addr().String()
	f := newRESTFixtureAt(t, discardLogger(), time.Now, origin)
	keyring, err := secrets.LoadKeyring(f.cfg.Security.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	secretService, err := secrets.NewService(dbx.New(f.app.db, dbx.SQLite), keyring)
	if err != nil {
		t.Fatal(err)
	}
	f.app.api.SetSecrets(secretService)
	f.exec(`UPDATE roles SET permissions_json='["secret.manage"]' WHERE project_id='alpha' AND id='editor'`)
	f.grant()
	server.Config.Handler = f.app.server.Handler
	server.Start()

	client, err := nucleussdk.NewClient(origin, "alpha", nucleussdk.AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := client.Login(context.Background(), "reader@example.test", "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	proof := nucleussdk.StepUpProof{Password: "a long test password"}
	created, err := client.CreateSecret(context.Background(), credentials.AccessToken, "API_KEY", "first-secret-value", proof)
	if err != nil || created.Name != "API_KEY" || created.ActiveVersion != 1 {
		t.Fatalf("Go SDK CreateSecret() = %+v, %v", created, err)
	}
	page, err := client.ListSecrets(context.Background(), credentials.AccessToken, 50, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].Name != "API_KEY" || page.Items[0].ActiveVersion != 1 {
		t.Fatalf("Go SDK ListSecrets() = %+v, %v", page, err)
	}
	second, err := client.CreateSecret(context.Background(), credentials.AccessToken, "SECOND_KEY", "another-secret-value", proof)
	if err != nil {
		t.Fatalf("Go SDK CreateSecret(second) = %+v, %v", second, err)
	}
	iterator := client.Secrets(context.Background(), credentials.AccessToken, 1)
	seenNames := map[string]bool{}
	for {
		metadata, ok, err := iterator.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		seenNames[metadata.Name] = true
	}
	iterator.Close()
	if !seenNames["API_KEY"] || !seenNames["SECOND_KEY"] || len(seenNames) != 2 {
		t.Fatalf("Go SDK Secrets() yielded %v", seenNames)
	}
	rotated, err := client.CreateSecretVersion(context.Background(), credentials.AccessToken, created.ID, "second-secret-value", proof)
	if err != nil || rotated.ActiveVersion != 2 {
		t.Fatalf("Go SDK CreateSecretVersion() = %+v, %v", rotated, err)
	}
	if err := client.RevokeSecret(context.Background(), credentials.AccessToken, created.ID, proof); err != nil {
		t.Fatalf("Go SDK RevokeSecret() = %v", err)
	}
	page, err = client.ListSecrets(context.Background(), credentials.AccessToken, 50, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].Name != "SECOND_KEY" {
		t.Fatalf("Go SDK ListSecrets() after revoke = %+v, %v", page, err)
	}
}

func TestGoSDKStorageAndPoliciesAgainstREST(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	origin := "http://" + server.Listener.Addr().String()
	f := newRESTFixtureAt(t, discardLogger(), time.Now, origin)
	enableStorageForREST(f)
	server.Config.Handler = f.app.server.Handler
	server.Start()

	client, err := nucleussdk.NewClient(origin, "alpha", nucleussdk.AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	credentials, err := client.Login(ctx, "reader@example.test", "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := client.CreateBucket(ctx, credentials.AccessToken, "sdk-live")
	if err != nil || bucket.ID == "" {
		t.Fatalf("Go SDK CreateBucket() = %+v, %v", bucket, err)
	}
	page, err := client.ListBuckets(ctx, credentials.AccessToken, 50, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != bucket.ID {
		t.Fatalf("Go SDK ListBuckets() = %+v, %v", page, err)
	}
	payload := []byte("streamed nucleus sdk object\x00binary")
	digest := sha256.Sum256(payload)
	checksum := hex.EncodeToString(digest[:])
	object, err := client.UploadObject(ctx, credentials.AccessToken, bucket.ID, strings.NewReader(string(payload)), int64(len(payload)), nucleussdk.UploadOptions{ObjectKey: "notes/hello.txt", SHA256: checksum})
	if err != nil || object.ID == "" || object.Size != int64(len(payload)) || object.Digest != checksum || object.ObjectKey != "notes/hello.txt" {
		t.Fatalf("Go SDK UploadObject() = %+v, %v", object, err)
	}
	secondPayload := []byte("second object")
	secondObject, err := client.UploadObject(ctx, credentials.AccessToken, bucket.ID, strings.NewReader(string(secondPayload)), int64(len(secondPayload)), nucleussdk.UploadOptions{ObjectKey: "notes/second.txt"})
	if err != nil || secondObject.ID == "" {
		t.Fatalf("Go SDK UploadObject(second) = %+v, %v", secondObject, err)
	}
	objects, err := client.ListObjects(ctx, credentials.AccessToken, bucket.ID, 50, "")
	if err != nil || len(objects.Items) != 2 {
		t.Fatalf("Go SDK ListObjects() = %+v, %v", objects, err)
	}
	objectIterator := client.Objects(ctx, credentials.AccessToken, bucket.ID, 1)
	seenObjects := map[string]bool{}
	for {
		metadata, ok, err := objectIterator.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		seenObjects[metadata.ID] = true
	}
	objectIterator.Close()
	if !seenObjects[object.ID] || !seenObjects[secondObject.ID] || len(seenObjects) != 2 {
		t.Fatalf("Go SDK Objects() yielded %v", seenObjects)
	}
	download, err := client.DownloadObject(ctx, credentials.AccessToken, bucket.ID, object.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(download.Body)
	closeErr := download.Body.Close()
	if err != nil || closeErr != nil || string(got) != string(payload) {
		t.Fatalf("download body=%q read error=%v close error=%v", got, err, closeErr)
	}
	issued, err := client.CreateDownloadURL(ctx, credentials.AccessToken, bucket.ID, object.ID)
	if err != nil || !strings.HasPrefix(issued.URL, origin+"/v1/projects/alpha/storage/signed/") {
		t.Fatalf("Go SDK CreateDownloadURL() = %+v, %v", issued, err)
	}
	policySet, err := client.ListBucketPolicies(ctx, credentials.AccessToken, bucket.ID)
	if err != nil || policySet.Version < 1 {
		t.Fatalf("Go SDK ListBucketPolicies() = %+v, %v", policySet, err)
	}
	policySet, err = client.ReplaceBucketPolicies(ctx, credentials.AccessToken, bucket.ID, policySet.Version, []nucleussdk.BucketPolicyRule{{
		Action: "object.read", Effect: "allow", Expression: json.RawMessage(`{"op":"true"}`),
	}})
	if err != nil || policySet.Version < 2 || len(policySet.Rules) != 1 {
		t.Fatalf("Go SDK ReplaceBucketPolicies() = %+v, %v", policySet, err)
	}
	// Keep the object private under the new policy and verify a different project
	// cannot use its opaque IDs through the same project-bound client.
	if _, err := client.CreateDownloadURL(ctx, credentials.AccessToken, bucket.ID, "another-project-object"); err == nil {
		t.Fatal("Go SDK returned a signed URL for a concealed object")
	}
	if err := client.DeleteObject(ctx, credentials.AccessToken, bucket.ID, object.ID); err == nil {
		t.Fatal("Go SDK DeleteObject succeeded after policy removed object.delete")
	}
	policySet, err = client.ReplaceBucketPolicies(ctx, credentials.AccessToken, bucket.ID, policySet.Version, []nucleussdk.BucketPolicyRule{
		{Action: "object.read", Effect: "allow", Expression: json.RawMessage(`{"op":"true"}`)},
		{Action: "object.delete", Effect: "allow", Expression: json.RawMessage(`{"op":"true"}`)},
	})
	if err != nil {
		t.Fatalf("Go SDK ReplaceBucketPolicies() with delete permission = %+v, %v", policySet, err)
	}
	if err := client.DeleteObject(ctx, credentials.AccessToken, bucket.ID, object.ID); err != nil {
		t.Fatalf("Go SDK DeleteObject() = %v", err)
	}
}
