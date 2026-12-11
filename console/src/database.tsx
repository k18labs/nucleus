import { useState } from "react";
import { Client, jsonInput, pretty, projectPath, type Project } from "./api";
import {
  Field,
  Form,
  JsonField,
  List,
  Modal,
  Notice,
  Password,
  Section,
  Table,
  useResource,
  val,
} from "./ui";

type Collection = {
  id: string;
  name: string;
  schema: { fields: Record<string, { type: string }> };
};
type Row = { id: string; version: unknown; data: unknown };
type Rules = {
  rules: unknown[];
  inherited_rules?: unknown[];
  version: unknown;
};
const types = [
  "string",
  "integer",
  "decimal",
  "boolean",
  "timestamp",
  "uuid",
  "json",
  "reference",
];

function CreateCollection({
  client,
  path,
  onCreate,
  close,
}: {
  client: Client;
  path: string;
  onCreate: (c: Collection) => void;
  close: () => void;
}) {
  const [advanced, setAdvanced] = useState(false),
    [fields, setFields] = useState([{ key: 0, type: "string" }]),
    [next, setNext] = useState(1);
  return (
    <Modal title="Create collection" close={close}>
      <Form
        label="Create collection"
        action="Create collection"
        submit={async (f) => {
          let schema: unknown;
          if (advanced) schema = jsonInput(val(f, "schema"));
          else {
            const definitions: Record<string, unknown> = Object.create(null);
            for (const { key, type } of fields) {
              const name = val(f, "name" + key);
              if (Object.hasOwn(definitions, name))
                throw new Error("Field names must be unique.");
              definitions[name] = {
                type,
                required: f.has("required" + key),
                nullable: f.has("nullable" + key),
                ...(type === "decimal" && {
                  precision: Number(val(f, "precision" + key)),
                  scale: Number(val(f, "scale" + key)),
                }),
                ...(type === "reference" && {
                  reference_collection: val(f, "target" + key),
                }),
              };
            }
            schema = { fields: definitions };
          }
          onCreate(
            await client.call<Collection>(path, "POST", {
              name: val(f, "collection"),
              schema,
            }),
          );
        }}
      >
        <Field label="Collection name" name="collection" maxLength={100} />
        <label>
          Schema editor
          <select
            value={advanced ? "json" : "fields"}
            onChange={(e) => setAdvanced(e.target.value === "json")}
          >
            <option value="fields">Typed fields</option>
            <option value="json">Full schema JSON</option>
          </select>
        </label>
        {advanced ? (
          <JsonField
            label="Collection schema JSON"
            name="schema"
            initial={'{\n  "fields": {}\n}'}
          />
        ) : (
          <>
            {fields.map(({ key, type }, i) => (
              <fieldset className="field-group" key={key}>
                <legend>Field {i + 1}</legend>
                <Field
                  label="Field name"
                  name={"name" + key}
                  pattern="[A-Za-z][A-Za-z0-9_]{0,63}"
                />
                <label>
                  Field type
                  <select
                    value={type}
                    onChange={(e) =>
                      setFields(
                        fields.map((field) =>
                          field.key === key
                            ? { ...field, type: e.target.value }
                            : field,
                        ),
                      )
                    }
                  >
                    {types.map((t) => (
                      <option key={t}>{t}</option>
                    ))}
                  </select>
                </label>
                {type === "decimal" && (
                  <div className="pair">
                    <Field
                      label="Precision"
                      name={"precision" + key}
                      type="number"
                      min={1}
                      max={1000}
                    />
                    <Field
                      label="Scale"
                      name={"scale" + key}
                      type="number"
                      min={0}
                    />
                  </div>
                )}
                {type === "reference" && (
                  <Field label="Target collection ID" name={"target" + key} />
                )}
                <div className="actions">
                  <label className="check">
                    <input type="checkbox" name={"required" + key} />
                    Required
                  </label>
                  <label className="check">
                    <input type="checkbox" name={"nullable" + key} />
                    Nullable
                  </label>
                  <button
                    type="button"
                    onClick={() =>
                      setFields(fields.filter((field) => field.key !== key))
                    }
                  >
                    Remove field
                  </button>
                </div>
              </fieldset>
            ))}
            <button
              type="button"
              onClick={() => {
                setFields([...fields, { key: next, type: "string" }]);
                setNext(next + 1);
              }}
              disabled={fields.length >= 128}
            >
              Add field
            </button>
          </>
        )}
      </Form>
    </Modal>
  );
}

