import { useEffect, useRef, useState } from "react";
import {
  APIError,
  Client,
  jsonInput,
  pretty,
  projectPath,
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
  useResource,
  val,
} from "./ui";

type Bucket = {
  id: string;
  name: string;
  quota_bytes: number;
  policy_version: number;
};
type ObjectRow = {
  id: string;
  object_key: string;
  size: number;
  sha256: string;
  created_at: string;
};
type Rule = {
  action: string;
  effect: string;
  expression: Record<string, unknown>;
};
type PolicySet = { version: number; rules: Rule[] };

function PolicyEditor({
  client,
  project,
  bucket,
  changed,
}: {
  client: Client;
  project: Project;
  bucket: Bucket;
  changed: number;
}) {
  const [revision, setRevision] = useState(0),
    [editing, setEditing] = useState(false),
    [notice, setNotice] = useState("");
  const path =
    projectPath(project.id) +
    "/buckets/" +
    encodeURIComponent(bucket.id) +
    "/policies";
  const { value, error } = useResource(
    (signal) => client.call<PolicySet>(path, "GET", undefined, {}, signal),
    [client, path, revision, changed],
  );
  const denied =
    error?.includes("Permission denied") || error?.includes("Forbidden");
  return (
    <Section title="Object access policies">
      <Notice error={error} />
      {!value && !error && <p role="status">Loading storage policies…</p>}
      {denied && (
        <p className="empty" role="status">
          You do not have permission to view storage policies.
        </p>
      )}
      {value && (
        <>
          <p>Policy version {String(value.version)}</p>
          {value.rules.length ? (
            <pre>{pretty(value.rules)}</pre>
          ) : (
            <p className="empty">No bucket-specific object rules.</p>
          )}
          <button
            onClick={() => {
              setNotice("");
              setEditing(true);
            }}
          >
            Edit object access
          </button>
        </>
      )}
      <p role="status">{notice}</p>
      {editing && value && (
        <Modal title="Replace storage policies" close={() => setEditing(false)}>
          <Form
            label="Replace storage policies"
            action="Replace policies"
            submit={async (form) => {
              const rules = jsonInput(val(form, "rules"));
              if (!Array.isArray(rules))
                throw new Error("Enter a JSON array of policy rules.");
              const write = await client.confirm(val(form, "proof"), val(form, "factor_code"));
              try {
                await write(path, "PUT", {
                  expected_version: value.version,
                  rules,
                });
              } catch (e) {
                if (
                  e instanceof APIError &&
                  (e.status === 409 || e.status === 412)
                ) {
                  setEditing(false);
                  setRevision((n) => n + 1);
                  setNotice(
                    "Policies changed in another session. The current version has been reloaded.",
                  );
                  return;
                }
                throw e;
              }
              setEditing(false);
              setRevision((n) => n + 1);
              setNotice("Storage policies updated.");
            }}
          >
            <p>
              Replace all bucket-specific object rules at version{" "}
              {String(value.version)}.
            </p>
            <label>
              Policy rules JSON
              <textarea
                name="rules"
                required
                rows={8}
                spellCheck={false}
                defaultValue={pretty(value.rules)}
              />
            </label>
            <Password client={client} />
          </Form>
        </Modal>
      )}
    </Section>
  );
}

function DeleteObject({
  client,
  project,
  bucket,
  object,
  close,
  done,
}: {
  client: Client;
  project: Project;
  bucket: Bucket;
  object: ObjectRow;
  close: () => void;
  done: () => void;
}) {
  const path =
    projectPath(project.id) +
    "/buckets/" +
    encodeURIComponent(bucket.id) +
    "/objects/" +
    encodeURIComponent(object.id);
  return (
    <Modal title="Delete object" close={close}>
      <Form
        label="Confirm object deletion"
        action="Delete object"
        submit={async (form) => {
          const write = await client.confirm(val(form, "proof"), val(form, "factor_code"));
          await write(path, "DELETE");
          close();
          done();
        }}
      >
        <p>
          Delete object <code>{object.id}</code>? This permanently removes its
          stored bytes.
        </p>
        <Password client={client} />
      </Form>
    </Modal>
  );
}

