import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createHmac } from "node:crypto";
import { chromium, expect } from "@playwright/test";
import { createNodeClient, MemoryTokenProvider } from "@k18labs/nucleus/node";

const { origin, starter, operatorPassword, userPassword } = JSON.parse(readFileSync(0, "utf8"));
const browser = await chromium.launch();
const button = (page, name) => page.getByRole("button", { name, exact: true });
const dialog = (page) => page.getByRole("dialog");
const email = "app@example.test";
const recoveryCodes = [];
let factorAttempts = 0;
const trackedContexts = new WeakSet();

async function waitForFactorBudget(page) {
  const context = page.context();
  if (!trackedContexts.has(context)) {
    trackedContexts.add(context);
    context.on("request", request => {
      const path = new URL(request.url()).pathname;
      if (/\/auth\/browser\/operator\/(step-up|recovery-codes\/regenerate|session\/complete|enrollment\/(begin|confirm))$/.test(path)) factorAttempts++;
    });
  }
  if (factorAttempts < 5) return;
  await page.waitForTimeout(60_000 - (Date.now() % 60_000) + 300);
  factorAttempts = 0;
}

function decodeBase32(secret) {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  let bits = 0, value = 0; const bytes = [];
  for (const c of secret) { value = (value << 5) | alphabet.indexOf(c); bits += 5; if (bits >= 8) bytes.push((value >>> (bits -= 8)) & 255); }
  return Buffer.from(bytes);
}
function totp(secret, now = Date.now()) {
  const counter = Buffer.alloc(8); counter.writeBigUInt64BE(BigInt(Math.floor(now / 30_000)));
  const digest = createHmac("sha1", decodeBase32(secret)).update(counter).digest();
  const offset = digest[digest.length - 1] & 15;
  const binary = ((digest[offset] & 127) << 24) | ((digest[offset + 1] & 255) << 16) | ((digest[offset + 2] & 255) << 8) | (digest[offset + 3] & 255);
  return String(binary % 1_000_000).padStart(6, "0");
}

async function nextRecoveryCode(page) {
  if (recoveryCodes.length <= 1) {
    await waitForFactorBudget(page);
    const proof = recoveryCodes.shift();
    assert.ok(proof, "operator recovery codes are available for rotation");
    const fresh = await page.evaluate(async ({ password, proof }) => {
      const state = await (await fetch("/v1/auth/browser/csrf")).json();
      const response = await fetch("/v1/auth/browser/operator/recovery-codes/regenerate", {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-Nucleus-CSRF": state.csrf_token, "X-Nucleus-Session": state.session_id },
        body: JSON.stringify({ password, code: proof }),
      });
      if (!response.ok) throw new Error("Recovery-code rotation failed with HTTP " + response.status);
      return (await response.json()).recovery_codes;
    }, { password: operatorPassword, proof });
    recoveryCodes.splice(0, recoveryCodes.length, ...fresh);
  }
  return recoveryCodes.shift();
}

async function signIn(page, email, password, project) {
  await page.goto(origin + "/console/");
  if (project) {
    await page.getByLabel("Account type").selectOption("project");
    await page.getByLabel("Project ID").fill(project);
  }
  await page.getByLabel("Email", {exact: true}).fill(email);
  await page.getByLabel("Password", {exact: true}).fill(password);
  await waitForFactorBudget(page);
  await button(page, "Sign in").click();
  if (!project) {
    await expect(page.locator(".entry-card h1")).toHaveText(/^(Set up authenticator|Verify your identity)$/);
    if (await page.getByRole("heading", { name: "Set up authenticator", exact: true }).count()) {
      const uriCode = page.locator(".entry-card code").first();
      await expect(uriCode).toContainText("otpauth://");
      const uri = await uriCode.textContent();
      const secret = new URL(uri).searchParams.get("secret");
      await page.getByLabel("Authenticator code", { exact: true }).fill(totp(secret));
      await waitForFactorBudget(page);
      await button(page, "Confirm setup").click();
      await expect(page.getByRole("heading", { name: "Save recovery codes", exact: true })).toBeVisible();
      recoveryCodes.push(...await page.locator(".recovery-codes code").allTextContents());
      await waitForFactorBudget(page);
      await button(page, "I saved my recovery codes").click();
    } else {
      await expect(page.getByRole("heading", { name: "Verify your identity", exact: true })).toBeVisible();
      await page.getByLabel("TOTP or recovery code", { exact: true }).fill(await nextRecoveryCode(page));
      await waitForFactorBudget(page);
      await button(page, "Verify").click();
    }
  }
  await expect(page.getByRole("heading", { name: "Overview", exact: true })).toBeVisible();
}

