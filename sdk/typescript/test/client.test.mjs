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
