import { test } from "node:test";
import assert from "node:assert/strict";
import { refreshBrowserSession } from "../src/browser-refresh.mts";

test("two tabs probing one expired credential rotate once", async (t) => {
  const original = { session_id: "one", csrf_token: "old" };
  const rotated = { session_id: "one", csrf_token: "new" };
  let state = { ...original, access_current: false };
  let rotations = 0;
  const requests = [];
  t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(options.credentials, "same-origin");
    assert.equal(options.mode, "same-origin");
    requests.push(url);
    if (url.endsWith("/csrf")) return Response.json(state);
    assert.equal(options.headers["X-Nucleus-CSRF"], "old");
    rotations++;
    state = { ...rotated, access_current: true };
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

test("a sleeping tab refreshes a newer pair whose access also expired", async (t) => {
  const previous = { session_id: "one", csrf_token: "first" };
  const rotated = { session_id: "one", csrf_token: "third" };
  let rotations = 0;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (url.endsWith("/csrf")) return Response.json({session_id:"one", csrf_token:"second", access_current:false});
    assert.equal(options.headers["X-Nucleus-CSRF"], "second");
    rotations++;
    return Response.json(rotated);
  });
  assert.deepEqual(await refreshBrowserSession(previous), rotated);
  assert.equal(rotations, 1);
});

test("an unrecognized refresh family cannot trigger a new rotation", async (t) => {
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.json({csrf_token:"old",access_current:false}));
  await assert.rejects(refreshBrowserSession({session_id:"one",csrf_token:"old"}), /Sign in again/);
  assert.equal(fetch.mock.callCount(), 1);
});
