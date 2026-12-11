import test from "node:test";
import assert from "node:assert/strict";
import { setTimeout as sleep } from "node:timers/promises";
import { createNodeClient, MemoryTokenProvider } from "../dist/node.js";
import { createBrowserClient } from "../dist/browser.js";
import { NucleusError, LosslessNumber } from "../dist/index.js";

const origin = "https://nucleus.example";
const api = "/v1/projects/p";
const stale = {
  access_token: "old",
  access_expires_at: "2020-01-01T00:00:00Z",
  refresh_token: "first",
  refresh_expires_at: "2099-01-01T00:00:00Z",
  token_type: "Bearer",
};
const active = {
  ...stale,
  access_token: "new",
  refresh_token: "second",
  access_expires_at: "2099-01-01T00:00:00Z",
};
function client(credentials = active, tokens = new MemoryTokenProvider()) {
  tokens.write(origin + api + "/auth", credentials);
  return createNodeClient({ origin, projectId: "p", tokens });
}
test("reads continue through empty pages carrying the exact cursor and filter", async (t) => {
  let count = 0;
  t.mock.method(globalThis, "fetch", async (url, init) => {
    assert.equal(init.method, "GET");
    assert.equal(init.headers.get("Authorization"), "Bearer new");
    assert.equal(url.searchParams.get("limit"), "2");
    const filter = Buffer.from(
      url.searchParams.get("filter"),
      "base64url",
    ).toString();
    assert.equal(
      filter,
      '{"op":"eq","field":"record.count","value":{"kind":"integer","integer":9223372036854775807}}',
    );
    if (count++ === 0)
      return Response.json({ items: [], next_cursor: "A+/==?" });
    assert.equal(url.searchParams.get("cursor"), "A+/==?");
    return Response.json({ items: [{ id: "visible" }], next_cursor: null });
  });
  const rows = await Array.fromAsync(
    client().records("c", {
      limit: 2,
      filter: {
        op: "eq",
        field: "record.count",
        value: { kind: "integer", integer: 9223372036854775807n },
      },
    }),
  );
  assert.deepEqual(rows, [{ id: "visible" }]);
  assert.equal(count, 2);
});
test("secret iterator follows authenticated REST continuation pages", async (t) => {
  let count = 0;
  t.mock.method(globalThis, "fetch", async (url, init) => {
    assert.equal(init.method, "GET");
    assert.equal(url.searchParams.get("limit"), "1");
    if (count++ === 0) {
      assert.equal(url.searchParams.has("cursor"), false);
      return Response.json({ items: [{ id: "one" }], next_cursor: "opaque +/=" });
    }
    assert.equal(url.searchParams.get("cursor"), "opaque +/=");
    return Response.json({ items: [{ id: "two" }], next_cursor: null });
  });
  const items = await Array.fromAsync(client().secrets({ limit: 1 }));
  assert.deepEqual(items, [{ id: "one" }, { id: "two" }]);
  assert.equal(count, 2);
});
test("browser project client does not expose operator-only function writes", async (t) => {
  Object.defineProperty(globalThis, "location", {
    configurable: true,
    value: new URL("https://nucleus.example/"),
  });
  t.after(() => delete globalThis.location);
  const client = createBrowserClient({ projectId: "p" });
  const requests = [];
  t.mock.method(globalThis, "fetch", async (url, init) => {
    const path = new URL(url).pathname;
    requests.push({ path, init });
    if (path === "/v1/auth/browser/csrf")
      return Response.json({ project_id: "p", session_id: "session", csrf_token: "csrf", access_current: true });
    return Response.json({ project_id: "p", session_id: "session", csrf_token: "csrf", access_current: true });
  });
  await client.restore();
  assert.equal("createFunction" in client, false);
  assert.equal("listFunctionRevisions" in client, false);
  assert.deepEqual(requests.map((r) => r.path), ["/v1/auth/browser/csrf"]);
});
test("concurrent clients serialize refresh in their shared provider", async (t) => {
  const tokens = new MemoryTokenProvider();
  const a = client(stale, tokens),
    b = createNodeClient({ origin, projectId: "p", tokens });
  let refreshed = 0,
    reads = 0;
  t.mock.method(globalThis, "fetch", async (url, init) => {
    if (url.pathname.endsWith("/auth/refresh")) {
      assert.equal(init.body, '{"refresh_token":"first"}');
      assert.equal(init.headers.has("Authorization"), false);
      refreshed++;
      await sleep(20);
      return Response.json(active);
    }
    reads++;
    assert.equal(init.headers.get("Authorization"), "Bearer new");
    return Response.json({ items: [], next_cursor: null });
  });
  await Promise.all([
    a.listProjects(),
    b.listCollections(),
    a.listCollections(),
  ]);
  assert.equal(refreshed, 1);
  assert.equal(reads, 3);
});
test("ambiguous refresh failure clears old credentials and never replays rotation", async (t) => {
  const c = client(stale);
  const f = t.mock.method(globalThis, "fetch", async () => {
    throw new TypeError("response lost");
  });
  await assert.rejects(c.listCollections(), /response lost/);
  await assert.rejects(
    c.listCollections(),
    (e) => e instanceof NucleusError && e.status === 401,
  );
  assert.equal(f.mock.callCount(), 1);
});
test("writes get one attempt on both HTTP and network failure", async (t) => {
  const c = client();
  let count = 0;
  t.mock.method(globalThis, "fetch", async (_, init) => {
    count++;
    if (init.method === "PATCH") throw new TypeError("lost response");
    return Response.json(
      {
        code: "UNAVAILABLE",
        message: "Unavailable.",
        request_id: "failure-id",
      },
      { status: 503 },
    );
  });
  await assert.rejects(
    c.createRecord("c", { value: 1 }),
    (e) =>
      e.code === "UNAVAILABLE" &&
      e.status === 503 &&
      e.requestId === "failure-id",
  );
  await assert.rejects(
    c.updateRecord("c", "r", 1n, { value: 1 }),
    /lost response/,
  );
  assert.equal(count, 2);
});
test("safe reads have one retry for transient failures", async (t) => {
  let count = 0;
  t.mock.method(globalThis, "fetch", async () => {
    count++;
    if (count === 1)
      return new Response(null, {
        status: 503,
        headers: { "Retry-After": "0" },
      });
    if (count === 2) return Response.json({ items: [], next_cursor: null });
    return Response.json(
      { code: "UNAVAILABLE", message: "Busy.", request_id: "again" },
      { status: 503 },
    );
  });
  const c = client();
  await c.listCollections();
  await assert.rejects(c.listCollections(), (e) => e.requestId === "again");
  assert.equal(count, 4);
});
test("one deadline bounds the entire read and caller abort cancels a pending fetch", async (t) => {
  let count = 0;
  t.mock.method(globalThis, "fetch", async (_, init) => {
    count++;
    await sleep(2000, undefined, { signal: init.signal });
    return Response.json({});
  });
  const c = client();
  await assert.rejects(
    c.listCollections({ timeoutMs: 15 }),
    (e) => e.name === "TimeoutError",
  );
  const controller = new AbortController();
  const pending = c.me({ signal: controller.signal });
  await sleep(10);
  controller.abort();
  await assert.rejects(pending, (e) => e.name === "AbortError");
  assert.throws(
    () => c.listCollections({ signal: controller.signal }),
    (e) => e.name === "AbortError",
  );
  assert.equal(count, 2);
});
test("invalid IDs, unsafe integers and URLs fail before a credential travels", async (t) => {
  const c = client(),
    f = t.mock.method(globalThis, "fetch", () => {
      throw new Error("unexpected");
    });
  for (const host of [
    "http://example.com",
    "https://user@example.com",
    "https://example.com/path",
  ])
    assert.throws(
      () =>
        createNodeClient({
          origin: host,
          projectId: "p",
          tokens: new MemoryTokenProvider(),
        }),
      /origin/,
    );
  assert.throws(() => c.getRecord("..", "r"));
  assert.throws(
    () => c.deleteRecord("c", "r", 9223372036854775808n),
    /version/,
  );
  await assert.rejects(
    c.createRecord("c", { n: Number.MAX_SAFE_INTEGER + 1 }),
    /exact large/,
  );
  assert.equal(f.mock.callCount(), 0);
});
test("browser sends only same-origin bound project credentials and rejects account switches", async (t) => {
  Object.defineProperty(globalThis, "location", {
    configurable: true,
    value: new URL(origin),
  });
  t.after(() => delete globalThis.location);
  let probe = {
    access_current: true,
    recent_password: false,
    csrf_token: "x",
    session_id: "user",
    project_id: "p",
  };
  let requests = 0;
  t.mock.method(globalThis, "fetch", async (url, init) => {
    assert.equal(url.origin, origin);
    assert.equal(init.credentials, "same-origin");
    assert.equal(init.redirect, "error");
    assert.equal(init.headers.has("Authorization"), false);
    if (url.pathname.endsWith("/csrf")) return Response.json(probe);
    assert.equal(init.headers.get("X-Nucleus-Session"), "user");
    assert.equal(init.headers.get("X-Nucleus-CSRF"), "x");
    requests++;
    return Response.json({ id: "r", version: 1, data: { text: "ok" } });
  });
  const c = createBrowserClient({ projectId: "p" });
  assert.equal(await c.restore(), true);
  const row = await c.createRecord("c", { n: new LosslessNumber("1.2000") });
  assert.equal(row.version.toString(), "1");
  probe = { ...probe, session_id: "different" };
  await assert.rejects(
    c.getRecord("c", "r"),
    (e) => e.code === "UNAUTHENTICATED",
  );
  probe = { ...probe, project_id: undefined };
  assert.equal(await c.restore(), false);
  assert.equal(requests, 1);
});

