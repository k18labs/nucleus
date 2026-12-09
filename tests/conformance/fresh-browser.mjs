import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { chromium, expect } from "@playwright/test";
import { createNodeClient, MemoryTokenProvider } from "@k18labs/nucleus/node";

const { origin, starter, operatorPassword, userPassword } = JSON.parse(readFileSync(0, "utf8"));
const browser = await chromium.launch();
const button = (page, name) => page.getByRole("button", { name, exact: true });
const dialog = (page) => page.getByRole("dialog");
const email = "app@example.test";

async function signIn(page, email, password, project) {
  await page.goto(origin + "/console/");
  if (project) {
    await page.getByLabel("Account type").selectOption("project");
    await page.getByLabel("Project ID").fill(project);
  }
  await page.getByLabel("Email", {exact: true}).fill(email);
  await page.getByLabel("Password", {exact: true}).fill(password);
  await button(page, "Sign in").click();
  await expect(page.getByRole("heading", { name: "Overview", exact: true })).toBeVisible();
}

async function confirm(page, name) {
  await expect(dialog(page).getByText("Password verified for this session.")).toBeVisible();
  await button(dialog(page), name).click();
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
  process.stdout.write(JSON.stringify({collection, record: row.id}));
} finally {
  await browser.close();
}
