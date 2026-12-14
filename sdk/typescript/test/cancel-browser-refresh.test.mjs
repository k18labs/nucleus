import assert from "node:assert/strict";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { refreshBrowserSession } from "../dist/browser-refresh.mjs";
import { createBrowserClient } from "../dist/browser.js";

for (const caller of ["console", "sdk"]) {
  test(
    caller +
      " releases the cancelled waiter and holds the Web Lock until fresh cookies arrive",
    async (t) => {
      const origin = "https://example.test",
        previous = { session_id: "user", csrf_token: "old" };
      Object.defineProperty(globalThis, "location", {
        configurable: true,
        value: new URL(origin),
      });
      t.after(() => delete globalThis.location);
      const admitted = Promise.withResolvers(),
        release = Promise.withResolvers();
      const seen = [],
        writes = [];
      let current = { ...previous, project_id: "p", access_current: false };
      t.mock.method(globalThis, "fetch", async (url, init) => {
        const path = new URL(url, origin).pathname;
        if (path.endsWith("/csrf")) return Response.json(current);
        if (path.endsWith("/refresh")) {
          seen.push(init.signal);
          admitted.resolve();
          await release.promise;
          init.signal.throwIfAborted();
          current = { ...current, csrf_token: "fresh", access_current: true };
          return Response.json(current);
        }
        writes.push(path);
        assert.equal(init.headers.get("X-Nucleus-CSRF"), "fresh");
        return Response.json({ id: "ok" });
      });
      const controller = new AbortController();
      const a = createBrowserClient({ projectId: "p" }),
        b = createBrowserClient({ projectId: "p" });
      await a.restore();
      await b.restore();
      const attempt = (client, name, signal) =>
        caller === "sdk"
          ? client.createRecord(name, { text: "write" }, { signal })
          : refreshBrowserSession(previous, "p", signal).then(() =>
              writes.push(name),
            );
      const first = attempt(a, "cancelled", controller.signal).then(
        () => "completed",
        (e) => e.name,
      );
      await admitted.promise;
      const second = attempt(b, "kept");
      controller.abort();
      let outcome;
      try {
        outcome = await Promise.race([
          first,
          delay(500, "not cancelled", { ref: false }),
        ]);
        assert.equal(outcome, "AbortError");
        assert.equal(seen[0].aborted, false);
        assert.deepEqual(writes, []);
      } finally {
        release.resolve();
        await second.catch(() => {});
      }
      await second;
      assert.equal(seen.length, 1);
      assert.deepEqual(
        writes,
        caller === "sdk"
          ? ["/v1/projects/p/collections/kept/records"]
          : ["kept"],
      );
    },
  );
}
