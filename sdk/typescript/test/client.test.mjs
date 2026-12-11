import test from "node:test";
import assert from "node:assert/strict";
import { createNodeClient, MemoryTokenProvider } from "../dist/node.js";
import { LosslessNumber } from "../dist/index.js";

const makeCredentials = (token = "one", expires = "2099-01-01T00:00:00Z") => ({
  access_token: "access-" + token,
  refresh_token: "refresh-" + token,
  token_type: "Bearer",
  access_expires_at: expires,
  refresh_expires_at: "2099-01-02T00:00:00Z",
});
function fixture(t, serve, creds = makeCredentials()) {
  const tokens = new MemoryTokenProvider();
  const client = createNodeClient({
    origin: "http://127.0.0.1:8000",
    projectId: "p",
    tokens,
  });
  t.mock.method(globalThis, "fetch", async (url, init) => {
    const u = new URL(url);
    assert.equal(u.origin, "http://127.0.0.1:8000");
    assert.equal(init.redirect, "error");
    assert.equal(init.credentials, "omit");
    if (u.pathname.endsWith("/auth/login")) return Response.json(creds);
    return serve(u, init);
  });
  return client;
}
test("dynamic numeric tokens and If-Match retain every digit", async (t) => {
  const wire =
    '{"id":"r","version":9223372036854775807,"data":{"min":-9223372036854775808,"max":9223372036854775807,"price":0.12345000000000000000}}';
  const client = fixture(t, (_, init) => {
    if (init.method === "PATCH") {
      assert.equal(init.headers.get("If-Match"), '"9223372036854775807"');
      assert.equal(
        init.body,
        '{"data":{"min":-9223372036854775808,"max":9223372036854775807,"price":0.12345000000000000000}}',
      );
    }
    return new Response(wire);
  });
  await client.login("a@example.test", "password");
  const row = await client.getRecord("c", "r");
  assert.ok(row.data.price instanceof LosslessNumber);
  assert.equal(row.data.price.toString(), "0.12345000000000000000");
  await client.updateRecord("c", "r", row.version, row.data);
});

test("Node secret methods list metadata and submit each write once", async (t) => {
  const calls = [];
  const client = fixture(t, (url, init) => {
    calls.push({ url, init });
    return Response.json({
      id: "secret-id",
      project_id: "p",
      name: "service.token",
      active_version: 2,
      created_at: "2026-12-10T00:00:00Z",
      updated_at: "2026-12-10T00:00:00Z",
    });
  });
  await client.login("a@example.test", "password");
  const listing = await client.listSecrets({ limit: 25, cursor: "opaque +/=" });
  assert.equal(calls[0].url.pathname, "/v1/projects/p/secrets");
  assert.equal(calls[0].url.searchParams.get("limit"), "25");
  assert.equal(calls[0].url.searchParams.get("cursor"), "opaque +/=");
  assert.equal(listing.id, "secret-id");
  const created = await client.createSecret("service.token", "sensitive value");
  assert.equal(calls[1].init.method, "POST");
  assert.equal(calls[1].init.body, '{"name":"service.token","value":"sensitive value"}');
  assert.equal(created.id, "secret-id");
  const rotated = await client.createSecretVersion("secret / id", "replacement");
  assert.equal(calls[2].url.pathname, "/v1/projects/p/secrets/secret%20%2F%20id/versions");
  assert.equal(calls[2].init.method, "PUT");
  assert.equal(calls[2].init.body, '{"value":"replacement"}');
  assert.equal(rotated.id, "secret-id");
  await client.revokeSecret("secret / id");
  assert.equal(calls[3].url.pathname, "/v1/projects/p/secrets/secret%20%2F%20id");
  assert.equal(calls[3].init.method, "DELETE");
  assert.equal(calls.length, 4);
  assert.throws(() => client.listSecrets({ limit: 201 }), RangeError);
});

test("secret mutations are not retried after a lost response", async (t) => {
  let writes = 0;
  const client = fixture(t, async () => {
    writes++;
    throw new TypeError("connection lost after dispatch");
  });
  await client.login("a@example.test", "password");
  await assert.rejects(client.createSecret("service.token", "sensitive value"));
  assert.equal(writes, 1);
});

test("function writes require password step-up and use the documented routes", async (t) => {
  const calls = [];
  const client = fixture(t, (url, init) => {
    calls.push({ url, init });
    if (url.pathname.endsWith("/step-up")) return new Response(null, { status: 204 });
    return Response.json({ id: "fn", project_id: "p", name: "edge", active_revision_id: "rev", created_at: "2026-12-10T00:00:00Z", updated_at: "2026-12-10T00:00:00Z" });
  });
  await client.login("a@example.test", "password");
  await client.createFunction("edge", "AGFzbQE=", { abi_version: 1, entrypoint: "run", capabilities: [] }, "password");
  assert.equal(calls[0].url.pathname, "/v1/projects/p/auth/step-up");
  assert.equal(calls[1].url.pathname, "/v1/projects/p/functions");
  assert.equal(calls[1].init.method, "POST");
  assert.deepEqual(JSON.parse(calls[1].init.body), { name: "edge", artifact: "AGFzbQE=", manifest: { abi_version: 1, entrypoint: "run", capabilities: [] } });
  calls.length = 0;
  await client.listFunctionRevisions("fn / id", { limit: 10 });
  assert.equal(calls[0].url.pathname, "/v1/projects/p/functions/fn%20%2F%20id/revisions");
  assert.equal(calls[0].url.searchParams.get("limit"), "10");
});
