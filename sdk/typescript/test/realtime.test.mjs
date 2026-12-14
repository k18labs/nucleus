import test from "node:test";
import assert from "node:assert/strict";
import { createNodeClient, MemoryTokenProvider } from "../dist/node.js";
import { createBrowserClient } from "../dist/browser.js";
import { LosslessNumber } from "../dist/index.js";

const credentials = {
  access_token: "access",
  refresh_token: "refresh",
  token_type: "Bearer",
  access_expires_at: "2099-01-01T00:00:00Z",
  refresh_expires_at: "2099-01-02T00:00:00Z",
};

class FakeSocket extends EventTarget {
  static instances = [];
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  readyState = FakeSocket.CONNECTING;
  sent = [];
  sentRaw = [];
  static autoOpen = true;
  constructor(url, protocols) {
    super();
    Object.defineProperty(this, "url", { value: url });
    this.protocols = protocols;
    FakeSocket.instances.push(this);
    if (FakeSocket.autoOpen) queueMicrotask(() => {
      if (this.readyState !== FakeSocket.CONNECTING) return;
      this.readyState = FakeSocket.OPEN;
      Object.defineProperty(this, "protocol", { value: "nucleus.v1" });
      this.dispatchEvent(new Event("open"));
    });
  }
  send(value) { this.sentRaw.push(value); this.sent.push(JSON.parse(value)); }
  close(code = 1000, reason = "") {
    if (code !== 1000 && (code < 3000 || code > 4999)) throw new DOMException("Invalid access code", "InvalidAccessError");
    if (new TextEncoder().encode(reason).length > 123) throw new DOMException("Invalid reason", "SyntaxError");
    this.readyState = FakeSocket.CLOSED;
    this.dispatchEvent(new Event("close"));
  }
  message(value) {
    const event = new Event("message");
    Object.defineProperty(event, "data", { value: typeof value === "string" ? value : JSON.stringify(value) });
    this.dispatchEvent(event);
  }
}

function setup(t, ticketResponse = () => Response.json({ ticket: "ticket-secret", expires_at: "2099-01-01T00:00:30Z" })) {
  FakeSocket.instances = [];
  const nativeSocket = globalThis.WebSocket;
  globalThis.WebSocket = FakeSocket;
  t.after(() => { globalThis.WebSocket = nativeSocket; });
  const client = createNodeClient({
    origin: "https://nucleus.example",
    projectId: "project one",
    tokens: new MemoryTokenProvider(),
  });
  t.mock.method(globalThis, "fetch", async (url, init) => {
    if (new URL(url).pathname.endsWith("/auth/login")) return Response.json(credentials);
    assert.equal(init.method, "POST");
    assert.equal(init.headers.get("authorization"), "Bearer access");
    assert.equal(init.cache, "no-store");
    assert.equal(new URL(url).pathname, "/v1/projects/project%20one/realtime/tickets");
    return ticketResponse(url, init);
  });
  return client;
}

test("connectRealtime gets a scoped ticket and offers only the protocol credentials", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  assert.equal(socket.url, "wss://nucleus.example/v1/realtime");
  assert.deepEqual(socket.protocols, ["nucleus.v1", "nucleus.auth.ticket-secret"]);
  assert.equal(socket.protocol, "nucleus.v1");
  connection.subscribe({ subscriptionId: "s", collectionId: "c", cursor: { projectId: "project one", collectionId: "c", eventId: "event-1" } });
  connection.unsubscribe("s");
  connection.ack("s", "event-1");
  connection.ping();
  assert.deepEqual(socket.sent, [
    { type: "subscribe", request_id: "1", subscription_id: "s", collection_id: "c", cursor: "event-1" },
    { type: "unsubscribe", request_id: "2", subscription_id: "s" },
    { type: "ack", request_id: "3", subscription_id: "s", event_id: "event-1" },
    { type: "ping", request_id: "4" },
  ]);
  connection.close();
});

test("browser realtime uses the selected same-origin session and Origin-bound URL", async (t) => {
  FakeSocket.instances = [];
  const oldLocation = Object.getOwnPropertyDescriptor(globalThis, "location");
  Object.defineProperty(globalThis, "location", { value: { origin: "https://nucleus.example" }, configurable: true });
  const nativeSocket = globalThis.WebSocket;
  globalThis.WebSocket = FakeSocket;
  t.after(() => {
    globalThis.WebSocket = nativeSocket;
    if (oldLocation) Object.defineProperty(globalThis, "location", oldLocation);
    else delete globalThis.location;
  });
  const client = createBrowserClient({ projectId: "p" });
  t.mock.method(globalThis, "fetch", async (url, init) => {
    const path = new URL(url).pathname;
    assert.equal(init.credentials, "same-origin");
    if (path === "/v1/auth/browser/csrf") return Response.json({ project_id: "p", session_id: "session", csrf_token: "csrf", access_current: true });
    assert.equal(init.headers.get("x-nucleus-session"), "session");
    assert.equal(path, "/v1/projects/p/realtime/tickets");
    return Response.json({ ticket: "browser-ticket", expires_at: "2099-01-01T00:00:30Z" });
  });
  assert.equal(await client.restore(), true);
  const connection = await client.connectRealtime();
  assert.equal(FakeSocket.instances[0].url, "wss://nucleus.example/v1/realtime");
  connection.close();
});

