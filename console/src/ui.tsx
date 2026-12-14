import {
  useEffect,
  useId,
  useRef,
  useState,
  type FormEvent,
  type ReactNode,
} from "react";
import { Client, type Page } from "./api";

export function message(error: unknown) {
  return error instanceof Error ? error.message : "The request failed.";
}
export function Notice({ error }: { error?: string }) {
  return error ? (
    <p role="alert" className="notice">
      {error}
    </p>
  ) : null;
}
export function Form({
  label,
  submit,
  children,
  action,
  busyText = "Working…",
}: {
  label: string;
  submit: (data: FormData) => Promise<void>;
  children?: ReactNode;
  action: string;
  busyText?: string;
}) {
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false);
  const pending = useRef(false);
  async function send(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (pending.current) return;
    pending.current = true;
    setBusy(true);
    setError("");
    const data = new FormData(event.currentTarget);
    try {
      await submit(data);
    } catch (e) {
      setError(message(e));
    } finally {
      pending.current = false;
      setBusy(false);
    }
  }
  return (
    <form aria-label={label} onSubmit={send}>
      <fieldset disabled={busy}>
        {children}
        <Notice error={error} />
        <button className="primary" type="submit">
          {busy ? busyText : action}
        </button>
      </fieldset>
    </form>
  );
}
export const val = (f: FormData, key: string) => String(f.get(key) ?? "");
export function Field({
  label,
  name,
  type = "text",
  ...props
}: {
  label: string;
  name: string;
  type?: string;
} & React.InputHTMLAttributes<HTMLInputElement>) {
  return (
    <label>
      {label}
      <input name={name} type={type} required {...props} />
    </label>
  );
}
export function JsonField({
  label,
  name,
  initial,
}: {
  label: string;
  name: string;
  initial: string;
}) {
  return (
    <label>
      {label}
      <textarea
        spellCheck={false}
        required
        rows={5}
        name={name}
        defaultValue={initial}
      />
    </label>
  );
}
export function Modal({
  title,
  close,
  children,
}: {
  title: string;
  close: () => void;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null),
    id = useId();
  useEffect(() => {
    const dialog = ref.current!,
      previous = document.activeElement;
    dialog.showModal();
    return () => {
      dialog.close();
      if (previous instanceof HTMLElement && previous.isConnected)
        previous.focus();
      else document.getElementById("content")?.focus();
    };
  }, []);
  return (
    <dialog
      ref={ref}
      aria-labelledby={id}
      onCancel={(e) => {
        e.preventDefault();
        close();
      }}
    >
      <div className="section-head">
        <h2 id={id}>{title}</h2>
        <button type="button" aria-label="Close dialog" onClick={close}>
          Close
        </button>
      </div>
      {children}
    </dialog>
  );
}
export function useResource<T>(
  load: (signal: AbortSignal) => Promise<T>,
  deps: React.DependencyList,
) {
  const [state, set] = useState<{ value?: T; error?: string }>({});
  useEffect(() => {
    const controller = new AbortController();
    set({});
    load(controller.signal).then(
      (value) => {
        if (!controller.signal.aborted) set({ value });
      },
      (error) => {
        if (!controller.signal.aborted) set({ error: message(error) });
      },
    );
    return () => controller.abort();
  }, deps);
  return state;
}
export function List<T>({
  label,
  client,
  path,
  revision = 0,
  render,
  empty,
}: {
  label: string;
  client: Client;
  path: string;
  revision?: number;
  render: (items: T[]) => ReactNode;
  empty: string;
}) {
  const [history, setHistory] = useState<string[]>([]),
    [cursor, setCursor] = useState("");
  const { value, error } = useResource(
    (s) =>
      client.call<Page<T>>(
        path +
          "?" +
          new URLSearchParams({ limit: "25", ...(cursor ? { cursor } : {}) }),
        "GET",
        undefined,
        {},
        s,
      ),
    [client, path, cursor, revision],
  );
  return (
    <div aria-label={label}>
      <Notice error={error} />
      {!value && !error && <p role="status">Loading {label.toLowerCase()}…</p>}
      {value && (
        <>
          {value.items?.length ? (
            render(value.items)
          ) : (
            <p className="empty">{empty}</p>
          )}
          {(history.length > 0 || value.next_cursor) && (
            <div className="pages">
              <button
                disabled={!history.length}
                onClick={() => {
                  setCursor(history.at(-1) ?? "");
                  setHistory(history.slice(0, -1));
                }}
              >
                Previous page
              </button>
              <button
                disabled={!value.next_cursor}
                onClick={() => {
                  setHistory([...history, cursor]);
                  setCursor(value.next_cursor!);
                }}
              >
                Next page
              </button>
            </div>
          )}
        </>
      )}
    </div>
  );
}
export function Password({ client }: { client: Client }) {
  const state = useResource((s) => client.current(s), [client]);
  if (!client.project)
    return (
      <>
        <Field
          label="Confirm your password"
          name="proof"
          type="password"
          autoComplete="current-password"
        />
        <Field
          label="Authenticator code or recovery code"
          name="factor_code"
          autoComplete="one-time-code"
        />
        {state.value?.recent_password && (
          <p role="status">Password verified for this session.</p>
        )}
      </>
    );
  const field = (
    <Field
      label="Confirm your password"
      name="proof"
      type="password"
      autoComplete="current-password"
      required={!state.value?.recent_password}
    />
  );
  if (!state.value && !state.error)
    return <p role="status">Checking password verification…</p>;
  if (state.value?.recent_password)
    return (
      <>
        <p role="status">Password verified for this session.</p>
        <details>
          <summary>Verify password again</summary>
          {field}
        </details>
      </>
    );
  return field;
}
export function Section({
  title,
  action,
  children,
}: {
  title: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section className="panel">
      <div className="section-head">
        <h2>{title}</h2>
        {action}
      </div>
      {children}
    </section>
  );
}
export function Table({
  head,
  children,
}: {
  head: string[];
  children: ReactNode;
}) {
  return (
    <div
      className="scroll"
      tabIndex={0}
      role="region"
      aria-label={head.join(", ")}
    >
      <table>
        <thead>
          <tr>
            {head.map((h) => (
              <th key={h} scope="col">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  );
}