export function Storage({
  client,
  project,
}: {
  client: Client;
  project: Project;
}) {
  const [bucketRevision, setBucketRevision] = useState(0),
    [activeBucket, setActiveBucket] = useState<Bucket>(),
    [bucketCursor, setBucketCursor] = useState(""),
    [bucketHistory, setBucketHistory] = useState<string[]>([]),
    [objectRevision, setObjectRevision] = useState(0),
    [policyRevision, setPolicyRevision] = useState(0);
  const [uploadProgress, setUploadProgress] = useState<[number, number]>(),
    [uploadController, setUploadController] = useState<AbortController>(),
    [selectedObject, setSelectedObject] = useState<ObjectRow>(),
    [operationError, setOperationError] = useState("");
  const activeUpload = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => activeUpload.current?.abort(), []);
  const base = projectPath(project.id) + "/buckets";
  const [createOpen, setCreateOpen] = useState(false);
  const bucketQuery = new URLSearchParams({
    limit: "25",
    ...(bucketCursor ? { cursor: bucketCursor } : {}),
  });
  const buckets = useResource(
    (signal) =>
      client.call<Page<Bucket>>(
        base + "?" + bucketQuery,
        "GET",
        undefined,
        {},
        signal,
      ),
    [client, base, bucketCursor, bucketRevision],
  );
  useEffect(() => {
    if (!activeBucket && buckets.value?.items?.[0])
      setActiveBucket(buckets.value.items[0]);
  }, [activeBucket, buckets.value]);
  const createBucket = () => setCreateOpen(true);
  return (
    <>
      <Section
        title="Buckets"
        action={
          <button className="primary" onClick={createBucket}>
            Create bucket
          </button>
        }
      >
        <Notice error={operationError} />
        <Notice error={buckets.error} />
        {!buckets.value && !buckets.error && (
          <p role="status">Loading buckets…</p>
        )}
        {buckets.value &&
          (buckets.value.items?.length ? (
            <ul className="choices">
              {buckets.value.items.map((b) => (
                <li key={b.id}>
                  <button
                    aria-pressed={activeBucket?.id === b.id}
                    onClick={() => setActiveBucket(b)}
                  >
                    {b.name}
                    <small>{b.id}</small>
                  </button>
                </li>
              ))}
            </ul>
          ) : (
            <p className="empty">
              No storage buckets are available in this project.
            </p>
          ))}
        {(bucketHistory.length > 0 || buckets.value?.next_cursor) && (
          <div className="pages">
            <button
              disabled={!bucketHistory.length}
              onClick={() => {
                setBucketCursor(bucketHistory.at(-1) ?? "");
                setBucketHistory(bucketHistory.slice(0, -1));
              }}
            >
              Previous page
            </button>
            <button
              disabled={!buckets.value?.next_cursor}
              onClick={() => {
                setBucketHistory([...bucketHistory, bucketCursor]);
                setBucketCursor(buckets.value!.next_cursor!);
              }}
            >
              Next page
            </button>
          </div>
        )}
      </Section>
      {activeBucket && (
        <>
          <Section
            title={"Objects in " + activeBucket.name}
            action={
              <button onClick={() => setObjectRevision((n) => n + 1)}>
                Refresh objects
              </button>
            }
          >
            <Form
              label="Upload an object"
              action="Upload object"
              submit={async (form) => {
                const file = form.get("file");
                if (!(file instanceof File) || (file.size === 0 && !file.name))
                  throw new Error("Choose a file to upload.");
                const controller = new AbortController();
                activeUpload.current = controller;
                setUploadController(controller);
                setUploadProgress([0, file.size]);
                try {
                  await client.uploadObject(
                    project.id,
                    activeBucket.id,
                    file,
                    val(form, "object_key"),
                    (sent, total) => setUploadProgress([sent, total]),
                    AbortSignal.any([controller.signal, AbortSignal.timeout(30_000)]),
                  );
                  setObjectRevision((n) => n + 1);
                } finally {
                  if (activeUpload.current === controller)
                    activeUpload.current = undefined;
                  setUploadProgress(undefined);
                  setUploadController(undefined);
                }
              }}
            >
              <label>
                File
                <input
                  aria-label="File to upload"
                  name="file"
                  type="file"
                  required
                />
              </label>
              <Field
                label="Display key (optional)"
                name="object_key"
                maxLength={1024}
              />
              {uploadProgress && (
                <p role="status">
                  Sending {uploadProgress[0]} of {uploadProgress[1]} bytes to
                  the request stream.
                </p>
              )}
            </Form>
            {uploadController && (
              <button type="button" onClick={() => uploadController.abort()}>
                Cancel upload
              </button>
            )}
            {activeBucket && (
              <List<ObjectRow>
                key={activeBucket.id + ":" + objectRevision}
                label="Objects"
                client={client}
                path={
                  base + "/" + encodeURIComponent(activeBucket.id) + "/objects"
                }
                empty="No visible objects in this bucket."
                render={(items) => (
                  <Table head={["Object", "Size", "SHA-256", "Actions"]}>
                    {items.map((object) => (
                      <tr key={object.id}>
                        <td>
                          <strong>
                            {object.object_key || "(no display key)"}
                          </strong>
                          <br />
                          <code>{object.id}</code>
                        </td>
                        <td>{String(object.size)} bytes</td>
                        <td>
                          <code>{object.sha256}</code>
                        </td>
                        <td>
                          <div className="actions">
                            <button
                              onClick={async () => {
                                try {
                                  setOperationError("");
                                  const blob = await client.downloadObject(
                                    project.id,
                                    activeBucket.id,
                                    object.id,
                                  );
                                  const url = URL.createObjectURL(blob);
                                  const a = document.createElement("a");
                                  a.href = url;
                                  a.download = "object";
                                  a.click();
                                  setTimeout(
                                    () => URL.revokeObjectURL(url),
                                    1000,
                                  );
                                } catch (e) {
                                  setOperationError(
                                    e instanceof Error
                                      ? e.message
                                      : "Download failed.",
                                  );
                                }
                              }}
                            >
                              Download
                            </button>
                            <button onClick={() => setSelectedObject(object)}>
                              Delete
                            </button>
                          </div>
                        </td>
                      </tr>
                    ))}
                  </Table>
                )}
              />
            )}
          </Section>
          <PolicyEditor
            key={activeBucket.id}
            client={client}
            project={project}
            bucket={activeBucket}
            changed={policyRevision}
          />
          {selectedObject && (
            <DeleteObject
              client={client}
              project={project}
              bucket={activeBucket}
              object={selectedObject}
              close={() => setSelectedObject(undefined)}
              done={() => {
                setObjectRevision((n) => n + 1);
                setPolicyRevision((n) => n + 1);
              }}
            />
          )}
        </>
      )}
      {createOpen && (
        <Modal title="Create bucket" close={() => setCreateOpen(false)}>
          <Form
            label="Create bucket"
            action="Create bucket"
            submit={async (form) => {
              const bucket = await client.call<Bucket>(base, "POST", {
                name: val(form, "name"),
              });
              setActiveBucket(bucket);
              setCreateOpen(false);
              setBucketRevision((n) => n + 1);
            }}
          >
            <Field label="Bucket name" name="name" maxLength={128} />
          </Form>
        </Modal>
      )}
    </>
  );
}