async function confirm(page, name) {
  const passwordField = dialog(page).getByLabel("Confirm your password");
  if (await passwordField.count()) await passwordField.fill(operatorPassword);
  const factor = dialog(page).getByLabel("Authenticator code or recovery code");
  if (await factor.count()) await factor.fill(await nextRecoveryCode(page));
  await waitForFactorBudget(page);
  const stepUp = page.waitForResponse(response => response.url().endsWith("/v1/auth/browser/operator/step-up"));
  await button(dialog(page), name).click();
  const stepUpResponse = await stepUp;
  if (!stepUpResponse.ok()) throw new Error(name + " step-up failed with HTTP " + stepUpResponse.status() + ": " + await stepUpResponse.text());
  try {
    if (name === "Invite user") await expect(dialog(page).getByLabel("Invitation link")).toBeVisible({ timeout: 5000 });
    else await expect(dialog(page)).toHaveCount(0, { timeout: 5000 });
  } catch (error) {
    const message = await dialog(page).getByRole("alert").textContent().catch(() => "");
    throw new Error(name + " failed" + (message ? ": " + message : ""), { cause: error });
  }
}

try {
  const admin = await browser.newPage();
  await signIn(admin, "first@example.test", operatorPassword);
  await button(admin, "Adopt starter").click();
  await dialog(admin).getByLabel("Starter project ID").fill(starter);
  await confirm(admin, "Adopt starter project");
  await expect(admin.locator("dd code")).toHaveText(starter);

  await button(admin, "Authentication").click();
  await button(admin, "Invite user").click();
  await dialog(admin).getByLabel("Invitation email").fill(email);
  await confirm(admin, "Invite user");
  const link = await dialog(admin).getByLabel("Invitation link").inputValue();
  const user = await browser.newPage();
  await user.goto(link);
  assert.equal(new URL(user.url()).hash, "");
  await user.getByLabel("New password").fill(userPassword);
  await user.getByLabel("Repeat password").fill(userPassword);
  await button(user, "Set password").click();
  await expect(user.getByRole("heading", {name: "Invitation accepted"})).toBeVisible();
  await button(dialog(admin), "Close dialog").click();
  await button(admin, "Refresh view").click();
  await button(admin, "Grant role").click();
  await dialog(admin).getByRole("combobox", {name: "Role", exact: true}).selectOption("application user");
  await confirm(admin, "Grant role");
  await signIn(user, email, userPassword, starter);
  await expect(user.locator("dd code")).toHaveText(starter);

  await button(admin, "Database").click();
  await button(admin, "Create collection").click();
  await dialog(admin).getByLabel("Collection name").fill("Observations");
  await dialog(admin).getByLabel("Field name").fill("count");
  await dialog(admin).getByLabel("Field type").selectOption("integer");
  await button(dialog(admin), "Create collection").click();
  const heading = admin.getByRole("heading", {name: "Observations"});
  await expect(heading).toBeVisible();
  const collection = await heading.locator("..").locator("p code").first().innerText();
  const tokens = new MemoryTokenProvider();
  const client = createNodeClient({origin, projectId: starter, tokens});
  await client.login(email, userPassword);
  await assert.rejects(client.createRecord(collection, {count: 42}), e => e.status === 403);
  for (const action of ["read", "write"]) {
    await admin.getByLabel("Policy action").selectOption("record." + action);
    await button(admin, "Edit rules").click();
    await dialog(admin).getByLabel("Rules JSON").fill('[{"effect":"allow","expression":{"op":"true"}}]');
    await confirm(admin, "Replace rules");
    await expect(dialog(admin)).toHaveCount(0);
  }
  const row = await client.createRecord(collection, {count: 42});
  const recordPath = "/v1/projects/" + starter + "/collections/" + collection + "/records/" + row.id;
  const restRow = await user.evaluate(async path => {
    const response = await fetch(path);
    if (!response.ok) throw new Error("REST record read failed with HTTP " + response.status);
    return response.json();
  }, recordPath);
  assert.equal(restRow.id, row.id);
  assert.equal(restRow.data.count, 42);
  await client.logout();
  await button(admin, "Sign out").click();
  await expect(admin.getByRole("heading", { name: "Sign in", exact: true })).toBeVisible();
  await signIn(admin, "first@example.test", operatorPassword);
  process.stdout.write(JSON.stringify({collection, record: row.id}));
} finally {
  await browser.close();
}
