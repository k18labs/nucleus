import { parse, stringify } from "lossless-json";
import { NucleusError, type CallOptions, type ErrorCode } from "./types.js";

export function encodeJSON(value: unknown): string {
  const json = stringify(value, (_, v) => {
    if (
      typeof v === "number" &&
      (!Number.isFinite(v) || (Number.isInteger(v) && !Number.isSafeInteger(v)))
    ) {
      throw new RangeError(
        "Use bigint or LosslessNumber for exact large numbers.",
      );
    }
    return v;
  });
  if (json === undefined) throw new TypeError("Expected a JSON value.");
  return json;
}
export function signalFor({
  signal,
  timeoutMs = 30_000,
}: CallOptions = {}): AbortSignal {
  if (
    !Number.isSafeInteger(timeoutMs) ||
    timeoutMs < 1 ||
    timeoutMs > 2_147_483_647
  )
    throw new RangeError("Invalid timeoutMs.");
  signal?.throwIfAborted();
  const deadline = AbortSignal.timeout(timeoutMs);
  return signal ? AbortSignal.any([signal, deadline]) : deadline;
}
export function segment(id: string): string {
  if (!id || id === "." || id === "..")
    throw new TypeError("A resource ID is required.");
  return encodeURIComponent(id);
}

const rfc8187AttrChar = (byte: number) =>
  (byte >= 0x30 && byte <= 0x39) ||
  (byte >= 0x41 && byte <= 0x5a) ||
  (byte >= 0x61 && byte <= 0x7a) ||
  "!#$&+-.^_`|~".includes(String.fromCharCode(byte));

export function encodeRFC8187(value: string): string {
  for (const character of value) {
    const point = character.codePointAt(0)!;
    if (point >= 0xd800 && point <= 0xdfff)
      throw new TypeError("Object key must be valid Unicode.");
  }
  let encoded = "UTF-8''";
  for (const byte of new TextEncoder().encode(value)) {
    encoded += rfc8187AttrChar(byte)
      ? String.fromCharCode(byte)
      : "%" + byte.toString(16).toUpperCase().padStart(2, "0");
  }
  return encoded;
}

export type Method = "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
export type Request = {
  path: string;
  method: Method;
  signal: AbortSignal;
  body?: unknown;
  rawBody?: boolean;
  responseType?: "json" | "blob";
  headers?: Record<string, string>;
};
export type Call = <T>(request: Request) => Promise<T>;
function abortableDelay(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    signal.throwIfAborted();
    const aborted = () => {
      clearTimeout(timer);
      reject(signal.reason);
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", aborted);
      resolve();
    }, ms);
    signal.addEventListener("abort", aborted, { once: true });
  });
}
export function transport(origin: string, browser: boolean): Call {
  return async <T>({
    path,
    method,
    signal,
    body,
    rawBody,
    responseType,
    headers: extra,
  }: Request): Promise<T> => {
    const url = new URL(path, origin);
    if (url.origin !== origin || !url.pathname.startsWith("/v1/"))
      throw new TypeError("Invalid nucleus URL.");
    const headers = new Headers(extra);
    const raw =
      body === undefined
        ? undefined
        : rawBody
          ? (body as BodyInit)
          : encodeJSON(body);
    if (raw !== undefined && !rawBody)
      headers.set("Content-Type", "application/json");
    const init: RequestInit & { duplex?: "half" } = {
      method,
      headers,
      body: raw,
      signal,
      redirect: "error",
      cache: "no-store",
      credentials: browser ? "same-origin" : "omit",
      mode: "same-origin",
    };
    if (rawBody && body instanceof ReadableStream) init.duplex = "half";
    for (let attempt = 0; ; attempt++) {
      signal.throwIfAborted();
      const retry = method === "GET" && attempt === 0;
      let res: Response;
      try {
        res = await fetch(url, init);
      } catch (error) {
        signal.throwIfAborted();
        if (!retry || !(error instanceof TypeError)) throw error;
        await abortableDelay(100, signal);
        continue;
      }
      if (
        retry &&
        (res.status === 502 || res.status === 503 || res.status === 504)
      ) {
        const header = res.headers.get("Retry-After");
        const delay =
          header === null
            ? 100
            : /^\d+$/.test(header)
              ? Number(header) * 1000
              : Date.parse(header) - Date.now();
        if (Number.isFinite(delay) && delay <= 1000) {
          await res.body?.cancel();
          await abortableDelay(Math.max(0, delay), signal);
          continue;
        }
      }
      if (res.status === 204) return undefined as T;
      const id = res.headers.get("X-Request-ID") ?? undefined;
      if (responseType === "blob" && res.ok) return (await res.blob()) as T;
      const rawBody = await res.text();
      signal.throwIfAborted();
      let result: unknown;
      try {
        result = parse(rawBody);
      } catch {
        throw new NucleusError(
          res.status,
          res.ok ? "INVALID_RESPONSE" : "HTTP_ERROR",
          "The server returned an invalid response.",
          id,
        );
      }
      if (!res.ok) {
        const failure = result as {
          code?: ErrorCode;
          message?: string;
          request_id?: string;
        } | null;
        throw new NucleusError(
          res.status,
          failure?.code ?? "HTTP_ERROR",
          failure?.message ?? "Request failed.",
          failure?.request_id ?? id,
        );
      }
      return result as T;
    }
  };
}

export function originOf(input: string) {
  const u = new URL(input);
  const loopback =
    u.hostname === "localhost" ||
    u.hostname === "[::1]" ||
    /^127\.\d+\.\d+\.\d+$/.test(u.hostname);
  if (
    u.username ||
    u.password ||
    u.pathname !== "/" ||
    u.search ||
    u.hash ||
    (u.protocol !== "https:" && !(u.protocol === "http:" && loopback))
  )
    throw new TypeError("Use an HTTPS origin or loopback HTTP origin.");
  return u.origin;
}
