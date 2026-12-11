import { parse, LosslessNumber } from "lossless-json";
import { encodeJSON, segment, signalFor, type Call } from "./http.js";
import type { CallOptions, Filter } from "./types.js";

export interface RealtimeOptions extends CallOptions {
  /** Maximum number of undelivered server messages retained in memory. */
  maxBufferedEvents?: number;
}
export interface SubscribeOptions {
  subscriptionId: string;
  collectionId: string;
  cursor?: RealtimeCursor;
  filter?: Filter;
}
/** A cursor bound to the project and collection where its event ID was received. */
export interface RealtimeCursor {
  projectId: string;
  collectionId: string;
  eventId: string;
}
export type RealtimeMessage =
  | { type: "subscribed"; request_id?: string; subscription_id: string; event_id?: string; sequence?: LosslessNumber }
  | { type: "event"; event_type: string; request_id?: string; subscription_id: string; event_id: string; sequence: LosslessNumber; collection_id: string; resource_id: string; version: LosslessNumber }
  | { type: "pong"; request_id: string }
  | { type: "resync_required"; request_id?: string; subscription_id: string; event_id?: string; sequence?: LosslessNumber }
  | { type: "unsubscribed"; request_id?: string; subscription_id: string }
  | { type: "error"; request_id?: string; subscription_id?: string; code: string; message: string };

export interface RealtimeConnection extends AsyncIterable<RealtimeMessage> {
  subscribe(options: SubscribeOptions): void;
  unsubscribe(subscriptionId: string): void;
  ack(subscriptionId: string, eventId: string): void;
  ping(): void;
  close(): void;
}

type Ticket = { ticket: string; expires_at: string };
type SocketLike = WebSocket;
const validId = (value: string) => !!value && value.length <= 128;
function int64(value: unknown, positive: boolean): LosslessNumber | undefined {
  const token = value instanceof LosslessNumber ? value.toString() :
    typeof value === "number" && Number.isSafeInteger(value) ? String(value) : "";
  if (!/^(0|[1-9]\d*)$/.test(token)) return;
  const number = BigInt(token);
  if (number > 9223372036854775807n || (positive && number === 0n)) return;
  return value instanceof LosslessNumber ? value : new LosslessNumber(token);
}
function isMessage(v: unknown): v is RealtimeMessage {
  if (!v || typeof v !== "object") return false;
  const m = v as Record<string, unknown>;
  const only = (...keys: string[]) => Object.keys(m).every((key) => keys.includes(key));
  switch (m.type) {
    case "subscribed":
    case "resync_required": {
      if (!only("type", "request_id", "subscription_id", "event_id", "sequence") || typeof m.subscription_id !== "string" || !validId(m.subscription_id) || (m.request_id !== undefined && (typeof m.request_id !== "string" || !validId(m.request_id))) || (m.event_id !== undefined && (typeof m.event_id !== "string" || (m.event_id !== "" && !validId(m.event_id))))) return false;
      if (m.sequence !== undefined) {
        const seq = int64(m.sequence, false);
        if (!seq) return false;
        m.sequence = seq;
      }
      return true;
    }
    case "event": {
      const seq = int64(m.sequence, true), version = int64(m.version, true);
      if (!only("type", "event_type", "request_id", "subscription_id", "event_id", "sequence", "collection_id", "resource_id", "version") || typeof m.event_type !== "string" || !m.event_type || typeof m.subscription_id !== "string" || !validId(m.subscription_id) || typeof m.event_id !== "string" || !validId(m.event_id) || !seq || typeof m.collection_id !== "string" || !validId(m.collection_id) || typeof m.resource_id !== "string" || !validId(m.resource_id) || !version || (m.request_id !== undefined && (typeof m.request_id !== "string" || !validId(m.request_id)))) return false;
      m.sequence = seq;
      m.version = version;
      return true;
    }
    case "pong": return only("type", "request_id") && typeof m.request_id === "string" && validId(m.request_id);
    case "unsubscribed": return only("type", "request_id", "subscription_id") && typeof m.subscription_id === "string" && validId(m.subscription_id) && (m.request_id === undefined || (typeof m.request_id === "string" && validId(m.request_id)));
    case "error": return only("type", "request_id", "subscription_id", "code", "message") && typeof m.code === "string" && typeof m.message === "string" && (m.request_id === undefined || (typeof m.request_id === "string" && validId(m.request_id))) && (m.subscription_id === undefined || (typeof m.subscription_id === "string" && validId(m.subscription_id)));
    default: return false;
  }
}

