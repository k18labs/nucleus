import assert from "node:assert/strict";

export async function checkSharedRotation(
  context,
  active,
  origin,
  collection,
  record,
) {
  const second = await context.newPage();
  await second.goto(origin + "/sdk-test/index");
  await second.evaluate(async () => {
    const { createBrowserClient } = await import("/sdk-test/dist/browser.js");
    window.sdkClient = createBrowserClient({ projectId: "alpha" });
    if (!(await window.sdkClient.restore()))
      throw new Error("Missing second tab session.");
  });
  let writes = 0;
  active.on("request", (r) => {
    if (r.method() === "POST" && r.url().endsWith("/records")) writes++;
  });
  const session = await active.evaluate(async () =>
    (await fetch("/v1/auth/browser/csrf")).json(),
  );
  const expire = await fetch(
    origin + "/sdk-test/expire/" + encodeURIComponent(session.session_id),
    { method: "POST" },
  );
  assert.equal(expire.status, 204);
  try {
    await active.evaluate(async (collection) => {
      const { createBrowserClient } = await import("/sdk-test/dist/browser.js");
      const client = createBrowserClient({ projectId: "alpha" });
      if (!(await client.restore()))
        throw new Error("Missing active tab session.");
      window.rotationAbort = new AbortController();
      window.cancelledWrite = client
        .createRecord(
          collection,
          { count: 1n },
          { signal: window.rotationAbort.signal },
        )
        .then(
          () => "sent",
          (err) => err.name,
        );
    }, collection);
    const committed = await fetch(origin + "/sdk-test/rotation-committed", {
      signal: AbortSignal.timeout(10000),
    });
    assert.equal(committed.status, 204);
    await second.evaluate(
      async ({ collection, record }) => {
        // Both tabs selected this session before the rotation response was held.
        window.sharedRead = window.sdkClient.getRecord(collection, record).then(
          (row) => row.data.count.toString(),
          (err) => err.message,
        );
      },
      { collection, record },
    );
    await second.waitForFunction(
      async () =>
        (await navigator.locks.query()).pending.some(
          (l) => l.name === "nucleus.browser.refresh.v1",
        ),
      null,
      { timeout: 3000 },
    );
    const cancelled = await active.evaluate(async () => {
      window.rotationAbort.abort();
      return await Promise.race([
        window.cancelledWrite,
        new Promise((resolve) =>
          setTimeout(() => resolve("waiter still running"), 1500),
        ),
      ]);
    });
    assert.equal(cancelled, "AbortError");
  } finally {
    await fetch(origin + "/sdk-test/release-rotation", { method: "POST" });
  }
  assert.equal(
    await second.evaluate(() => window.sharedRead),
    "9223372036854775807",
  );
  assert.equal(writes, 0);
  await second.close();
}