type PolicyProps = { client: Client; path: string; onChange: () => void };
function Policies({ client, path, onChange }: PolicyProps) {
  const [action, setAction] = useState("record.read");
  return (
    <Section title="Collection policies">
      <label>
        Policy action
        <select value={action} onChange={(e) => setAction(e.target.value)}>
          {["record.read", "record.write", "record.delete"].map((a) => (
            <option key={a}>{a}</option>
          ))}
        </select>
      </label>
      <PolicyEditor
        key={action}
        client={client}
        path={path + "/policies/" + action}
        onChange={onChange}
      />
    </Section>
  );
}
function PolicyEditor({ client, path, onChange }: PolicyProps) {
  const [revision, setRevision] = useState(0),
    [edit, setEdit] = useState(false),
    [notice, setNotice] = useState("");
  const { value, error } = useResource(
    (s) => client.call<Rules>(path, "GET", undefined, {}, s),
    [client, path, revision],
  );
  return (
    <>
      <Notice error={error} />
      {!value && !error && <p role="status">Loading policies…</p>}
      {value && (
        <>
          <h3>Collection rules</h3>
          {value.rules?.length ? (
            <pre>{pretty(value.rules)}</pre>
          ) : (
            <p className="empty">No collection rules.</p>
          )}
          <h3>Inherited rules</h3>
          {value.inherited_rules?.length ? (
            <pre>{pretty(value.inherited_rules)}</pre>
          ) : (
            <p className="empty">No inherited rules.</p>
          )}
          <button onClick={() => setEdit(true)}>Edit rules</button>
          <details>
            <summary>Preview an expression</summary>
            <Form
              label="Preview expression"
              action="Run preview"
              submit={async (f) => {
                const r = await client.call<{ matches: boolean }>(
                  path + "/preview",
                  "POST",
                  {
                    expression: jsonInput(val(f, "expression")),
                    sample_data: jsonInput(val(f, "sample")),
                  },
                );
                setNotice(
                  r.matches
                    ? "Expression matches the sample."
                    : "Expression does not match the sample.",
                );
              }}
            >
              <JsonField
                label="Expression JSON"
                name="expression"
                initial={'{"op":"true"}'}
              />
              <JsonField
                label="Sample record JSON"
                name="sample"
                initial="{}"
              />
            </Form>
          </details>
          {edit && (
            <Modal
              title="Replace collection rules"
              close={() => setEdit(false)}
            >
              <Form
                label="Replace collection rules"
                action="Replace rules"
                submit={async (f) => {
                  const rules = jsonInput(val(f, "rules"));
                  if (!Array.isArray(rules))
                    throw new Error("Enter a JSON array of policy rules.");
                  const write = await client.confirm(val(f, "proof"), val(f, "factor_code"));
                  await write(path, "PUT", {
                    expected_version: value.version,
                    rules,
                  });
                  setEdit(false);
                  onChange();
                  setRevision((n) => n + 1);
                  setNotice("Collection rules updated.");
                }}
              >
                <p>
                  Replaces the editable rules at version {String(value.version)}
                  . Inherited rules continue to apply.
                </p>
                <JsonField
                  label="Rules JSON"
                  name="rules"
                  initial={pretty(value.rules)}
                />
                <Password client={client} />
              </Form>
            </Modal>
          )}
        </>
      )}
      <p role="status">{notice}</p>
    </>
  );
}
function Records({ client, path }: { client: Client; path: string }) {
  const [revision, setRevision] = useState(0),
    [action, setAction] = useState(""),
    [row, setRow] = useState<Row>(),
    [notice, setNotice] = useState("");
  const records = path + "/records";
  const open = (a: string, r?: Row) => {
    setRow(r);
    setAction(a);
  };
  return (
    <Section
      title="Records"
      action={
        <div className="actions">
          <button onClick={() => open("Find record")}>Find by ID</button>
          <button onClick={() => open("Create record")}>Create record</button>
        </div>
      }
    >
      <List<Row>
        key={revision}
        label="Records"
        client={client}
        path={records}
        empty="No visible records on this page."
        render={(rows) => (
          <Table head={["Record ID", "Data", "Version", "Actions"]}>
            {rows.map((r) => (
              <tr key={r.id}>
                <td>
                  <code>{r.id}</code>
                </td>
                <td>
                  <pre>{pretty(r.data)}</pre>
                </td>
                <td>{String(r.version)}</td>
                <td>
                  <div className="actions">
                    <button onClick={() => open("Update record", r)}>
                      Edit
                    </button>
                    <button onClick={() => open("Delete record", r)}>
                      Delete
                    </button>
                  </div>
                </td>
              </tr>
            ))}
          </Table>
        )}
      />
      <p role="status">{notice}</p>
      {action && (
        <Modal title={action} close={() => setAction("")}>
          <Form
            key={action + row?.id}
            label={action}
            action={action}
            submit={async (f) => {
              if (action === "Find record") {
                const r = await client.call<Row>(
                  records + "/" + encodeURIComponent(val(f, "id")),
                );
                open("Update record", r);
                return;
              }
              const deleting = action === "Delete record",
                existing = !!row;
              const body = deleting
                ? undefined
                : { data: jsonInput(val(f, "data")) };
              const write = existing
                ? await client.confirm(val(f, "proof"), val(f, "factor_code"))
                : client.call.bind(client);
              await write(
                records + (row ? "/" + encodeURIComponent(row.id) : ""),
                deleting ? "DELETE" : existing ? "PATCH" : "POST",
                body,
                row ? { "If-Match": '"' + String(row.version) + '"' } : {},
              );
              setNotice(
                deleting
                  ? "Record deleted."
                  : existing
                    ? "Record updated."
                    : "Record created.",
              );
              setAction("");
              setRevision((n) => n + 1);
            }}
          >
            {action === "Find record" ? (
              <Field label="Record ID" name="id" />
            ) : (
              <>
                {row && (
                  <p>
                    Record <code>{row.id}</code> · Version {String(row.version)}
                  </p>
                )}
                {action === "Delete record" ? (
                  <p>This removes the selected record.</p>
                ) : (
                  <JsonField
                    label="Record data JSON"
                    name="data"
                    initial={pretty(row?.data ?? {})}
                  />
                )}
                {row && <Password client={client} />}
              </>
            )}
          </Form>
        </Modal>
      )}
    </Section>
  );
}
export function Database({
  client,
  project,
}: {
  client: Client;
  project: Project;
}) {
  const [selected, setSelected] = useState<Collection>(),
    [policyRevision, setPolicyRevision] = useState(0),
    [dialog, setDialog] = useState(""),
    [revision, refresh] = useState(0);
  const path = projectPath(project.id) + "/collections",
    active = selected ? path + "/" + encodeURIComponent(selected.id) : "";
  return (
    <>
      <Section
        title="Collections"
        action={
          <div className="actions">
            <button onClick={() => setDialog("open")}>Open by ID</button>
            <button className="primary" onClick={() => setDialog("create")}>
              Create collection
            </button>
          </div>
        }
      >
        <List<Collection>
          key={revision}
          label="Collections"
          client={client}
          path={path}
          empty="No visible collections on this page."
          render={(rows) => (
            <ul className="choices">
              {rows.map((c) => (
                <li key={c.id}>
                  <button
                    aria-pressed={c.id === selected?.id}
                    onClick={() => setSelected(c)}
                  >
                    {c.name}
                    <small>{Object.keys(c.schema.fields).length} fields</small>
                  </button>
                </li>
              ))}
            </ul>
          )}
        />
      </Section>
      {dialog === "create" && (
        <CreateCollection
          client={client}
          path={path}
          close={() => setDialog("")}
          onCreate={(c) => {
            setSelected(c);
            setDialog("");
            refresh((n) => n + 1);
          }}
        />
      )}
      {dialog === "open" && (
        <Modal title="Open collection by ID" close={() => setDialog("")}>
          <Form
            label="Open collection"
            action="Open collection"
            submit={async (f) => {
              const id = val(f, "id");
              setSelected({ id, name: "Collection", schema: { fields: {} } });
              setDialog("");
            }}
          >
            <Field label="Collection ID" name="id" />
          </Form>
        </Modal>
      )}
      {selected && (
        <div key={selected.id}>
          <h2 className="subheading">{selected.name}</h2>
          <p>
            <code>{selected.id}</code>
          </p>
          {Object.keys(selected.schema.fields).length > 0 && (
            <details>
              <summary>Collection schema</summary>
              <pre>{pretty(selected.schema)}</pre>
            </details>
          )}
          <Records key={policyRevision} client={client} path={active} />
          <Policies
            client={client}
            path={active}
            onChange={() => setPolicyRevision((n) => n + 1)}
          />
        </div>
      )}
    </>
  );
}
