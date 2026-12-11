import { createBrowserClient } from "@k18labs/nucleus/browser";
import { createNodeClient, MemoryTokenProvider } from "@k18labs/nucleus/node";
import {
  LosslessNumber,
  type CollectionSchemaInput,
  type ErrorCode,
  type Filter,
  type ProjectClient,
  type RealtimeCursor,
  type RealtimeMessage,
} from "@k18labs/nucleus";
import type { paths } from "@k18labs/nucleus/openapi";
import {
  protobufPackage,
  type Record as ProtoRecord,
} from "@k18labs/nucleus/protobuf";

type GetRecord =
  paths["/v1/projects/{project_id}/collections/{id}/records/{record_id}"]["get"];
const schema: CollectionSchemaInput = {
  fields: {
    count: { type: "integer", minimum: -9223372036854775808n },
    price: { type: "decimal", precision: 8, scale: 4 },
  },
};
const filter: Filter = {
  op: "eq",
  field: "record.count",
  value: { kind: "integer", integer: 9223372036854775807n },
};
const client = createNodeClient({
  origin: "https://example.test",
  projectId: "p",
  tokens: new MemoryTokenProvider(),
});
const database: ProjectClient = client;
type BrowserProjectClient = ReturnType<typeof createBrowserClient>;
type BrowserHasSecretManagement = BrowserProjectClient extends { listSecrets: (...args: never[]) => unknown } ? true : false;
const browserHasSecretManagement: BrowserHasSecretManagement = false;
type BrowserHasSecretRevocation = BrowserProjectClient extends { revokeSecret: (...args: never[]) => unknown } ? true : false;
const browserHasSecretRevocation: BrowserHasSecretRevocation = false;
type BrowserHasRealtime = BrowserProjectClient extends { connectRealtime: (...args: never[]) => unknown } ? true : false;
const browserHasRealtime: BrowserHasRealtime = true;
type BrowserHasFunctionManagement = BrowserProjectClient extends { createFunction: (...args: never[]) => unknown } ? true : false;
const browserHasFunctionManagement: BrowserHasFunctionManagement = false;
type BrowserHasFunctionListing = BrowserProjectClient extends { listFunctionRevisions: (...args: never[]) => unknown } ? true : false;
const browserHasFunctionListing: BrowserHasFunctionListing = false;
type ResyncSequence = Extract<RealtimeMessage, { type: "resync_required" }>["sequence"];
const losslessResyncSequence: ResyncSequence = new LosslessNumber("1");
async function example() {
  const row = await database.getRecord<{ price: LosslessNumber }>("c", "r");
  await database.updateRecord("c", "r", row.version, { price: row.data.price });
  await database.createCollection("records", schema);
  await database.listRecords("c", { filter });
  for await (const secret of client.secrets({ limit: 20 })) {
    void secret.id;
  }
  const realtime = await client.connectRealtime({ maxBufferedEvents: 16 });
  const cursor: RealtimeCursor = { projectId: "p", collectionId: "c", eventId: "" };
  realtime.subscribe({ subscriptionId: "s", collectionId: "c", cursor });
  realtime.ack("s", "event-id");
  realtime.ping();
  realtime.close();
  void browserHasRealtime;
  void browserHasFunctionManagement;
  void browserHasFunctionListing;
  void losslessResyncSequence;
}
const proto: Pick<ProtoRecord, "version" | "dataJson"> = {
  version: 9223372036854775807n,
  dataJson: new Uint8Array(),
};
const operationId: keyof GetRecord = "responses";
const knownErrorCode: ErrorCode = "PERMISSION_DENIED";
const futureErrorCode: ErrorCode = "FUTURE_SERVER_ERROR";
if (
  typeof createBrowserClient !== "function" ||
  typeof example !== "function" ||
  !operationId ||
  !knownErrorCode ||
  !futureErrorCode ||
  !proto.version ||
  browserHasSecretManagement ||
  browserHasSecretRevocation ||
  browserHasFunctionManagement ||
  browserHasFunctionListing ||
  protobufPackage !== "nucleus.v1" ||
  new LosslessNumber("1.2500").toString() !== "1.2500"
)
  throw new Error("Invalid package import.");
