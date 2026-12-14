import { useState } from "react";
import { Client, projectPath, type Project } from "./api";
import { Field, Form, List, Modal, Password, Section, Table, val } from "./ui";

type User = { id: string; email: string; status: string; verified_at?: string };
type Membership = {
  principal_type: string;
  principal_id: string;
  role_name: string;
};
type Session = {
  id: string;
  user_id: string;
  expires_at: string;
  revoked_at?: string;
};
type Action = {
  name:
    | "Invite user"
    | "Grant role"
    | "Revoke role"
    | "Disable user"
    | "Revoke session";
  id?: string;
  role?: Membership;
};
export function Authentication({
  client,
  project,
}: {
  client: Client;
  project: Project;
}) {
  const [rev, setRev] = useState(0),
    [tab, setTab] = useState("Users"),
    [action, setAction] = useState<Action>(),
    [invite, setInvite] = useState(""),
    [notice, setNotice] = useState("");
  const root = projectPath(project.id);
  return (
    <>
      <div className="subnav">
        {["Users", "Memberships", "Sessions"].map((t) => (
          <button key={t} aria-pressed={tab === t} onClick={() => setTab(t)}>
            {t}
          </button>
        ))}
      </div>
      <Section
        title={tab}
        action={
          tab === "Users" ? (
            <button
              className="primary"
              onClick={() => setAction({ name: "Invite user" })}
            >
              Invite user
            </button>
          ) : tab === "Memberships" ? (
            <button onClick={() => setAction({ name: "Grant role" })}>
              Grant role
            </button>
          ) : undefined
        }
      >
        {tab === "Users" && (
          <List<User>
            key={"users" + rev}
            label="Users"
            client={client}
            path={root + "/users"}
            empty="No project users on this page."
            render={(rows) => (
              <Table head={["Email", "User ID", "Status", "Actions"]}>
                {rows.map((u) => (
                  <tr key={u.id}>
                    <td>{u.email}</td>
                    <td>
                      <code>{u.id}</code>
                    </td>
                    <td>{u.status}</td>
                    <td>
                      <div className="actions">
                        {u.verified_at && u.status === "active" && (
                          <button
                            onClick={() =>
                              setAction({ name: "Grant role", id: u.id })
                            }
                          >
                            Grant role
                          </button>
                        )}
                        <button
                          disabled={u.status === "disabled"}
                          onClick={() =>
                            setAction({ name: "Disable user", id: u.id })
                          }
                        >
                          Disable
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </Table>
            )}
          />
        )}
        {tab === "Memberships" && (
          <List<Membership>
            key={"roles" + rev}
            label="Memberships"
            client={client}
            path={root + "/memberships"}
            empty="No memberships on this page."
            render={(rows) => (
              <Table head={["Principal", "ID", "Role", "Actions"]}>
                {rows.map((m) => (
                  <tr
                    key={JSON.stringify([
                      m.principal_type,
                      m.principal_id,
                      m.role_name,
                    ])}
                  >
                    <td>{m.principal_type}</td>
                    <td>
                      <code>{m.principal_id}</code>
                    </td>
                    <td>{m.role_name}</td>
                    <td>
                      <button
                        onClick={() =>
                          setAction({ name: "Revoke role", role: m })
                        }
                      >
                        Revoke role
                      </button>
                    </td>
                  </tr>
                ))}
              </Table>
            )}
          />
        )}
        {tab === "Sessions" && (
          <List<Session>
            key={"sessions" + rev}
            label="Sessions"
            client={client}
            path={root + "/sessions"}
            empty="No project user sessions on this page."
            render={(rows) => (
              <Table head={["Session", "User", "Expires (UTC)", "Actions"]}>
                {rows.map((s) => (
                  <tr key={s.id}>
                    <td>
                      <code>{s.id}</code>
                    </td>
                    <td>{s.user_id}</td>
                    <td>{new Date(s.expires_at).toISOString()}</td>
                    <td>
                      <button
                        disabled={!!s.revoked_at}
                        onClick={() =>
                          setAction({ name: "Revoke session", id: s.id })
                        }
                      >
                        {s.revoked_at ? "Revoked" : "Revoke session"}
                      </button>
                    </td>
                  </tr>
                ))}
              </Table>
            )}
          />
        )}
      </Section>
      <p role="status">{notice}</p>
      {invite && (
        <Modal title="Invitation link" close={() => setInvite("")}>
          <p>Share this single-use link privately with the invited user.</p>
          <label>
            Invitation link
            <input readOnly value={invite} onFocus={(e) => e.target.select()} />
          </label>
        </Modal>
      )}
      {action && (
        <Modal title={action.name} close={() => setAction(undefined)}>
          <Form
            label={action.name}
            action={action.name}
            submit={async (f) => {
              const write = await client.confirm(val(f, "proof"), val(f, "factor_code"));
              switch (action.name) {
                case "Invite user": {
                  const result = await write<{
                    verification_url: string;
                  }>(root + "/invitations", "POST", { email: val(f, "email") });
                  setInvite(result.verification_url);
                  break;
                }
                case "Grant role":
                  await write(root + "/memberships/grant", "POST", {
                    principal_type: "user",
                    principal_id: val(f, "user"),
                    role_name: val(f, "role"),
                  });
                  break;
                case "Revoke role": {
                  const role = action.role!;
                  await write(root + "/memberships/revoke", "POST", {
                    principal_type: role.principal_type,
                    principal_id: role.principal_id,
                    role_name: role.role_name,
                  });
                  break;
                }
                case "Revoke session":
                  await write(
                    root +
                      "/sessions/" +
                      encodeURIComponent(action.id!) +
                      "/revoke",
                    "POST",
                  );
                  break;
                case "Disable user":
                  await write(
                    root +
                      "/users/" +
                      encodeURIComponent(action.id!) +
                      "/disable",
                    "POST",
                  );
                  break;
              }
              setNotice(action.name + " completed.");
              setAction(undefined);
              setRev((n) => n + 1);
            }}
          >
            {action.name === "Invite user" ? (
              <Field label="Invitation email" name="email" type="email" />
            ) : action.name === "Grant role" ? (
              <>
                <Field label="User ID" name="user" defaultValue={action.id} />
                <label>
                  Role
                  <select name="role">
                    {[
                      "application user",
                      "developer",
                      "auditor",
                      "administrator",
                      "owner",
                    ].map((r) => (
                      <option key={r}>{r}</option>
                    ))}
                  </select>
                </label>
              </>
            ) : (
              <p>
                Confirm {action.name.toLowerCase()} for{" "}
                <code>{action.id || action.role?.principal_id}</code>
                {action.role ? " (" + action.role.role_name + ")" : ""}.
              </p>
            )}
            <Password client={client} />
          </Form>
        </Modal>
      )}
    </>
  );
}
