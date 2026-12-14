import { test, expect } from "@playwright/test";
import AxeBuilder from "@axe-core/playwright";
import { createHmac } from "node:crypto";

const password = process.env.NUCLEUS_TEST_PASSWORD;
const origin = process.env.NUCLEUS_TEST_ORIGIN;
const operatorSecrets = new Map();
const signedInEmail = new WeakMap();
const lastTotpCounter = new Map();
for (const [email, envName] of [["operator@example.test", "NUCLEUS_TEST_OPERATOR_SEED"], ["auditor@example.test", "NUCLEUS_TEST_AUDITOR_SEED"]]) {
  if (process.env[envName]) operatorSecrets.set(email, process.env[envName]);
}
const recoveryCodes = new Map([
  ["operator@example.test", JSON.parse(process.env.NUCLEUS_TEST_OPERATOR_RECOVERY || "[]")],
  ["auditor@example.test", JSON.parse(process.env.NUCLEUS_TEST_AUDITOR_RECOVERY || "[]")],
]);
function decodeBase32(source) {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  let bits = 0,
    value = 0;
  const bytes = [];
  for (const char of source.toUpperCase().replace(/=+$/, "")) {
    value = (value << 5) | alphabet.indexOf(char);
    bits += 5;
    if (bits >= 8) bytes.push((value >>> (bits -= 8)) & 255);
  }
  return Buffer.from(bytes);
}
function totp(secret, now = Date.now()) {
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(Math.floor(now / 30_000)));
  const digest = createHmac("sha1", decodeBase32(secret)).update(counter).digest();
  const offset = digest[digest.length - 1] & 15;
  const binary =
    ((digest[offset] & 127) << 24) |
    ((digest[offset + 1] & 255) << 16) |
    ((digest[offset + 2] & 255) << 8) |
    (digest[offset + 3] & 255);
  return String(binary % 1_000_000).padStart(6, "0");
}
test(
  "an operator must enroll MFA and acknowledge recovery codes before a session",
  { tag: "@mfa" },
  async ({ page }) => {
    await prepareLogin(page, "operator@example.test");
    await button(page, "Sign in").click();
    await expect(
      page.getByRole("heading", { name: "Set up authenticator", exact: true }),
    ).toBeVisible();
    await expect(page.getByRole("heading", { name: "Overview" })).toHaveCount(0);
    const uri = await page.locator(".entry-card code").first().textContent();
    const secret = new URL(uri).searchParams.get("secret");
    operatorSecrets.set("operator@example.test", secret);
    await page.getByLabel("Authenticator code", { exact: true }).fill(totp(secret));
    await button(page, "Confirm setup").click();
    await expect(
      page.getByRole("heading", { name: "Save recovery codes", exact: true }),
    ).toBeVisible();
    await expect(page.locator(".recovery-codes code")).toHaveCount(10);
    await button(page, "I saved my recovery codes").click();
    await expect(
      page.getByRole("heading", { name: "Overview", exact: true }),
    ).toBeVisible();
    await expect(page.locator(".recovery-codes code")).toHaveCount(0);
  },
);
test(
  "an expired MFA challenge remains restricted and can restart sign-in",
  { tag: "@mfa" },
  async ({ page }) => {
    await page.route("**/v1/auth/browser/operator/session/complete", route =>
      route.fulfill({
        status: 401,
        contentType: "application/json",
        body: JSON.stringify({
          code: "MFA_CHALLENGE_INVALID",
          message: "Operator second-factor challenge is invalid or expired.",
          request_id: "00000000-0000-4000-8000-000000000020",
        }),
      }),
    );
    await prepareLogin(page, "operator@example.test");
    await button(page, "Sign in").click();
    await expect(page.getByRole("heading", { name: "Verify your identity", exact: true })).toBeVisible();
    await page.getByLabel("TOTP or recovery code", { exact: true }).fill("000000");
    await button(page, "Verify").click();
    await expect(page.getByRole("alert")).toContainText("invalid or expired");
    await expect(page.getByRole("navigation")).toHaveCount(0);
    await expect(button(page, "Sign out")).toHaveCount(0);
    await button(page, "Start over").click();
    await expect(page.getByRole("heading", { name: "Sign in", exact: true })).toBeVisible();
  },
);
test(
  "enrolled operator adopts the starter identified by local init and doctor",
  { tag: "@adoption" },
  async ({ page }) => {
    const id = process.env.NUCLEUS_TEST_STARTER_ID;
    await login(page);
    await expect(page.getByText("No project selected.")).toBeVisible();
    await button(page, "Select project").click();
    await expect(
      dialog(page).getByText("No projects available for this account."),
    ).toBeVisible();
    await button(dialog(page), "Close dialog").click();
    await button(page, "Adopt starter").click();
    await expect(
      dialog(page).getByText("nucleus doctor --config nucleus.toml"),
    ).toBeVisible();
    await dialog(page).getByLabel("Starter project ID").fill(id);
    await confirm(page, "Adopt starter project");
    await expect(page.locator("dd code")).toHaveText(id);
    await page.reload();
    await expect(page.locator("dd code")).toHaveText(id);
    await expect(
      page.getByRole("button", { name: "Starter Project", exact: true }),
    ).toBeVisible();
  },
);
test("signed-in tabs follow sign-out without retaining prior project data", async ({
  page,
  context,
}) => {
  await login(page);
  const second = await context.newPage();
  await second.goto("/console/");
  await expect(second.getByRole("heading", { name: "Overview" })).toBeVisible();
  await button(page, "Sign out").click();
  await expect(second.getByRole("heading", { name: "Sign in" })).toBeVisible();
  await expect(second.getByRole("navigation")).toHaveCount(0);
});
const dialog = (p) => p.getByRole("dialog");
test(
  "rotated session requests fresh password proof before creating a project",
  { tag: "@proof" },
  async ({ page }) => {
    await login(page);
    await page.evaluate(async () => {
      const state = await (await fetch("/v1/auth/browser/csrf")).json();
      const r = await fetch("/v1/auth/browser/operator/refresh", {
        method: "POST",
        headers: { "X-Nucleus-CSRF": state.csrf_token },
      });
      if (!r.ok) throw new Error("Could not rotate the test session");
    });
    await button(page, "Create project").click();
    await dialog(page).getByLabel("Project name").fill("Verified");
    await dialog(page).getByLabel("Project slug").fill("verified");
    await confirm(page, "Create project");
    await expect(
      page.locator("dd").filter({ hasText: /^Verified$/ }),
    ).toBeVisible();
  },
);
const button = (p, name) => p.getByRole("button", { name, exact: true });
test(
  "signing out of a stale workspace preserves the replacement account",
  { tag: "@proof" },
  async ({ page, browser }) => {
    await login(page);
    await create(page, "Previous");
    await expect(
      page.locator("dd").filter({ hasText: /^Previous$/ }),
    ).toBeVisible();
    const replacement = await browser.newContext({ baseURL: origin });
    try {
      const auditor = await replacement.newPage();
      await login(auditor, "auditor@example.test");
      await page.context().addCookies(await replacement.cookies());
      await button(page, "Sign out").click();
      await expect(page.getByText("No project selected.")).toBeVisible();
      await expect(page.getByText("Previous", { exact: true })).toHaveCount(0);
      await expect(button(page, "Create project")).toHaveCount(0);
      await auditor.reload();
      await expect(
        auditor.getByRole("heading", { name: "Overview", exact: true }),
      ).toBeVisible();
    } finally {
      await replacement.close();
    }
  },
);
// The isolated request fixture receives the real server response in a separate
// cookie jar. The tabs receive its Set-Cookie headers only after release.
async function holdCookieResponse(page, request, path) {
  const committed = Promise.withResolvers();
  const release = Promise.withResolvers();
  await page.route(
    "**" + path,
    async (route) => {
      const incoming = route.request();
      try {
        const response = await request.fetch(incoming.url(), {
          method: incoming.method(),
          headers: await incoming.allHeaders(),
          data: incoming.postDataBuffer() ?? undefined,
          maxRedirects: 0,
        });
        expect(response.ok()).toBe(true);
        committed.resolve();
        await release.promise;
        await route.fulfill({ response });
      } catch (error) {
        committed.reject(error);
        throw error;
      }
    },
    { times: 1 },
  );
  return { committed: committed.promise, release: release.resolve };
}
async function expectQueuedSignIn(page) {
  await expect
    .poll(() =>
      page.evaluate(async () => {
        const { held, pending } = await navigator.locks.query();
        const exclusive = (lock) =>
          lock.name === "nucleus.browser.refresh.v1" &&
          lock.mode === "exclusive";
        return held.some(exclusive) && pending.some(exclusive);
      }),
    )
    .toBe(true);
}
async function expectAccount(page, role) {
  await page.reload();
  await expect(
    page.getByRole("heading", { name: "Overview", exact: true }),
  ).toBeVisible();
  expect(
    await page.evaluate(
      async () =>
        (await (await fetch("/v1/auth/operator/me")).json()).platform_role,
    ),
  ).toBe(role);
}
test(
  "a delayed successful logout releases its cookies before another tab signs in",
  { tag: "@locking" },
  async ({ page, context, browser, request }) => {
    const second = await context.newPage();
    await prepareLogin(second, "auditor@example.test");
    // Leave a signed-out form open while an independent client signs in.
    const initial = await browser.newContext({ baseURL: origin });
    try {
      await login(await initial.newPage());
      await context.addCookies(await initial.cookies());
    } finally {
      await initial.close();
    }
    await page.goto("/console/");
    await expect(button(page, "Create project")).toBeVisible();
    const gate = await holdCookieResponse(
      page,
      request,
      "/v1/auth/browser/operator/logout",
    );
    try {
      await button(page, "Sign out").click();
      await gate.committed;
    } finally {
      gate.release();
    }
    await second.goto("/console/");
    await prepareLogin(second, "auditor@example.test");
    await button(second, "Sign in").click();
    await expect(second.getByRole("heading", { name: /Verify your identity|Overview/ })).toBeVisible();
    if (await second.getByRole("heading", { name: "Verify your identity", exact: true }).count())
      await finishMFA(second, "auditor@example.test");
    await expect(second.getByRole("heading", { name: "Overview", exact: true })).toBeVisible();
    await expectAccount(second, "auditor");
    await expectAccount(page, "auditor");
  },
);
test(
  "overlapping sign-ins preserve the account whose login was already committed",
  { tag: "@locking" },
  async ({ page, context, request }) => {
    const second = await context.newPage();
    await prepareLogin(page, "auditor@example.test");
    await prepareLogin(second, "operator@example.test");
    const gate = await holdCookieResponse(page, request, "/v1/auth/browser/operator/session/complete");
    let competingPosts = 0;
    second.on("request", (r) => {
      if (
        r.method() === "POST" &&
        r.url().endsWith("/v1/auth/browser/operator/session/complete")
      )
        competingPosts++;
    });
    try {
      await button(page, "Sign in").click();
      await expect(page.getByRole("heading", { name: "Verify your identity", exact: true })).toBeVisible();
      const proof = (recoveryCodes.get("auditor@example.test") || []).shift();
      if (!proof) throw new Error("Missing auditor recovery code for browser test");
      await page.getByLabel("TOTP or recovery code", { exact: true }).fill(proof);
      await button(page, "Verify").click();
      await gate.committed;
      await button(second, "Sign in").click();
      await expectQueuedSignIn(second);
    } finally {
      gate.release();
    }
    await expect(
      second.getByRole("heading", { name: "Overview", exact: true }),
    ).toBeVisible();
    await expectAccount(page, "auditor");
    await expectAccount(second, "auditor");
    expect(competingPosts).toBe(0);
  },
);
async function prepareLogin(p, email, project = "") {
  await p.goto("/console/");
  if (project) {
    await p.getByLabel("Account type").selectOption("project");
    await p.getByLabel("Project ID").fill(project);
  }
  await p.getByLabel("Email", { exact: true }).fill(email);
  await p.getByLabel("Password", { exact: true }).fill(password);
}
async function finishMFA(p, email) {
  const enroll = p.getByRole("heading", { name: "Set up authenticator", exact: true });
  if (await enroll.count()) {
    const uri = await p.locator(".entry-card code").first().textContent();
    const serverSecret = new URL(uri).searchParams.get("secret");
    operatorSecrets.set(email, serverSecret);
    await p.getByLabel("Authenticator code", { exact: true }).fill(totp(serverSecret));
    await button(p, "Confirm setup").click();
    await expect(p.getByRole("heading", { name: "Save recovery codes", exact: true })).toBeVisible();
    await button(p, "I saved my recovery codes").click();
    return;
  }
  const verify = p.getByRole("heading", { name: "Verify your identity", exact: true });
  if (await verify.count()) {
    const codes = recoveryCodes.get(email) || [];
    let proof = codes.shift();
    if (!proof) {
      const secret = operatorSecrets.get(email);
      if (!secret) throw new Error("The browser test has no authenticator seed for this account.");
      const future = Date.now() + 30_000;
      proof = totp(secret, future);
      lastTotpCounter.set(email, Math.floor(future / 30_000));
    }
    await p.getByLabel("TOTP or recovery code", { exact: true }).fill(proof);
    await button(p, "Verify").click();
  }
}
async function login(p, email = "operator@example.test", project = "") {
  await prepareLogin(p, email, project);
  await button(p, "Sign in").click();
  if (!project) {
    if (!operatorSecrets.has(email)) {
      await expect(p.getByRole("heading", { name: "Set up authenticator", exact: true })).toBeVisible();
      const uri = await p.locator(".entry-card code").first().textContent();
      const secret = new URL(uri).searchParams.get("secret");
      operatorSecrets.set(email, secret);
      await p.getByLabel("Authenticator code", { exact: true }).fill(totp(secret));
      await button(p, "Confirm setup").click();
      await expect(p.getByRole("heading", { name: "Save recovery codes", exact: true })).toBeVisible();
      await button(p, "I saved my recovery codes").click();
    } else {
      await expect(p.getByRole("heading", { name: "Verify your identity", exact: true })).toBeVisible();
      await finishMFA(p, email);
    }
    signedInEmail.set(p, email);
  }
  if (!project) signedInEmail.set(p, email);
  await expect(
    p.getByRole("heading", { name: "Overview", exact: true }),
  ).toBeVisible();
}
async function create(p, name) {
  await button(p, "Create project").click();
  await dialog(p).getByLabel("Project name").fill(name);
  await dialog(p).getByLabel("Project slug").fill(name.toLowerCase());
  await confirm(p, "Create project");
}
async function confirm(p, action) {
  if (await dialog(p).getByLabel("Confirm your password").count())
    await dialog(p).getByLabel("Confirm your password").fill(password);
  if (await dialog(p).getByLabel("Authenticator code or recovery code").count()) {
    const codes = recoveryCodes.get(signedInEmail.get(p)) || [];
    if (codes.length <= 1) {
      const proof = codes.shift();
      if (!proof) throw new Error("The browser test has no recovery code to rotate the set.");
      const rotated = await p.evaluate(async ({ password, proof }) => {
        const state = await (await fetch("/v1/auth/browser/csrf")).json();
        const response = await fetch("/v1/auth/browser/operator/recovery-codes/regenerate", {
          method: "POST",
          headers: { "Content-Type": "application/json", "X-Nucleus-Session": state.session_id, "X-Nucleus-CSRF": state.csrf_token },
          body: JSON.stringify({ password, code: proof }),
        });
        if (!response.ok) throw new Error("Could not rotate browser test recovery codes");
        return (await response.json()).recovery_codes;
      }, { password, proof });
      codes.splice(0, codes.length, ...rotated);
    }
    let code = codes.shift();
    if (!code) {
      const email = signedInEmail.get(p);
      const secret = operatorSecrets.get(email);
      if (!secret) throw new Error("The browser test has no authenticator seed for this account.");
      let step = Math.floor(Date.now() / 30_000);
      const prior = lastTotpCounter.get(email) ?? -1;
      if (step <= prior) {
        await p.waitForTimeout((prior + 1) * 30_000 - Date.now() + 100);
        step = Math.floor(Date.now() / 30_000);
      }
      code = totp(secret, step * 30_000 + 100);
      lastTotpCounter.set(email, step);
    }
    await dialog(p).getByLabel("Authenticator code or recovery code").fill(code);
  }
  await button(dialog(p), action).click();
  await expect(dialog(p).getByLabel("Confirm your password")).toHaveCount(0);
}
test("storage browser uploads, downloads, deletes and edits scoped policies", async ({
  page,
}) => {
  await login(page);
  await create(page, "StorageUI");
  let uploaded = false,
    policyVersion = 1,
    conflictNext = false;
  const object = {
    id: "object-1",
    object_key: "reports/index.html",
    size: 4,
    sha256: "a".repeat(64),
    created_at: "2026-12-09T00:00:00Z",
  };
  await page.route(
    /\/v1\/projects\/[^/]+\/buckets(?:\/.*)?(?:\?.*)?$/,
    async (route) => {
      const request = route.request(),
        url = new URL(request.url()),
        method = request.method();
      if (url.pathname.endsWith("/buckets") && method === "GET")
        return route.fulfill({
          json: {
            items: [
              {
                id: "bucket-1",
                name: "Files",
                quota_bytes: 1000,
                policy_version: 1,
              },
            ],
            next_cursor: null,
          },
        });
      if (url.pathname.endsWith("/buckets") && method === "POST")
        return route.fulfill({
          status: 201,
          json: {
            id: "bucket-1",
            name: "Files",
            quota_bytes: 1000,
            policy_version: 1,
          },
        });
      if (url.pathname.endsWith("/objects") && method === "GET")
        return route.fulfill({
          json: { items: uploaded ? [object] : [], next_cursor: null },
        });
      if (url.pathname.endsWith("/uploads") && method === "POST") {
        expect(request.headers()["x-upload-size"]).toBe("4");
        expect(request.headers()["x-object-key"]).toBe(
          "UTF-8''%E5%A0%B1%E5%91%8A%2F%F0%9F%98%80%2520",
        );
        expect(request.headers()["content-type"]).toBe(
          "application/octet-stream",
        );
        uploaded = true;
        return route.fulfill({
          status: 201,
          json: {
            ...object,
            project_id: "p",
            bucket_id: "bucket-1",
            content_type: "application/octet-stream",
          },
        });
      }
      if (url.pathname.endsWith("/objects/object-1") && method === "GET")
        return route.fulfill({
          status: 200,
          contentType: "application/octet-stream",
          headers: {
            "Content-Disposition": "attachment; filename=object",
            "X-Content-Type-Options": "nosniff",
          },
          body: "data",
        });
      if (url.pathname.endsWith("/objects/object-1") && method === "DELETE") {
        uploaded = false;
        return route.fulfill({ status: 204 });
      }
      if (url.pathname.endsWith("/policies") && method === "GET")
        return route.fulfill({ json: { version: policyVersion, rules: [] } });
      if (url.pathname.endsWith("/policies") && method === "PUT") {
        expect(JSON.parse(request.postData() || "{}").expected_version).toBe(
          policyVersion,
        );
        if (conflictNext) {
          conflictNext = false;
          policyVersion++;
          return route.fulfill({
            status: 409,
            json: {
              code: "ABORTED",
              message: "Resource conflict.",
              request_id: "conflict-test",
            },
          });
        }
        policyVersion++;
        return route.fulfill({ json: { version: policyVersion, rules: [] } });
      }
      throw new Error(
        "Unexpected storage request " + method + " " + url.pathname,
      );
    },
  );
  await button(page, "Storage").click();
  await expect(page.getByRole("heading", { name: "Buckets" })).toBeVisible();
  await expect(page.getByRole("button", { name: /Files/ })).toBeVisible();
  await page
    .getByLabel("File to upload")
    .setInputFiles({
      name: "index.html",
      mimeType: "text/html",
      buffer: Buffer.from("data"),
    });
  await page.getByLabel("Display key (optional)").fill("報告/😀%20");
  await button(page, "Upload object").click();
  await expect(page.getByText("object-1", { exact: true })).toBeVisible();
  const download = page.waitForEvent("download");
  await button(page, "Download").click();
  expect((await download).suggestedFilename()).toBe("object");
  await button(page, "Edit object access").click();
  await page.getByLabel("Policy rules JSON").fill("[]");
  await confirm(page, "Replace policies");
  await expect(page.getByText("Storage policies updated.")).toBeVisible();
  conflictNext = true;
  await button(page, "Edit object access").click();
  await page.getByLabel("Policy rules JSON").fill("[]");
  await confirm(page, "Replace policies");
  await expect(
    page.getByText(
      "Policies changed in another session. The current version has been reloaded.",
    ),
  ).toBeVisible();
  await expect(page.getByText("Policy version 3")).toBeVisible();
  await button(page, "Delete").click();
  await expect(
    page.getByRole("dialog").getByText(/permanently removes/),
  ).toBeVisible();
  await confirm(page, "Delete object");
  await expect(
    page.getByText("No visible objects in this bucket."),
  ).toBeVisible();
});

