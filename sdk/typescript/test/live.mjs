import assert from "node:assert/strict";
import { checkSharedRotation } from "./live-cancellation.mjs";
import { chromium } from "@playwright/test";
import { createNodeClient, MemoryTokenProvider } from "../dist/node.js";
import { LosslessNumber } from "../dist/index.js";

const origin = process.env.NUCLEUS_SDK_TEST_ORIGIN;
const email = "reader@example.test",
  password = "a long test password";
const tokens = new MemoryTokenProvider();
const node = createNodeClient({ origin, projectId: "alpha", tokens });
await node.login(email, password);
assert.equal((await node.me()).principal_id, "reader");
const secret = await node.createSecret("sdk.live", "secret value must not be returned");
assert.equal(secret.name, "sdk.live");
assert.equal("value" in secret, false);
assert.equal("ciphertext" in secret, false);
const secretPage = await node.listSecrets({ limit: 10 });
assert.ok(secretPage.items.some((item) => item.id === secret.id));
assert.equal("value" in secretPage.items[0], false);
const rotatedSecret = await node.createSecretVersion(
  secret.id,
  "rotated value must not be returned",
);
assert.equal(rotatedSecret.active_version.toString(), "2");
assert.equal("value" in rotatedSecret, false);
assert.deepEqual(
  (await node.listProjects()).items.map((p) => p.id),
  ["alpha"],
);
const collection = await node.createCollection("SDK ledger", {
  fields: {
    count: { type: "integer" },
    amount: { type: "decimal", precision: 24, scale: 10 },
  },
});
const min = await node.createRecord(collection.id, {
  count: -9223372036854775808n,
  amount: new LosslessNumber("12345678901234.1234567890"),
});
const max = await node.createRecord(collection.id, {
  count: 9223372036854775807n,
  amount: new LosslessNumber("0.0000000001"),
});
assert.equal(min.data.amount.toString(), "12345678901234.1234567890");
assert.equal(max.data.count.toString(), "9223372036854775807");
const ids = [];
for await (const r of node.records(collection.id, { limit: 1 })) ids.push(r.id);
assert.equal(new Set(ids).size, 2);
const page = await node.listRecords(collection.id, {
  filter: {
    op: "eq",
    field: "record.count",
    value: { kind: "integer", integer: 9223372036854775807n },
  },
});
assert.deepEqual(
  page.items.map((r) => r.id),
  [max.id],
);
const browser = await chromium.launch();
try {
  const context = await browser.newContext();
  const tab = await context.newPage();
  await tab.goto(origin + "/sdk-test/index");
  const data = await tab.evaluate(
    async ({ email, password, id, recordId }) => {
      const { createBrowserClient } = await import("/sdk-test/dist/browser.js");
      const client = createBrowserClient({ projectId: "alpha" });
      if ("listSecrets" in client || "createSecret" in client)
        throw new Error("Browser client must not expose secret management.");
      if (await client.restore())
        throw new Error("Expected signed-out browser");
      await client.login(email, password);
      const identity = await client.me();
      const row = await client.getRecord(id, recordId);
      const updated = await client.updateRecord(id, row.id, row.version, {
        amount: row.data.amount,
        count: row.data.count,
      });
      const current = createBrowserClient({ projectId: "alpha" });
      if (!(await current.restore()))
        throw new Error("Failed browser session restoration");
      await current.stepUp(password);
      await current.deleteRecord(id, row.id, updated.version);
      window.currentSDKClient = current;
      return {
        project: identity.project_id,
        amount: updated.data.amount.toString(),
        count: updated.data.count.toString(),
      };
    },
    { email, password, id: collection.id, recordId: min.id },
  );
  await checkSharedRotation(context,tab,origin,collection.id,max.id);
  await tab.evaluate(async()=>{
    await window.currentSDKClient.logout();
    if(await window.currentSDKClient.restore()) throw new Error("Session was not revoked.");
  });
  assert.deepEqual(data, {
    project: "alpha",
    amount: "12345678901234.1234567890",
    count: "-9223372036854775808",
  });
} finally {
  await browser.close();
}
await assert.rejects(
  node.getRecord(collection.id, min.id),
  (e) => e.status === 404 && Boolean(e.requestId),
);
await node.logout();
assert.equal(tokens.read(origin + "/v1/projects/alpha/auth"), null);
const unassigned = createNodeClient({ origin, projectId: "beta", tokens });
await unassigned.login(email, password);
await assert.rejects(unassigned.me(), (e) => e.status === 404);
const beforeLogout = tokens.read(origin + "/v1/projects/beta/auth");
await unassigned.logout();
assert.equal(tokens.read(origin + "/v1/projects/beta/auth"), null);
const rejected = await fetch(origin + "/v1/projects/beta/auth/refresh", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ refresh_token: beforeLogout.refresh_token }),
});
assert.equal(rejected.status, 401);
console.log(
  "Real Node and Chromium SDK auth, project discovery, lossless CRUD, filters, conditional writes and pagination passed.",
);
