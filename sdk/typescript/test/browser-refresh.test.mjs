import { test } from "node:test";
import assert from "node:assert/strict";
import { refreshBrowserSession } from "../src/browser-refresh.mts";

test("two tabs probing one expired credential rotate once", async (t) => {
  const original = { session_id: "one", csrf_token: "old" };
  const rotated = { session_id: "one", csrf_token: "new" };
  let state = { csrf_token: "old" };
  let rotations = 0;
  const requests = [];
  t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(options.credentials, "same-origin");
    assert.equal(options.mode, "same-origin");
    requests.push(url);
    if (url.endsWith("/csrf")) return Response.json(state);
    assert.equal(options.headers["X-Nucleus-CSRF"], "old");
    rotations++;
    state = rotated;
    return Response.json(state);
  });
  const both = await Promise.all([refreshBrowserSession(original), refreshBrowserSession(original)]);
  assert.deepEqual(both, [rotated, rotated]);
  assert.equal(rotations, 1);
  assert.deepEqual(requests, ["/v1/auth/browser/csrf", "/v1/auth/browser/operator/refresh", "/v1/auth/browser/csrf"]);
});

test("account changes while waiting require a new login flow", async (t) => {
  t.mock.method(globalThis, "fetch", async () => Response.json({ session_id: "other", csrf_token: "different" }));
  await assert.rejects(refreshBrowserSession({ session_id: "one", csrf_token: "old" }), /account changed/);
});