test("storage browser shows denied access without exposing bucket data", async ({
  page,
}) => {
  await login(page);
  await create(page, "StorageDenied");
  await page.route(/\/v1\/projects\/[^/]+\/buckets(?:\?.*)?$/, (route) =>
    route.fulfill({
      status: 403,
      json: {
        code: "PERMISSION_DENIED",
        message: "Permission denied.",
        request_id: "test",
      },
    }),
  );
  await button(page, "Storage").click();
  await expect(page.getByText("Permission denied.")).toBeVisible();
  await expect(page.getByText("Secret Bucket")).toHaveCount(0);
});
async function policy(
  p,
  action,
  rules = '[{"effect":"allow","expression":{"op":"true"}}]',
) {
  await p.getByLabel("Policy action").selectOption("record." + action);
  await button(p, "Edit rules").click();
  await dialog(p).getByLabel("Rules JSON").fill(rules);
  await confirm(p, "Replace rules");
}
async function accessibility(page) {
  const { violations } = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"])
    .analyze();
  expect(
    violations.map((x) => ({ id: x.id, nodes: x.nodes.map((n) => n.target) })),
  ).toEqual([]);
}
test(
  "operator configures scoped data, invites a user and revokes access",
  { tag: "@workflow" },
  async ({ page, browser }) => {
    const seen = new Set();
    page.on("request", (r) => seen.add(new URL(r.url()).origin));
    await login(page);
    await create(page, "Orchard");
    const project = await page.locator("dd code").innerText();
    await create(page, "Harbor");
    await button(page, "Harbor").click();
    await dialog(page)
      .getByRole("button", { name: /Orchard/ })
      .click();
    await expect(page.locator("dd code")).toHaveText(project);
    await button(page, "Database").click();
    await button(page, "Create collection").click();
    await accessibility(page);
    await dialog(page).getByLabel("Collection name").fill("Readings");
    await dialog(page).getByLabel("Field name").fill("amount");
    await dialog(page).getByLabel("Field type").selectOption("integer");
    await button(dialog(page), "Create collection").click();
    await expect(page.getByRole("heading", { name: "Readings" })).toBeVisible();
    await expect(
      page.getByText("Permission denied.", { exact: false }).first(),
    ).toBeVisible();
    await page.getByText("Preview an expression", { exact: true }).click();
    await button(page, "Run preview").click();
    await expect(
      page.getByText("Expression matches the sample."),
    ).toBeVisible();
    for (const action of ["read", "write", "delete"])
      await policy(page, action);
    await button(page, "Create record").click();
    await dialog(page)
      .getByLabel("Record data JSON")
      .fill('{"amount":9223372036854775807}');
    await button(dialog(page), "Create record").click();
    await expect(
      page.getByRole("cell", { name: /9223372036854775807/ }),
    ).toBeVisible();
    await button(page, "Edit").click();
    await expect(dialog(page).getByLabel("Record data JSON")).toHaveValue(
      /9223372036854775807/,
    );
    await dialog(page)
      .getByLabel("Record data JSON")
      .fill('{"amount":-9223372036854775808}');
    await confirm(page, "Update record");
    await expect(
      page.getByRole("cell", { name: /-9223372036854775808/ }),
    ).toBeVisible();
    await button(page, "Delete").click();
    await page.keyboard.press("Escape");
    await expect(button(page, "Delete")).toBeFocused();
    await button(page, "Delete").click();
    await confirm(page, "Delete record");
    await expect(
      page.getByText("No visible records on this page."),
    ).toBeVisible();
    // Populate two real pages through the same public API as the console.
    const collection = await page
      .getByRole("heading", { name: "Readings" })
      .locator("..")
      .locator("p code")
      .first()
      .innerText();
    const path =
      "/v1/projects/" + project + "/collections/" + collection + "/records";
    await page.evaluate(async (path) => {
      const state = await (await fetch("/v1/auth/browser/csrf")).json();
      for (let i = 0; i < 26; i++) {
        const response = await fetch(path, {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            "X-Nucleus-CSRF": state.csrf_token,
          },
          body: JSON.stringify({ data: { amount: i } }),
        });
        if (response.status !== 201)
          throw new Error("Could not seed paginated test records");
      }
    }, path);
    await button(page, "Refresh view").click();
    await page.getByRole("button", { name: /Readings/ }).click();
    const records = page.getByRole("table").first();
    await expect(records.getByRole("row")).toHaveCount(26);
    await button(page, "Next page").click();
    await expect(records.getByRole("row")).toHaveCount(2);
    await policy(page, "read", "[]");
    await expect(page.getByRole("alert")).toContainText("Permission denied");
    await expect(page.getByRole("table")).toHaveCount(0);
    await policy(page, "read");
    await expect(records.getByRole("row")).toHaveCount(26);
    await expect(button(page, "Previous page")).toBeDisabled();
    await button(page, "Authentication").click();
    await button(page, "Invite user").click();
    await dialog(page)
      .getByLabel("Invitation email")
      .fill("orchard-user@example.test");
    await confirm(page, "Invite user");
    const link = await dialog(page).getByLabel("Invitation link").inputValue();
    const other = await browser.newContext({ baseURL: origin });
    const user = await other.newPage();
    try {
      await user.goto(link);
      expect(new URL(user.url()).hash).toBe("");
      await user.getByLabel("New password").fill(password);
      await user.getByLabel("Repeat password").fill(password);
      await button(user, "Set password").click();
      await expect(
        user.getByRole("heading", { name: "Invitation accepted" }),
      ).toBeVisible();
      await button(dialog(page), "Close dialog").click();
      await button(page, "Refresh view").click();
      await button(page, "Grant role").click();
      await dialog(page)
        .getByRole("combobox", { name: "Role", exact: true })
        .selectOption("developer");
      await confirm(page, "Grant role");
      await login(user, "orchard-user@example.test", project);
      await user.reload();
      await expect(
        user.getByRole("heading", { name: "Overview" }),
      ).toBeVisible();
      await button(user, "Database").click();
      await expect(
        user.getByRole("button", { name: /Readings/ }),
      ).toBeVisible();
      await button(user, "Authentication").click();
      await expect(user.getByRole("alert")).toContainText("Permission denied");
      await button(page, "Sessions").click();
      await button(page, "Revoke session").click();
      await confirm(page, "Revoke session");
      await user.reload();
      await expect(
        user.getByRole("heading", { name: "Sign in" }),
      ).toBeVisible();
      // A revoked browser can explicitly authenticate again without clearing its cookies.
      await login(user, "orchard-user@example.test", project);
      await button(page, "Memberships").click();
      const roleRow = page.getByRole("row").filter({ hasText: "developer" });
      await button(roleRow, "Revoke role").click();
      await confirm(page, "Revoke role");
      await button(page, "Users").click();
      await button(page, "Disable").click();
      await confirm(page, "Disable user");
    } finally {
      await other.close();
    }
    await button(page, "Audit").click();
    await expect(
      page.getByRole("cell", { name: "user.disable", exact: true }),
    ).toBeVisible();
    await button(page, "Database").click();
    await page.getByRole("button", { name: /Readings/ }).click();
    await expect(page.getByRole("table").getByRole("row")).toHaveCount(26);
    await page.context().clearCookies();
    await button(page, "Sign out").click();
    await expect(page.getByRole("heading", { name: "Sign in" })).toBeVisible();
    await expect(page.getByRole("table")).toHaveCount(0);
    expect([...seen]).toEqual([origin]);
  },
);
test("browser guards, keyboard, accessible feedback and narrow layout", async ({
  page,
}) => {
  await page.goto("/console/");
  await accessibility(page);
  await page.getByLabel("Email", { exact: true }).fill("auditor@example.test");
  await page
    .getByLabel("Password", { exact: true })
    .fill("incorrect sample passphrase");
  await button(page, "Sign in").click();
  await expect(page.getByRole("alert")).toContainText(
    "Authentication required",
  );
  await login(page, "auditor@example.test");
  await expect(button(page, "Create project")).toHaveCount(0);
  await expect(page.getByText("No project selected.")).toBeVisible();
  await page.keyboard.press("Control+Home");
  await button(page, "Select project").focus();
  await page.keyboard.press("Enter");
  await expect(
    dialog(page).getByText("No projects available for this account."),
  ).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(button(page, "Select project")).toBeFocused();
  for (const scheme of ["light", "dark"]) {
    await page.emulateMedia({ colorScheme: scheme });
    await accessibility(page);
  }
  await page.setViewportSize({ width: 320, height: 720 });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBeTruthy();
  const denied = await page.evaluate(
    async () =>
      (
        await fetch("/v1/projects", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: '{"name":"Blocked","slug":"blocked"}',
        })
      ).status,
  );
  expect(denied).toBe(403);
  let resume;
  const hold = new Promise((r) => (resume = r));
  await page.route("**/v1/audit?*", async (r) => {
    await hold;
    await r.fulfill({
      status: 503,
      contentType: "application/json",
      body: '{"message":"Service unavailable.","request_id":"fixture"}',
    });
  });
  await button(page, "Audit").click();
  await expect(
    page.getByRole("status").filter({ hasText: "Loading audit events" }),
  ).toBeVisible();
  resume();
  await expect(page.getByRole("alert")).toContainText("Service unavailable.");
});