export function realtimeAPI(projectId: string, origin: string, call: Call) {
  return {
    async connectRealtime(options: RealtimeOptions = {}): Promise<RealtimeConnection> {
      const max = options.maxBufferedEvents ?? 128;
      if (!Number.isSafeInteger(max) || max < 1 || max > 4096)
        throw new RangeError("maxBufferedEvents must be 1 through 4096.");
      const signal = signalFor(options);
      const ticket = await call<Ticket>({
        path: "/v1/projects/" + segment(projectId) + "/realtime/tickets",
        method: "POST",
        signal,
      });
      signal.throwIfAborted();
      if (!ticket || typeof ticket.ticket !== "string" || !ticket.ticket || ticket.ticket.length > 512)
        throw new TypeError("The server returned an invalid realtime ticket.");
      const Socket = globalThis.WebSocket;
      if (typeof Socket !== "function") throw new Error("Native WebSocket is unavailable.");
      const wsOrigin = new URL(origin);
      wsOrigin.protocol = wsOrigin.protocol === "https:" ? "wss:" : "ws:";
      const socket: SocketLike = new Socket(wsOrigin.origin + "/v1/realtime", ["nucleus.v1", "nucleus.auth." + ticket.ticket]);
      const queue: RealtimeMessage[] = [];
      const waiters: Array<{ resolve: (value: IteratorResult<RealtimeMessage>) => void; reject: (reason: unknown) => void }> = [];
      const seen = new Set<string>();
      let request = 0, ended = false, failure: Error | undefined;
      const safeClose = (code = 1000, reason = "") => {
        try { socket.close(code, reason); }
        catch { try { socket.close(); } catch { /* The socket may already be closing. */ } }
      };
      const finish = (error?: Error) => {
        if (ended) return;
        ended = true;
        failure = error;
        for (const waiter of waiters.splice(0)) error ? waiter.reject(error) : waiter.resolve({ done: true, value: undefined });
      };
      const fail = (message: string) => {
        const error = new Error(message);
        finish(error);
        safeClose(4002, "invalid realtime message");
      };
      const abortBeforeOpen = () => {
        const callerCancelled = options.signal?.aborted === true;
        finish(callerCancelled ? undefined : new Error("Realtime connection timed out."));
        safeClose(4001, "realtime setup ended");
      };
      signal.addEventListener("abort", abortBeforeOpen, { once: true });
      let removeAbort = () => signal.removeEventListener("abort", abortBeforeOpen);
      socket.addEventListener("close", () => { removeAbort(); finish(); }, { once: true });
      socket.addEventListener("error", () => { removeAbort(); finish(new Error("Realtime connection failed.")); safeClose(); }, { once: true });
      socket.addEventListener("message", (event) => {
        if (ended) return;
        let message: unknown;
        try {
          if (typeof event.data !== "string" || new TextEncoder().encode(event.data).length > 16_384) throw new Error();
          message = parse(event.data);
        } catch { fail("The server sent an invalid realtime message."); return; }
        if (!isMessage(message)) { fail("The server sent an unknown or malformed realtime message."); return; }
        if (message.type === "event") {
          const dedupeKey = message.subscription_id + "\0" + message.event_id;
          if (seen.has(dedupeKey)) return;
          seen.add(dedupeKey);
          if (seen.size > max * 4) seen.delete(seen.values().next().value!);
        }
        const waiter = waiters.shift();
        if (waiter) waiter.resolve({ done: false, value: message });
        else if (queue.length < max) queue.push(message);
        else fail("Realtime event buffer is full; reconnect and resynchronize.");
      });
      if (signal.aborted) abortBeforeOpen();
      await new Promise<void>((resolve, reject) => {
        if (ended) { reject(options.signal?.reason ?? failure ?? new Error("Realtime connection closed.")); return; }
        const opened = () => {
          cleanup();
          if (socket.protocol !== "nucleus.v1") { fail("The server did not negotiate nucleus.v1."); reject(failure); }
          else {
            signal.removeEventListener("abort", abortBeforeOpen);
            removeAbort = () => options.signal?.removeEventListener("abort", onAbort);
            options.signal?.addEventListener("abort", onAbort, { once: true });
            if (options.signal?.aborted) onAbort();
            if (ended) reject(options.signal?.reason ?? failure ?? new Error("Realtime connection closed."));
            else resolve();
          }
        };
        const closed = () => { cleanup(); reject(failure ?? new Error("Realtime connection closed before opening.")); };
        const cleanup = () => { socket.removeEventListener("open", opened); socket.removeEventListener("close", closed); };
        socket.addEventListener("open", opened, { once: true });
        socket.addEventListener("close", closed, { once: true });
      });
      function onAbort() { safeClose(1000, "cancelled"); finish(); }
      const send = (value: object) => {
        if (ended || socket.readyState !== Socket.OPEN) throw new Error("Realtime connection is closed.");
        socket.send(encodeJSON(value));
      };
      const nextRequest = () => String(++request);
      const connection: RealtimeConnection = {
        subscribe(value) {
          const cursor = value.cursor;
          if (!validId(value.subscriptionId) || !validId(value.collectionId) || (cursor !== undefined && (typeof cursor !== "object" || cursor === null || Object.keys(cursor).some((key) => !["projectId", "collectionId", "eventId"].includes(key)) || cursor.projectId !== projectId || cursor.collectionId !== value.collectionId || typeof cursor.eventId !== "string" || cursor.eventId.length > 64))) throw new TypeError("Invalid realtime subscription ID or cursor scope.");
          send({ type: "subscribe", request_id: nextRequest(), subscription_id: value.subscriptionId, collection_id: value.collectionId, ...(cursor !== undefined ? { cursor: cursor.eventId } : {}), ...(value.filter ? { filter: value.filter } : {}) });
        },
        unsubscribe(subscriptionId) {
          if (!validId(subscriptionId)) throw new TypeError("Invalid subscription ID.");
          send({ type: "unsubscribe", request_id: nextRequest(), subscription_id: subscriptionId });
        },
        ack(subscriptionId, eventId) {
          if (!validId(subscriptionId) || !validId(eventId)) throw new TypeError("Invalid acknowledgement ID.");
          send({ type: "ack", request_id: nextRequest(), subscription_id: subscriptionId, event_id: eventId });
        },
        ping() { send({ type: "ping", request_id: nextRequest() }); },
        close() { removeAbort(); safeClose(1000, "client closed"); finish(); },
        [Symbol.asyncIterator]() {
          return { next: () => {
            if (queue.length) return Promise.resolve({ done: false, value: queue.shift()! });
            if (failure) return Promise.reject(failure);
            if (ended) return Promise.resolve({ done: true, value: undefined });
            return new Promise((resolve, reject) => waiters.push({ resolve, reject }));
          } };
        },
      };
      return connection;
    },
  };
}
