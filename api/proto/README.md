# Nucleus v1 gRPC

The listener configured by `server.grpc_listen` serves the AuthService, DatabaseService, StorageService and AdminService methods declared in [database.proto](nucleus/v1/database.proto). Supply `project_id` for project-scoped calls. Platform operations and membership-based project discovery omit it. The listener uses the REST certificate and key. Cleartext requires a loopback address.

## Credentials and request limits

Send exactly one `authorization` metadata entry. For Login and OperatorLogin, use `Basic <base64(email:password)>`. For Refresh and OperatorRefresh, use `Bearer <refresh_token>`. CompleteInvitation uses a one-time invitation bearer plus one `nucleus-password-bin` entry containing the new password. All other methods require `Bearer <access_token>`. StepUp and OperatorStepUp additionally require one `nucleus-password-bin` with the current password. StepUp checks the project user on the current session. OperatorStepUp checks the current platform account. Logout requires the user session's original project ID and works even when the user has no current role. Rotation clears the five-minute password proof. Cookie metadata is rejected. Login attempts from one TCP peer IP share the REST login budget. The application returns a generated `x-request-id` response header and gRPC status codes for dispatched calls. HTTP/2 framing, message decoding, and message-size errors can occur before dispatch.

The server caps a unary protobuf message at `limits.request_bytes`, the incoming HTTP/2 header list at 16 KiB, and dispatched calls at 30 seconds. Clients can request shorter deadlines. For large list responses, choose a smaller page size or configure the client's maximum receive size for the expected page.

## Object storage

`StorageService.CreateUpload` reserves the declared total size and returns an opaque upload ID. `CompleteUpload` is client-streaming: send exactly one `start` frame first, including the reservation ID, project and bucket; then send bounded non-empty `chunk` frames and half-close the stream. The server verifies the complete size and optional raw 32-byte SHA-256 before exposing the object. Disconnects and mismatched data fail the upload. A caller must be authorized before the server consumes chunk frames.

`GetObject` is server-streaming. The first frame contains object metadata and later frames contain byte chunks. Object content type is always `application/octet-stream`; clients should not infer safety from the display-only object key. `CreateDownloadURL` issues a private, short-lived REST capability for clients that need an HTTP download. Bucket policy replacement uses an expected policy version and requires recent password verification on the same project session.

## Dynamic data and pagination

The `schema_json`, `data_json`, and `filter_json` byte fields carry UTF-8 JSON using the REST collection schema, record object, and typed filter AST. These fields preserve the original numeric values, including 64-bit integers. Timestamp fields outside dynamic data use `google.protobuf.Timestamp`. Mutations of existing records require a positive `expected_version`. Lists default to 50 rows and cap at 200. Resume with the returned `next_cursor` and the same project, principal, resource, filter bytes, and limit.

## Regenerating Go sources

Install the [protoc v36.2 release](https://github.com/protocolbuffers/protobuf/releases/tag/v36.2) for your platform. Keep its bundled `include` directory next to `bin` and add `bin` to PATH. Install the pinned Go plugins and add the Go binary directory to PATH.

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
```

From the repository root run the version-checking PowerShell script.

```powershell
./api/proto/generate.ps1
```

The equivalent compiler command from `api/proto` is

```sh
protoc -I . --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative nucleus/v1/database.proto
```

The checked-in runtime pins are gRPC-Go v1.85.0 and protobuf Go v1.36.12. To verify regeneration, run `git diff --exit-code -- api/proto/nucleus/v1`.
