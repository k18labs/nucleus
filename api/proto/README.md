# Nucleus v1 gRPC

The listener configured by `server.grpc_listen` serves the AuthService, DatabaseService, StorageService, FunctionService, SecretService and AdminService methods declared in [database.proto](nucleus/v1/database.proto). FunctionService exposes bounded project-scoped metadata and immutable revision management only; it has no invocation method. SecretService lists metadata and accepts new values for create/rotation, but never returns a value. Value writes and revocation require `secret.manage` and recent password verification. Revocation hides metadata and prevents future versions while retaining encrypted history. Supply `project_id` for project-scoped calls. Platform operations and membership-based project discovery omit it. The listener uses the REST certificate and key. Cleartext requires a loopback address.

## Credentials and request limits

Send exactly one `authorization` metadata entry. For Login and OperatorLogin, use `Basic <base64(email:password)>`. User Login returns credentials; OperatorLogin returns either credentials or a `Credentials` message with `mfa_required`, `mfa_enrollment_required`, `login_challenge`, and `login_challenge_expires_at` populated while ordinary token fields remain empty. CompleteOperatorLogin verifies a TOTP or one-time recovery code for an active factor. BeginOperatorEnrollment returns a provisioning URI for an enrollment challenge; CompleteOperatorEnrollment confirms its TOTP and returns credentials with one-time recovery codes. Challenge tokens are short-lived bearer-like secrets and must not be logged. For Refresh and OperatorRefresh, use `Bearer <refresh_token>`. CompleteInvitation uses a one-time invitation bearer plus one `nucleus-password-bin` entry containing the new password. All other methods require `Bearer <access_token>`, except the operator challenge completion and enrollment methods, which use their short-lived challenge token in the request. StepUp additionally requires one `nucleus-password-bin` entry with the current password. Legacy OperatorStepUp fails closed; use OperatorStepUpWithMFA with the current password and TOTP or recovery code. Logout requires the user session's original project ID and works even when the user has no current role. Refresh clears both recent-password and MFA proof timestamps. Cookie metadata is rejected. Login and factor proof attempts from one TCP peer share separate five-attempt-per-minute budgets across REST and gRPC. The application returns a generated `x-request-id` response header and gRPC status codes for dispatched calls. HTTP/2 framing, message decoding, and message-size errors can occur before dispatch.

The server caps a unary protobuf message at `limits.request_bytes`, the incoming HTTP/2 header list at 16 KiB, and dispatched calls at 30 seconds. Clients can request shorter deadlines. For large list responses, choose a smaller page size or configure the client's maximum receive size for the expected page.

## Function metadata

FunctionService create, revision, and activation methods require `function.manage` and a current password proof. The server stores at most 700 KiB per artifact, 16 MiB of artifacts and 50 functions per project, and 100 revisions per function. Revision list responses include the digest and manifest but never the artifact bytes. Uploaded data is only checked for its bounded size and Wasm magic/version header; full module decoding and import checks are deferred to isolated execution work. No function invocation or secret access RPC is available.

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

## Operator recovery codes

CompleteOperatorEnrollment returns ten one-time recovery codes with credentials after successful enrollment. RegenerateOperatorRecoveryCodes requires an operator access token, the current password in nucleus-password-bin metadata, and a TOTP or unused recovery code in the request. Regeneration invalidates the previous set atomically. Store the returned codes in an operator-controlled recovery location; they cannot be retrieved later.
