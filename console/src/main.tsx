import { useEffect, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import {
  Client,
  probe,
  projectPath,
  request,
  signIn,
  type OperatorMFAFlow,
  type Page,
  type Project,
} from "./api";
import {
  Field,
  Form,
  List,
  Modal,
  Notice,
  Password,
  Section,
  Table,
  message,
  useResource,
  val,
} from "./ui";
import { Database } from "./database";
import { Authentication } from "./users";
import { Storage } from "./storage";
import "./style.css";

const invitation =
  location.pathname === "/console/invite"
    ? new URLSearchParams(location.hash.slice(1))
    : null;
if (invitation) history.replaceState(null, "", location.pathname);
function Brand() {
  return (
    <div className="brand">
      <span className="mark" aria-hidden="true">
        n
      </span>
      <span>nucleus</span>
      <small>K18LABS</small>
    </div>
  );
}
function SignIn({
  done,
  initialProject = "",
  initialError = "",
}: {
  done: () => void;
  initialProject?: string;
  initialError?: string;
}) {
  const [kind, setKind] = useState(initialProject ? "project" : "operator"),
    [stage, setStage] = useState<"password" | "loading" | "verify" | "enroll" | "recovery">("password"),
    [error, setError] = useState(initialError),
    [provisioningURI, setProvisioningURI] = useState(""),
    [challengeExpiresAt, setChallengeExpiresAt] = useState(""),
    [recoveryCodes, setRecoveryCodes] = useState<string[]>([]);
  const proofAction = useRef<((code: string) => Promise<void>) | null>(null),
    acknowledge = useRef<(() => void) | null>(null),
    cancel = useRef<(() => void) | null>(null);
  async function collectMFA(flow: OperatorMFAFlow) {
    setError("");
    setChallengeExpiresAt(flow.challengeExpiresAt);
    await new Promise<void>((resolve, reject) => {
      cancel.current = () => reject(new Error("Sign-in was canceled. Start again."));
      if (!flow.enrollmentRequired) {
        setStage("verify");
        proofAction.current = async (code) => {
          try {
            await flow.completeLogin(code);
            proofAction.current = null;
            cancel.current = null;
            setStage("password");
            resolve();
          } catch (e) {
            setError(message(e));
          }
        };
        return;
      }
      setStage("loading");
      flow
        .beginEnrollment()
        .then(({ provisioning_uri }) => {
          setProvisioningURI(provisioning_uri);
          setStage("enroll");
        })
        .catch(reject);
      proofAction.current = async (code) => {
        try {
          const result = await flow.confirmEnrollment(code);
          setProvisioningURI("");
          setRecoveryCodes(result.recovery_codes);
          setStage("recovery");
          acknowledge.current = () => {
            setRecoveryCodes([]);
            proofAction.current = null;
            cancel.current = null;
            acknowledge.current = null;
            setStage("password");
            resolve();
          };
        } catch (e) {
          setError(message(e));
        }
      };
    });
  }
  async function submitCode(form: FormData) {
    const action = proofAction.current;
    if (!action) throw new Error("The MFA challenge is unavailable. Start again.");
    await action(val(form, "code"));
  }
  return (
    <main className="entry">
      <Brand />
      <div className="entry-card">
        {stage === "password" ? (
          <>
            <h1>Sign in</h1>
            <Notice error={error} />
            <Form
              label="Sign in"
              action="Sign in"
              submit={async (f) => {
                try {
                  const project = kind === "project" ? val(f, "project") : undefined;
                  if (!project) sessionStorage.setItem("nucleus.console.pending-login.v1", "1");
                  await signIn(val(f, "email"), val(f, "password"), project, collectMFA);
                  sessionStorage.removeItem("nucleus.console.pending-login.v1");
                  done();
                } catch (e) {
                  sessionStorage.removeItem("nucleus.console.pending-login.v1");
                  setError(message(e));
                  setStage("password");
                }
              }}
            >
              <label>
                Account type
                <select value={kind} onChange={(e) => setKind(e.target.value)}>
                  <option value="operator">Platform operator</option>
                  <option value="project">Project user</option>
                </select>
              </label>
              {kind === "project" && (
                <Field label="Project ID" name="project" defaultValue={initialProject} />
              )}
              <Field label="Email" name="email" type="email" autoComplete="username" />
              <Field label="Password" name="password" type="password" autoComplete="current-password" />
            </Form>
          </>
        ) : stage === "loading" ? (
          <>
            <h1>Set up authenticator</h1>
            <p role="status">Preparing a one-time authenticator setup…</p>
          </>
        ) : stage === "verify" ? (
          <>
            <h1>Verify your identity</h1>
            <p>Enter a TOTP code or an unused recovery code.</p>
            <p>Challenge expires at {new Date(challengeExpiresAt).toLocaleTimeString()}.</p>
            <Notice error={error} />
            <Form label="Verify your identity" action="Verify" submit={submitCode}>
              <Field label="TOTP or recovery code" name="code" autoComplete="one-time-code" />
            </Form>
            <button className="tertiary" onClick={() => cancel.current?.()}>Start over</button>
          </>
        ) : stage === "enroll" ? (
          <>
            <h1>Set up authenticator</h1>
            <p>Add this TOTP account to an authenticator app. The setup link and key are shown once.</p>
            <p><code>{provisioningURI}</code></p>
            <p>Manual setup key: <code>{new URL(provisioningURI).searchParams.get("secret")}</code></p>
            <p>Challenge expires at {new Date(challengeExpiresAt).toLocaleTimeString()}.</p>
            <Notice error={error} />
            <Form label="Confirm authenticator" action="Confirm setup" submit={submitCode}>
              <Field label="Authenticator code" name="code" autoComplete="one-time-code" />
            </Form>
            <button className="tertiary" onClick={() => cancel.current?.()}>Start over</button>
          </>
        ) : (
          <>
            <h1>Save recovery codes</h1>
            <p>These codes are shown once. Store them somewhere safe before continuing.</p>
            <ul className="recovery-codes">{recoveryCodes.map((code) => <li key={code}><code>{code}</code></li>)}</ul>
            <button className="primary" onClick={() => acknowledge.current?.()}>I saved my recovery codes</button>
          </>
        )}
      </div>
    </main>
  );
}
function InviteLanding() {
  const [accepted, setAccepted] = useState(false),
    [project] = useState(() => invitation?.get("project_id") || "");
  if (accepted)
    return (
      <main className="entry">
        <Brand />
        <h1>Invitation accepted</h1>
        <p>Your administrator can now assign your project role.</p>
        <a href={"/console/?project=" + encodeURIComponent(project)}>
          Continue to sign in
        </a>
      </main>
    );
  const token = invitation?.get("token");
  return (
    <main className="entry">
      <Brand />
      <div className="entry-card">
        <h1>Accept invitation</h1>
        {project && token ? (
          <Form
            label="Accept invitation"
            action="Set password"
            submit={async (f) => {
              const password = val(f, "password");
              if (password !== val(f, "confirm"))
                throw new Error("Passwords must match.");
              await request(
                projectPath(project) + "/auth/invitations/complete",
                "POST",
                { token, password },
                {},
                undefined,
                "omit",
              );
              invitation?.delete("token");
              setAccepted(true);
            }}
          >
            <p>
              Choose a password for project <code>{project}</code>.
            </p>
            <Field
              label="New password"
              type="password"
              name="password"
              autoComplete="new-password"
            />
            <Field
              label="Repeat password"
              type="password"
              name="confirm"
              autoComplete="new-password"
            />
          </Form>
        ) : (
          <Notice error="Open the full invitation link supplied by your administrator." />
        )}
      </div>
    </main>
  );
}

function Overview({
  client,
  project,
  canCreate,
  onProject,
}: {
  client: Client;
  project?: Project;
  canCreate: boolean;
  onProject: (p: Project) => void;
}) {
  const [revision, setRevision] = useState(0),
    [dialog, setDialog] = useState(""),
    [notice, setNotice] = useState("");
  const health = useResource(
    async (signal) =>
      Promise.all(
        ["live", "ready"].map(async (name) => {
          const res = await fetch("/health/" + name, {
            signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]),
            cache: "no-store",
            mode: "same-origin",
          });
          return { name, ok: res.ok };
        }),
      ),
    [revision],
  );
  return (
    <>
      <Section
        title="Service health"
        action={
          <button onClick={() => setRevision((n) => n + 1)}>Check again</button>
        }
      >
        <Notice error={health.error} />
        {!health.value && !health.error && (
          <p role="status">Checking health…</p>
        )}
        <div className="health">
          {health.value?.map((x) => (
            <div key={x.name}>
              <span>{x.name === "live" ? "Liveness" : "Readiness"}</span>
              <strong>
                <i className={x.ok ? "up" : "down"} />
                {x.ok ? (x.name === "live" ? "Live" : "Ready") : "Unavailable"}
              </strong>
            </div>
          ))}
        </div>
      </Section>
      <Section
        title="Project"
        action={
          canCreate && (
            <div className="actions">
              <button onClick={() => setDialog("Adopt starter project")}>
                Adopt starter
              </button>
              <button
                className="primary"
                onClick={() => setDialog("Create project")}
              >
                Create project
              </button>
            </div>
          )
        }
      >
        {project ? (
          <dl>
            <dt>Project name</dt>
            <dd>{project.name}</dd>
            <dt>Project ID</dt>
            <dd>
              <code>{project.id}</code>
            </dd>
            <dt>Slug</dt>
            <dd>{project.slug}</dd>
          </dl>
        ) : (
          <p className="empty">No project selected.</p>
        )}
      </Section>
      <p role="status">{notice}</p>
      {dialog && (
        <Modal title={dialog} close={() => setDialog("")}>
          <Form
            label={dialog}
            action={dialog}
            submit={async (f) => {
              const write = await client.confirm(val(f, "proof"), val(f, "factor_code"));
              const p =
                dialog === "Create project"
                  ? await write<Project>("/v1/projects", "POST", {
                      name: val(f, "name"),
                      slug: val(f, "slug"),
                    })
                  : await write<Project>(
                      projectPath(val(f, "id")) + "/adopt-starter",
                      "POST",
                    );
              setDialog("");
              onProject(p);
              setNotice(p.name + " selected.");
            }}
          >
            {dialog === "Create project" ? (
              <>
                <Field label="Project name" name="name" />
                <Field label="Project slug" name="slug" />
              </>
            ) : (
              <>
                <p>
                  On the server, run{" "}
                  <code>nucleus doctor --config nucleus.toml</code> and enter
                  the unowned starter project ID.
                </p>
                <Field label="Starter project ID" name="id" />
              </>
            )}
            <Password client={client} />
          </Form>
        </Modal>
      )}
    </>
  );
}
type AuditRow = {
  id: string;
  action: string;
  outcome: string;
  target_type: string;
  target_id: string;
  actor_id?: string;
  request_id: string;
  created_at: string;
};
function Audit({ client, project }: { client: Client; project?: Project }) {
  const [platform, setPlatform] = useState(!project);
  const path = platform
    ? "/v1/audit"
    : project
      ? projectPath(project.id) + "/audit"
      : "";
  return (
    <Section title="Audit events">
      {!client.project && project && (
        <label>
          Event scope
          <select
            value={platform ? "platform" : "project"}
            onChange={(e) => setPlatform(e.target.value === "platform")}
          >
            <option value="project">Current project</option>
            <option value="platform">Platform</option>
          </select>
        </label>
      )}
      {path && (
        <List<AuditRow>
          key={path}
          label="Audit events"
          client={client}
          path={path}
          empty="No events on this page."
          render={(rows) => (
            <Table head={["Action", "Outcome", "Time (UTC)", "Details"]}>
              {rows.map((r) => (
                <tr key={r.id}>
                  <td>{r.action}</td>
                  <td>{r.outcome}</td>
                  <td>{new Date(r.created_at).toISOString()}</td>
                  <td>
                    <details>
                      <summary>Details</summary>
                      <dl>
                        <dt>Target</dt>
                        <dd>
                          {r.target_type} <code>{r.target_id}</code>
                        </dd>
                        <dt>Actor</dt>
                        <dd>{r.actor_id || "System"}</dd>
                        <dt>Request</dt>
                        <dd>
                          <code>{r.request_id}</code>
                        </dd>
                      </dl>
                    </details>
                  </td>
                </tr>
              ))}
            </Table>
          )}
        />
      )}
    </Section>
  );
}
const screens = [
  "Overview",
  "Database",
  "Authentication",
  "Storage",
  "Audit",
] as const;
type Screen = (typeof screens)[number];
const icons: Record<Screen, string> = {
  Overview: "◫",
  Database: "▤",
  Authentication: "♙",
  Storage: "▣",
  Audit: "≡",
};
function Workspace({ client, reset }: { client: Client; reset: () => void }) {
  const [screen, setScreen] = useState<Screen>("Overview"),
    [error, setError] = useState(""),
    [selected, setSelected] = useState(""),
    [reload, setReload] = useState(0),
    [revision, setRevision] = useState(0);
  const [switchOpen, setSwitch] = useState(false),
    [signingOut, setSigningOut] = useState(false);
  const first = useResource(
    (signal) =>
      client.call<Page<Project>>(
        "/v1/projects?limit=25",
        "GET",
        undefined,
        {},
        signal,
      ),
    [client, reload],
  );
  const [chosen, setChosen] = useState<Project>();
  const project = selected ? chosen : first.value?.items?.[0];
  const profile = useResource(
    (signal) =>
      client.project
        ? Promise.resolve({ platform_role: "" })
        : client.call<{ platform_role: string }>(
            "/v1/auth/operator/me",
            "GET",
            undefined,
            {},
            signal,
          ),
    [client],
  );
  const select = (p: Project) => {
    setChosen(p);
    setSelected(p.id);
    setSwitch(false);
    setReload((n) => n + 1);
  };
  useEffect(() => {
    document.title = screen + " · nucleus";
  }, [screen]);
  return (
    <div className="shell">
      <a className="skip" href="#content">
        Skip to content
      </a>
      <aside>
        <Brand />
        <nav aria-label="Console">
          {screens
            .filter((name) => name !== "Storage" || !!project)
            .map((name) => (
              <button
                key={name}
                aria-current={screen === name ? "page" : undefined}
                onClick={() => setScreen(name)}
              >
                <span className="nav-icon" aria-hidden="true">
                  {icons[name]}
                </span>
                {name}
              </button>
            ))}
        </nav>
        <div className="account">
          <a href="/console/licenses">Software licenses</a>
          <span>{client.project ? "Project account" : "Platform account"}</span>
          <button
            disabled={signingOut}
            onClick={async () => {
              setSigningOut(true);
              try {
                await client.logout();
                reset();
              } catch (e) {
                setError(message(e));
              } finally {
                setSigningOut(false);
              }
            }}
          >
            Sign out
          </button>
        </div>
      </aside>
      <main id="content" tabIndex={-1}>
        <header>
          <div>
            <span className="location">Administration console</span>
            <h1>{screen}</h1>
          </div>
          <button aria-haspopup="dialog" onClick={() => setSwitch(true)}>
            {project?.name || "Select project"}{" "}
            <span aria-hidden="true">⌄</span>
          </button>
        </header>
        <Notice error={error || first.error || profile.error} />
        {!first.value && !first.error && <p role="status">Loading projects…</p>}
        <div key={screen + ":" + project?.id + ":" + revision}>
          {screen === "Overview" ? (
            <Overview
              client={client}
              project={project}
              canCreate={profile.value?.platform_role === "operator"}
              onProject={select}
            />
          ) : screen === "Audit" && (!client.project || project) ? (
            <Audit client={client} project={project} />
          ) : !project ? (
            <p className="empty">
              Select a project to view {screen.toLowerCase()}.
            </p>
          ) : screen === "Database" ? (
            <Database client={client} project={project} />
          ) : screen === "Storage" ? (
            <Storage client={client} project={project} />
          ) : (
            <Authentication client={client} project={project} />
          )}
        </div>
        <button
          className="tertiary"
          onClick={() => {
            setRevision((n) => n + 1);
            setReload((n) => n + 1);
          }}
        >
          Refresh view
        </button>
      </main>
      {switchOpen && (
        <Modal title="Switch project" close={() => setSwitch(false)}>
          <List<Project>
            label="Projects"
            client={client}
            path="/v1/projects"
            empty="No projects available for this account."
            render={(rows) => (
              <ul className="choices">
                {rows.map((p) => (
                  <li key={p.id}>
                    <button onClick={() => select(p)}>
                      {p.name} <small>{p.slug}</small>
                    </button>
                  </li>
                ))}
              </ul>
            )}
          />
        </Modal>
      )}
    </div>
  );
}
function App() {
  const [client, setClient] = useState<Client | null>(),
    [generation, reload] = useState(0),
    [error, setError] = useState(""),
    [initialLoginError, setInitialLoginError] = useState("");
  useEffect(() => {
    const raw = sessionStorage.getItem("nucleus.console.login.error.v1");
    if (raw) {
      sessionStorage.removeItem("nucleus.console.login.error.v1");
      setInitialLoginError(raw);
    }
  }, []);
  const reset = () => {
    setClient(undefined);
    setError("");
    reload((n) => n + 1);
  };
  useEffect(() => {
    const controller = new AbortController();
    probe(controller.signal)
      .then((p) => {
        if (!controller.signal.aborted)
          setClient(
            p.session_id
              ? new Client(
                  { session_id: p.session_id, csrf_token: p.csrf_token },
                  p.project_id,
                )
              : null,
          );
        if (!controller.signal.aborted && p.session_id && sessionStorage.getItem("nucleus.console.pending-login.v1")) {
          sessionStorage.removeItem("nucleus.console.pending-login.v1");
          location.reload();
        }
      })
      .catch((e) => {
        if (!controller.signal.aborted) setError(message(e));
      });
    return () => controller.abort();
  }, [generation]);
  useEffect(() => {
    const channel = new BroadcastChannel("nucleus.console.account.v1");
    channel.onmessage = reset;
    window.addEventListener("nucleus-session-change", reset);
    return () => {
      channel.close();
      window.removeEventListener("nucleus-session-change", reset);
    };
  }, []);
  const accountChanged = () => {
    // Signal other tabs to re-read the HttpOnly session. The notification
    // itself contains no identity, credentials or authorization decision.
    const channel = new BroadcastChannel("nucleus.console.account.v1");
    channel.postMessage("changed");
    channel.close();
    reset();
  };
  if (error)
    return (
      <main className="entry">
        <Brand />
        <Notice error={error} />
        <button onClick={reset}>Try again</button>
      </main>
    );
  if (client === undefined)
    return (
      <main className="entry">
        <Brand />
        <p role="status">Checking session…</p>
      </main>
    );
  return client ? (
    <Workspace client={client} reset={accountChanged} />
  ) : (
    <SignIn
      done={accountChanged}
      initialError={initialLoginError}
      initialProject={new URLSearchParams(location.search).get("project") || ""}
    />
  );
}
createRoot(document.getElementById("root")!).render(
  invitation ? <InviteLanding /> : <App />,
);
