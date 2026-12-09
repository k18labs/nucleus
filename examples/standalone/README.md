# First project and application user

1. From the repository root, run `go run ./cmd/nucleus init` and `go run ./cmd/nucleus operator enroll --email owner@example.test` in an interactive terminal. Choose and confirm your own password. Run `go run ./cmd/nucleus serve`.
2. Open `http://localhost:8080/console/` on the server and sign in as **Platform operator**. Choose **Create project** or adopt the reserved Starter Project. Local `nucleus doctor --config nucleus.toml` prints its ID. Record the selected project ID.
3. In **Authentication**, choose **Invite user**. Give the invitation link privately to that user. They choose their password on the invitation page. Refresh **Users** and grant the verified user the **application user** role. Their credentials work only in that project.
4. In **Database**, create a collection called **Observations** with an integer field called **count**. Copy the collection ID. For a disposable project where every application user should access every observation, select each required policy action (`record.read` and `record.write`) and save the rule below. This example gives project members with those permissions access to all rows in this collection. Choose narrower conditions for per-user data.

```json
[{"effect":"allow","expression":{"op":"true"}}]
```

5. Use the project user's credentials in the SDK application. Supply its project ID, collection ID, email and password to the following code. Keep the token provider scoped to that single user. The [SDK guide](../../sdk/typescript/README.md) explains local package installation.

```ts
import { createNodeClient, MemoryTokenProvider } from "@k18labs/nucleus/node";

const api = createNodeClient({
  origin: "http://localhost:8080",
  projectId,
  tokens: new MemoryTokenProvider()
});
await api.login(email, password);
try {
  const created = await api.createRecord(collectionId, { count: 42n });
  const row = await api.getRecord(collectionId, created.id);
  console.log(row.id, row.data.count?.toString());
} finally {
  await api.logout();
}
```

The same record is available over `GET /v1/projects/{project_id}/collections/{collection_id}/records/{record_id}` and `nucleus.v1.DatabaseService/GetRecord`. Both require the project's access credential and the applicable read policy.