test("aborting one request cannot lose a concurrent waiter's rotated credential", async (t) => {
  const c = client(stale),
    controller = new AbortController();
  let admitted, release;
  const started = new Promise((resolve) => {
    admitted = resolve;
  });
  const pending = new Promise((resolve) => {
    release = resolve;
  });
  const paths = [];
  t.mock.method(globalThis, "fetch", async (url, init) => {
    paths.push(url.pathname);
    if (url.pathname.endsWith("/auth/refresh")) {
      admitted();
      await pending;
      assert.equal(init.signal.aborted, false);
      return Response.json(active);
    }
    return Response.json({ items: [], next_cursor: null });
  });
  const write = c.createRecord("c", { v: 1 }, { signal: controller.signal });
  await started;
  const reader = c.listCollections();
  controller.abort();
  await assert.rejects(write, (e) => e.name === "AbortError");
  release();
  await reader;
  assert.deepEqual(paths, [api + "/auth/refresh", api + "/collections"]);
});
test("a rate-limit rejection preserves the unconsumed refresh token", async (t) => {
  const c = client(stale);
  let calls = 0;
  t.mock.method(globalThis, "fetch", async (url) => {
    calls++;
    if (calls === 1)
      return Response.json(
        { code: "RESOURCE_EXHAUSTED", message: "Later", request_id: "busy" },
        { status: 429 },
      );
    if (url.pathname.endsWith("/auth/refresh")) return Response.json(active);
    return Response.json({ items: [], next_cursor: null });
  });
  await assert.rejects(
    c.listCollections(),
    (e) => e.status === 429 && e.requestId === "busy",
  );
  assert.equal(calls, 1);
  await c.listCollections();
  assert.equal(calls, 3);
});
test("browser refuses an insecure non-loopback origin before login or invite completion", (t) => {
  Object.defineProperty(globalThis, "location", {
    configurable: true,
    value: new URL("http://nucleus.example"),
  });
  t.after(() => delete globalThis.location);
  assert.throws(() => createBrowserClient({ projectId: "p" }), /HTTPS/);
});

test("record iteration aborts before returning the next buffered row", async (t) => {
  let requests = 0;
  t.mock.method(globalThis, "fetch", async () => {
    requests++;
    return Response.json({ items: [{ id: "one" }, { id: "two" }], next_cursor: "more" });
  });
  const controller = new AbortController();
  const rows = client().records("c", { signal: controller.signal });
  assert.equal((await rows.next()).value.id, "one");
  controller.abort();
  await assert.rejects(rows.next(), { name: "AbortError" });
  assert.equal(requests, 1);
});
