import { createNodeClient, MemoryTokenProvider } from "@k18labs/nucleus/node";

const db = createNodeClient({
  origin: "https://nucleus.example",
  projectId: "project-id",
  tokens: new MemoryTokenProvider(),
});

const controller = new AbortController();
const realtime = await db.connectRealtime({ signal: controller.signal });
realtime.subscribe({ subscriptionId: "records", collectionId: "collection-id" });
for await (const message of realtime) {
  if (message.type === "subscribed" || message.type === "resync_required") {
    // Load an authorized snapshot at message.event_id, then apply later events.
  } else if (message.type === "event") {
    // Persist event_id with application state to deduplicate at-least-once delivery.
  }
}
