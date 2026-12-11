import { test, expect } from "@playwright/test";

const password = process.env.NUCLEUS_TEST_PASSWORD;

test("browser login uses same-origin cookies for ticket, websocket upgrade and event", { tag: "@realtime" }, async ({ page }) => {
  await page.goto("/console/");
  await page.getByLabel("Email", { exact: true }).fill("operator@example.test");
  await page.getByLabel("Password", { exact: true }).fill(password);
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  const verifyHeading = page.getByRole("heading", { name: "Verify your identity", exact: true });
  await expect(verifyHeading).toBeVisible();
  if (await verifyHeading.count()) {
    const code = JSON.parse(process.env.NUCLEUS_TEST_OPERATOR_RECOVERY || "[]")[0];
    if (!code) throw new Error("Missing test recovery code");
    await page.getByLabel("TOTP or recovery code", { exact: true }).fill(code);
    await page.getByRole("button", { name: "Verify", exact: true }).click();
  }
  await expect(page.getByRole("heading", { name: "Overview", exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Create project", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Project name").fill("RealtimeBrowser");
  await dialog.getByLabel("Project slug").fill("realtime-browser");
  await dialog.getByLabel("Confirm your password").fill(password);
  await dialog.getByLabel("Authenticator code or recovery code").fill(JSON.parse(process.env.NUCLEUS_TEST_OPERATOR_RECOVERY || "[]")[1]);
  await page.getByRole("button", { name: "Create project", exact: true }).last().click();
  await expect(page.locator("dd").filter({ hasText: /^RealtimeBrowser$/ })).toBeVisible();

  const socketState = await page.evaluate(async () => {
    async function request(path, method = "GET", body) {
      const stateResponse = await fetch("/v1/auth/browser/csrf", { credentials: "same-origin" });
      const state = await stateResponse.json();
      const headers = { "X-Nucleus-Session": state.session_id };
      if (method !== "GET") headers["X-Nucleus-CSRF"] = state.csrf_token;
      if (body !== undefined) headers["Content-Type"] = "application/json";
      const response = await fetch(path, { method, credentials: "same-origin", headers, body: body === undefined ? undefined : JSON.stringify(body) });
      if (!response.ok) throw new Error(`${method} ${path} returned ${response.status}: ${await response.text()}`);
      return response.status === 204 ? undefined : response.json();
    }
    const projects = await request("/v1/projects");
    const project = projects.items.find((item) => item.slug === "realtime-browser");
    if (!project) throw new Error("created project was not returned to the browser session");
    const root = `/v1/projects/${encodeURIComponent(project.id)}`;
    const collection = await request(`${root}/collections`, "POST", { name: "browser-events", schema: { fields: { value: { type: "integer" } } } });
    for (const action of ["record.read", "record.write"]) {
      const policyPath = `${root}/collections/${encodeURIComponent(collection.id)}/policies/${action}`;
      const current = await request(policyPath);
      await request(policyPath, "PUT", { expected_version: current.version, rules: [{ effect: "allow", expression: { op: "true" } }] });
    }
    const ticket = await request(`${root}/realtime/tickets`, "POST", {});
    const wsURL = new URL("/v1/realtime", location.origin);
    wsURL.protocol = wsURL.protocol === "https:" ? "wss:" : "ws:";
    const socket = new WebSocket(wsURL, ["nucleus.v1", `nucleus.auth.${ticket.ticket}`]);
    const opened = new Promise((resolve, reject) => {
      socket.addEventListener("open", resolve, { once: true });
      socket.addEventListener("error", () => reject(new Error("native browser WebSocket handshake failed")), { once: true });
    });
    await opened;
    if (socket.protocol !== "nucleus.v1") throw new Error(`negotiated ${socket.protocol}`);
    const subscribed = new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error("subscribe response timed out")), 3000);
      socket.addEventListener("message", (event) => {
        const message = JSON.parse(event.data);
        if (message.type === "error") { clearTimeout(timeout); reject(new Error(message.message)); }
        if (message.type === "subscribed") { clearTimeout(timeout); resolve(); }
      });
    });
    socket.send(JSON.stringify({ type: "subscribe", request_id: "browser-r1", subscription_id: "browser-s1", collection_id: collection.id }));
    await subscribed;
    const event = new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error("browser realtime event timed out")), 3000);
      socket.addEventListener("message", (messageEvent) => {
        const message = JSON.parse(messageEvent.data);
        if (message.type === "error") { clearTimeout(timeout); reject(new Error(message.message)); }
        if (message.type === "event") { clearTimeout(timeout); resolve(message); }
      });
    });
    await request(`${root}/collections/${encodeURIComponent(collection.id)}/records`, "POST", { data: { value: 1 } });
    const received = await event;
    socket.close(1000, "test complete");
    return { projectId: project.id, collectionId: collection.id, eventType: received.event_type };
  });
  expect(socketState.projectId).toBeTruthy();
  expect(socketState.collectionId).toBeTruthy();
  expect(socketState.eventType).toBe("record.created");
});
