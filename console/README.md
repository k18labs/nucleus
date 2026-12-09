# Administration console

Run `nucleus init`, then `nucleus operator enroll --config nucleus.toml` in a local terminal before starting the server. Open `/console/` on the configured public origin. The default is `http://localhost:8080/console/`. Operator accounts can create a project or adopt the reserved starter using the ID printed by local `nucleus init` or `nucleus doctor --config nucleus.toml`. The latter also reports whether adoption has already occurred. A project user signs in using their project ID, email and password.

Overview shows the actual liveness and readiness probes. Database provides a typed schema editor, versioned policy replacement, a sample expression preview, and paginated record CRUD. Authentication provides invitation, membership, account and session administration. Audit pages show server-returned events and request IDs. If an action is denied, the role or policy must be changed by an authorized administrator.

The embedded assets are versioned in Git. From the repository root, use the following to regenerate and check them.

```sh
npm ci
npm run build:console
npx playwright install chromium
npm run test:console
go build ./...
```

The Chromium tests use temporary SQLite databases, randomly generated fixture credentials, ephemeral loopback listeners and separate browser profiles. Each installation uses the production authentication rate limits. They exercise the embedded production files, both account types, project switching, policies, invitations, role and session changes, and pagination. Accessibility checks cover selected WCAG A/AA rules in light and dark themes, keyboard dialog dismissal and focus restoration, status/error announcements, and reflow at 320 CSS pixels. Full WCAG 2.2 AA conformance requires broader manual testing with assistive technologies.

Edit source in `console/src` and rebuild after a change. The service embeds the checked-in files in `console/dist`. Deployment needs only the Go executable and configured data directory. The local dependency notices are also included in the executable.