test("connectRealtime cancels ticket acquisition and does not open a socket", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const controller = new AbortController();
  controller.abort(new Error("cancelled"));
  await assert.rejects(client.connectRealtime({ signal: controller.signal }));
  assert.equal(FakeSocket.instances.length, 0);
});

test("aborting an open realtime connection closes its socket", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const controller = new AbortController();
  const connection = await client.connectRealtime({ signal: controller.signal });
  controller.abort(new Error("cancelled"));
  assert.equal(FakeSocket.instances[0].readyState, FakeSocket.CLOSED);
  assert.deepEqual(await connection[Symbol.asyncIterator]().next(), { done: true, value: undefined });
});

test("realtime events are deduplicated and resync is caller-visible", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime({ maxBufferedEvents: 2 });
  const socket = FakeSocket.instances[0];
  const event = { type: "event", event_type: "record.created", subscription_id: "s", event_id: "e", sequence: 1, collection_id: "c", resource_id: "r", version: 1 };
  socket.message(event);
  socket.message(event);
  socket.message({ type: "resync_required", subscription_id: "s", event_id: "watermark", sequence: 2 });
  socket.close();
  const values = [];
  for await (const value of connection) values.push(value);
  assert.equal(values.length, 2);
  assert.equal(values[0].type, "event");
  assert.equal(values[1].type, "resync_required");
  connection.close();
});

test("exact server response frames, optional watermarks, and policy errors remain readable", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime({ maxBufferedEvents: 8 });
  const socket = FakeSocket.instances[0];
  socket.message({ type: "subscribed", request_id: "r1", subscription_id: "s1", event_id: "watermark", sequence: 12 });
  socket.message({ type: "subscribed", request_id: "r2", subscription_id: "s2" });
  socket.message({ type: "resync_required", request_id: "r3", subscription_id: "s3" });
  socket.message({ type: "unsubscribed", request_id: "r4", subscription_id: "s4" });
  socket.message({ type: "error", request_id: "r5", subscription_id: "s5", code: "permission_denied", message: "subscription access changed" });
  socket.close();
  const messages = [];
  for await (const message of connection) messages.push(message);
  assert.deepEqual(messages.map(({ type }) => type), ["subscribed", "subscribed", "resync_required", "unsubscribed", "error"]);
  assert.equal(messages[1].event_id, undefined);
  assert.equal(messages[2].sequence, undefined);
  assert.equal(messages[4].subscription_id, "s5");
  assert.equal(socket.readyState, FakeSocket.CLOSED);
});

test("realtime cursors require matching project and collection scopes", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  assert.throws(() => connection.subscribe({ subscriptionId: "s1", collectionId: "c1", cursor: "raw-event-id" }), /cursor/);
  assert.throws(() => connection.subscribe({ subscriptionId: "s2", collectionId: "c1", cursor: { projectId: "other-project", collectionId: "c1", eventId: "event-id" } }), /cursor/);
  assert.throws(() => connection.subscribe({ subscriptionId: "s3", collectionId: "c2", cursor: { projectId: "project one", collectionId: "c1", eventId: "event-id" } }), /cursor/);
  assert.equal(socket.sent.length, 0);
  connection.close();
});

test("same-scope and empty-watermark cursors serialize as wire event IDs", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  connection.subscribe({ subscriptionId: "s1", collectionId: "c1", cursor: { projectId: "project one", collectionId: "c1", eventId: "opaque-event" } });
  connection.subscribe({ subscriptionId: "s2", collectionId: "c1", cursor: { projectId: "project one", collectionId: "c1", eventId: "" } });
  assert.deepEqual(socket.sent, [
    { type: "subscribe", request_id: "1", subscription_id: "s1", collection_id: "c1", cursor: "opaque-event" },
    { type: "subscribe", request_id: "2", subscription_id: "s2", collection_id: "c1", cursor: "" },
  ]);
  connection.close();
});

test("a full bounded queue closes with an explicit resynchronization error", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime({ maxBufferedEvents: 1 });
  const socket = FakeSocket.instances[0];
  const event = (id) => ({ type: "event", event_type: "record.updated", subscription_id: "s", event_id: id, sequence: 1, collection_id: "c", resource_id: "r", version: 1 });
  socket.message(event("one"));
  socket.message(event("two"));
  const iterator = connection[Symbol.asyncIterator]();
  assert.equal((await iterator.next()).value.event_id, "one");
  await assert.rejects(iterator.next(), /buffer is full/);
  assert.equal(socket.readyState, FakeSocket.CLOSED);
});

