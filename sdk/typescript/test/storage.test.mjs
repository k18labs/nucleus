import test from "node:test";
import assert from "node:assert/strict";
import { createNodeClient, MemoryTokenProvider } from "../dist/node.js";

function setup(t, respond, maxStorageUploadBytes) {
  const tokens = new MemoryTokenProvider();
  const client = createNodeClient({
    origin: "http://127.0.0.1:8000",
    projectId: "project/one",
    tokens,
    maxStorageUploadBytes,
  });
  t.mock.method(globalThis, "fetch", async (url, init) => {
    const request = new URL(url);
    assert.equal(request.origin, "http://127.0.0.1:8000");
    if (request.pathname.endsWith("/auth/login"))
      return Response.json({
        access_token: "access",
        refresh_token: "refresh",
        token_type: "Bearer",
        access_expires_at: "2099-01-01T00:00:00Z",
        refresh_expires_at: "2099-01-02T00:00:00Z",
      });
    return respond(request, init);
  });
  return client;
}

test("upload streams raw bytes with size/digest, ignores Blob MIME, and reports supplied bytes", async (t) => {
  const progress = [];
  const client = setup(t, async (url, init) => {
    assert.equal(
      url.pathname,
      "/v1/projects/project%2Fone/buckets/b%2F1/uploads",
    );
    assert.equal(init.method, "POST");
    assert.equal(init.duplex, "half");
    assert.equal(init.headers.get("Authorization"), "Bearer access");
    assert.equal(init.headers.get("Content-Type"), "application/octet-stream");
    assert.equal(init.headers.get("X-Upload-Size"), "6");
    assert.equal(init.headers.get("X-Content-SHA256"), "a".repeat(64));
    assert.equal(
      init.headers.get("X-Object-Key"),
      "UTF-8''folder%2Fhello.html",
    );
    const bytes = new Uint8Array(await new Response(init.body).arrayBuffer());
    assert.deepEqual([...bytes], [60, 98, 62, 120, 60, 47]);
    return Response.json(
      {
        id: "o",
        project_id: "project/one",
        bucket_id: "b/1",
        object_key: "folder/hello.html",
        size: 6,
        sha256: "b".repeat(64),
        content_type: "application/octet-stream",
        created_at: "2026-12-09T00:00:00Z",
      },
      { status: 201 },
    );
  });
  await client.login("person@example.test", "password");
  await client.uploadObject(
    "b/1",
    new Blob(["<b>x</"], { type: "text/html" }),
    {
      objectKey: "folder/hello.html",
      sha256: "a".repeat(64),
      onProgress: (sent, total) => progress.push([sent, total]),
    },
  );
  assert.deepEqual(progress, [[6, 6]]);
});

test("configured limit and digest validation reject before sending a request", async (t) => {
  let sent = false;
  const client = setup(
    t,
    async () => {
      sent = true;
      return Response.json({});
    },
    2,
  );
  await client.login("person@example.test", "password");
  assert.throws(
    () => client.uploadObject("b", new Blob(["abc"])),
    /configured client storage limit/,
  );
  assert.throws(
    () => client.uploadObject("b", new Blob(["a"]), { sha256: "A".repeat(64) }),
    /lowercase hexadecimal/,
  );
  assert.equal(sent, false);
});

test("UTF-8 display keys are encoded as RFC 8187 header values", async (t) => {
  const client = setup(t, async (_url, init) => {
    assert.equal(
      init.headers.get("X-Object-Key"),
      "UTF-8''%E5%A0%B1%E5%91%8A%2F%F0%9F%98%80%2520",
    );
    return Response.json({
      id: "o",
      project_id: "project/one",
      bucket_id: "b",
      object_key: "報告/😀%20",
      size: 1,
      sha256: "a".repeat(64),
      content_type: "application/octet-stream",
      created_at: "2026-12-09T00:00:00Z",
    }, { status: 201 });
  });
  await client.login("person@example.test", "password");
  await client.uploadObject("b", new Blob(["x"]), {
    objectKey: "報告/😀%20",
  });
});

test("unpaired UTF-16 surrogates are rejected before upload", async (t) => {
  let sent = false;
  const client = setup(t, async () => {
    sent = true;
    return Response.json({});
  });
  await client.login("person@example.test", "password");
  assert.throws(
    () =>
      client.uploadObject("b", new Blob(["x"]), {
        objectKey: "bad\ud800key",
      }),
    /valid Unicode/,
  );
  assert.equal(sent, false);
});

test("download returns binary Blob and policy replacement preserves int64 version", async (t) => {
  const client = setup(t, async (url, init) => {
    assert.equal(init.headers.get("Authorization"), "Bearer access");
    if (url.pathname.endsWith("/download"))
      return new Response("safe bytes", {
        headers: { "Content-Type": "application/octet-stream" },
      });
    if (url.pathname.endsWith("/policies") && init.method === "PUT") {
      assert.equal(init.headers.get("Content-Type"), "application/json");
      assert.equal(
        init.body,
        '{"expected_version":9223372036854775807,"rules":[]}',
      );
      return new Response('{"version":9223372036854775807,"rules":[]}', {
        headers: { "Content-Type": "application/json" },
      });
    }
    throw new Error("unexpected request " + url.pathname);
  });
  await client.login("person@example.test", "password");
  const data = await client.downloadObject("bucket", "download");
  assert.equal(await data.text(), "safe bytes");
  const updated = await client.replaceBucketPolicies(
    "bucket",
    9223372036854775807n,
    [],
  );
  assert.equal(updated.version.toString(), "9223372036854775807");
});

test("cancelled upload does not issue an HTTP request", async (t) => {
  let sent = false;
  const client = setup(t, async () => {
    sent = true;
    return Response.json({});
  });
  await client.login("person@example.test", "password");
  const controller = new AbortController();
  controller.abort();
  assert.throws(() =>
    client.uploadObject("bucket", new Blob(["data"]), {
      signal: controller.signal,
    }),
  );
  assert.equal(sent, false);
});

test("aborting an in-flight upload aborts its Fetch request", async (t) => {
  let started;
  const startedPromise = new Promise((resolve) => {
    started = resolve;
  });
  let aborted = false;
  const client = setup(
    t,
    async (_url, init) =>
      await new Promise((_resolve, reject) => {
        started();
        init.signal.addEventListener(
          "abort",
          () => {
            aborted = true;
            reject(init.signal.reason);
          },
          { once: true },
        );
      }),
  );
  await client.login("person@example.test", "password");
  const controller = new AbortController();
  const upload = client.uploadObject("bucket", new Blob(["data"]), {
    signal: controller.signal,
  });
  await startedPromise;
  controller.abort();
  await assert.rejects(upload);
  assert.equal(aborted, true);
});