test("malformed and unknown server envelopes fail safely", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  socket.message({ type: "private_payload", data: "secret" });
  await assert.rejects(connection[Symbol.asyncIterator]().next(), /unknown or malformed/);
  assert.equal(socket.readyState, FakeSocket.CLOSED);
});

test("realtime sequence and version values preserve int64 precision", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  socket.message('{"type":"event","event_type":"record.updated","subscription_id":"s","event_id":"e","sequence":9223372036854775807,"collection_id":"c","resource_id":"r","version":9223372036854775807}');
  const result = await connection[Symbol.asyncIterator]().next();
  assert.equal(result.value.sequence.toString(), "9223372036854775807");
  assert.equal(result.value.version.toString(), "9223372036854775807");
  connection.close();
});

test("resync_required sequence is exposed as a lossless int64", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  socket.message('{"type":"resync_required","subscription_id":"s","sequence":9223372036854775807}');
  const message = (await connection[Symbol.asyncIterator]().next()).value;
  assert.equal(message.type, "resync_required");
  assert.ok(message.sequence instanceof LosslessNumber);
  assert.equal(message.sequence.toString(), "9223372036854775807");
  connection.close();
});

test("pong request IDs must be strings", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  socket.message({ type: "pong", request_id: 7 });
  await assert.rejects(connection[Symbol.asyncIterator]().next(), /malformed/);
});

test("realtime filters serialize bigint as an exact JSON integer", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  const socket = FakeSocket.instances[0];
  connection.subscribe({ subscriptionId: "s", collectionId: "c", filter: { op: "eq", field: "record.n", value: { kind: "integer", integer: 9223372036854775807n } } });
  assert.match(socket.sentRaw[0], /"integer":9223372036854775807/);
  connection.close();
});

test("connection timeout covers stalled WebSocket negotiation", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  FakeSocket.autoOpen = false;
  t.after(() => { FakeSocket.autoOpen = true; });
  await assert.rejects(client.connectRealtime({ timeoutMs: 20 }), /abort|timed out/i);
  assert.equal(FakeSocket.instances[0].readyState, FakeSocket.CLOSED);
});

test("reconnect uses a fresh ticket and does not replay subscriptions", async (t) => {
  const client = setup(t);
  await client.login("a@example.test", "pw");
  const first = await client.connectRealtime();
  first.subscribe({ subscriptionId: "s", collectionId: "c" });
  first.close();
  const second = await client.connectRealtime();
  assert.equal(FakeSocket.instances.length, 2);
  assert.equal(FakeSocket.instances[0].sent.length, 1);
  assert.equal(FakeSocket.instances[1].sent.length, 0);
  second.close();
});

test("ticket acquisition refreshes expired credentials through the shared client lifecycle", async (t) => {
  FakeSocket.instances = [];
  const nativeSocket = globalThis.WebSocket;
  globalThis.WebSocket = FakeSocket;
  t.after(() => { globalThis.WebSocket = nativeSocket; });
  const client = createNodeClient({ origin: "https://nucleus.example", projectId: "p", tokens: new MemoryTokenProvider() });
  let ticketAuth;
  t.mock.method(globalThis, "fetch", async (url, init) => {
    const path = new URL(url).pathname;
    if (path.endsWith("/auth/login")) return Response.json({ ...credentials, access_expires_at: "2000-01-01T00:00:00Z" });
    if (path.endsWith("/auth/refresh")) return Response.json({ ...credentials, access_token: "fresh-access" });
    ticketAuth = init.headers.get("authorization");
    return Response.json({ ticket: "fresh-ticket", expires_at: "2099-01-01T00:00:30Z" });
  });
  await client.login("a@example.test", "pw");
  const connection = await client.connectRealtime();
  assert.equal(ticketAuth, "Bearer fresh-access");
  assert.deepEqual(FakeSocket.instances[0].protocols, ["nucleus.v1", "nucleus.auth.fresh-ticket"]);
  connection.close();
});

test("a revoked session prevents ticket use and socket creation", async (t) => {
  let revoked = false;
  const client = setup(t, () => revoked
    ? Response.json({ code: "UNAUTHENTICATED", message: "Sign in." }, { status: 401 })
    : Response.json({ ticket: "ticket-secret", expires_at: "2099-01-01T00:00:30Z" }));
  await client.login("a@example.test", "pw");
  revoked = true;
  await assert.rejects(client.connectRealtime(), /Sign in/);
  assert.equal(FakeSocket.instances.length, 0);
});
