import { parse, stringify } from "lossless-json";
import { encodeRFC8187 } from "../../sdk/typescript/src/http";
import {
  refreshBrowserSession,
  inBrowserSessionLock,
  type BrowserSession,
} from "../../sdk/typescript/src/browser-refresh.mts";

export const projectPath = (id: string) =>
  "/v1/projects/" + encodeURIComponent(id);
export function sessionRoot(project?: string) {
  return project
    ? projectPath(project) + "/auth/browser/session"
    : "/v1/auth/browser/operator";
}
export function pretty(value: unknown) {
  return stringify(value, undefined, 2) ?? "";
}
export function jsonInput(source: string) {
  try {
    return parse(source);
  } catch {
    throw new Error("Enter valid JSON.");
  }
}
export class APIError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly requestId?: string,
  ) {
    super(message + (requestId ? " Request " + requestId : ""));
  }
}
export async function request<T>(
  path: string,
  method = "GET",
  body?: unknown,
  headers: Record<string, string> = {},
  signal?: AbortSignal,
  credentials: RequestCredentials = "same-origin",
): Promise<T> {
  if (
    !path.startsWith("/") ||
    new URL(path, location.origin).origin !== location.origin
  )
    throw new Error("Invalid server address.");
  const response = await fetch(path, {
    method,
    mode: "same-origin",
    credentials,
    cache: "no-store",
    redirect: "error",
    headers:
      body === undefined
        ? headers
        : { "Content-Type": "application/json", ...headers },
    body: body === undefined ? undefined : stringify(body),
    signal: signal
      ? AbortSignal.any([signal, AbortSignal.timeout(30_000)])
      : AbortSignal.timeout(30_000),
  });
  if (!response.ok) {
    const error = await response.json().catch(() => ({}));
    throw new APIError(
      response.status,
      error.code,
      error.message || "The request failed.",
      error.request_id,
    );
  }
  return response.status === 204
    ? (undefined as T)
    : (parse(await response.text()) as T);
}
async function requestBinary<T>(
  path: string,
  method: string,
  body: BodyInit | undefined,
  headers: Record<string, string>,
  signal: AbortSignal,
  asBlob = false,
): Promise<T> {
  if (
    !path.startsWith("/") ||
    new URL(path, location.origin).origin !== location.origin
  )
    throw new Error("Invalid server address.");
  const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(30_000)]);
  requestSignal.throwIfAborted();
  const init: RequestInit & { duplex?: "half" } = {
    method,
    mode: "same-origin",
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
    headers,
    body,
    signal: requestSignal,
  };
  if (body instanceof ReadableStream) init.duplex = "half";
  const response = await fetch(path, init);
  if (!response.ok) {
    const error = await response.json().catch(() => ({}));
    throw new APIError(
      response.status,
      error.code,
      error.message || "The request failed.",
      error.request_id,
    );
  }
  if (asBlob) return (await response.blob()) as T;
  return parse(await response.text()) as T;
}
export type Probe = {
  csrf_token: string;
  session_id?: string;
  project_id?: string;
  access_current: boolean;
  recent_password: boolean;
};
const probeUnlocked = (signal: AbortSignal) =>
  request<Probe>("/v1/auth/browser/csrf", "GET", undefined, {}, signal);
export const probe = (signal = AbortSignal.timeout(30_000)) =>
  inBrowserSessionLock(signal, () => probeUnlocked(signal), "shared");
export type OperatorMFAFlow = {
  enrollmentRequired: boolean;
  challengeExpiresAt: string;
  beginEnrollment: () => Promise<{ provisioning_uri: string }>;
  confirmEnrollment: (code: string) => Promise<{ recovery_codes: string[] }>;
  completeLogin: (code: string) => Promise<void>;
};
export function signIn(
  email: string,
  password: string,
  project?: string,
  onMFA?: (flow: OperatorMFAFlow) => Promise<void>,
) {
  const signal = AbortSignal.timeout(30_000);
  return inBrowserSessionLock(signal, async () => {
    const state = await probeUnlocked(signal);
    // Another tab may have signed in while this form waited. The caller
    // reloads the active workspace in either case.
    if (state.session_id) return;
    const result = await request<{
      challenge_expires_at?: string;
      enrollment_required?: boolean;
    }>(
      sessionRoot(project) + (project ? "" : "/session"),
      "POST",
      { email, password },
      { "X-Nucleus-CSRF": state.csrf_token },
      signal,
    );
    if (!project && result.challenge_expires_at) {
      if (!onMFA) throw new Error("Operator MFA verification is required.");
      const csrf = { "X-Nucleus-CSRF": state.csrf_token };
      await onMFA({
        enrollmentRequired: !!result.enrollment_required,
        challengeExpiresAt: result.challenge_expires_at,
        beginEnrollment: () =>
          request(
            "/v1/auth/browser/operator/enrollment/begin",
            "POST",
            {},
            csrf,
            signal,
          ),
        confirmEnrollment: (code) =>
          request(
            "/v1/auth/browser/operator/enrollment/confirm",
            "POST",
            { code },
            csrf,
            signal,
          ),
        completeLogin: async (code) => {
          await request(
            "/v1/auth/browser/operator/session/complete",
            "POST",
            { code },
            csrf,
            signal,
          );
        },
      });
    }
  });
}
export type Project = { id: string; name: string; slug: string };
export type Page<T> = { items: T[] | null; next_cursor: string | null };
export class Client {
  constructor(
    readonly session: BrowserSession,
    readonly project?: string,
  ) {}
  async current(signal = AbortSignal.timeout(30_000)) {
    const state = await probe(signal);
    if (state.session_id !== this.session.session_id) {
      window.dispatchEvent(new Event("nucleus-session-change"));
      throw new Error("Your session changed. Sign in again.");
    }
    if (state.access_current) return state;
    const fresh = await refreshBrowserSession(
      this.session,
      this.project,
      signal,
    );
    return { ...fresh, access_current: true, recent_password: false };
  }
  async call<T>(
    path: string,
    method = "GET",
    body?: unknown,
    extra: Record<string, string> = {},
    signal?: AbortSignal,
  ) {
    const state = await this.current(signal);
    return request<T>(
      path,
      method,
      body,
      {
        "X-Nucleus-Session": this.session.session_id,
        ...(method !== "GET" && { "X-Nucleus-CSRF": state.csrf_token }),
        ...extra,
      },
      signal,
    );
  }
  async uploadObject<T>(
    projectId: string,
    bucketId: string,
    file: File,
    objectKey: string,
    progress: (sent: number, total: number) => void,
    signal: AbortSignal,
  ): Promise<T> {
    if (
      !(file instanceof Blob) ||
      !Number.isSafeInteger(file.size) ||
      file.size > 64 * 1024 * 1024
    )
      throw new Error("File exceeds the 64 MiB console upload limit.");
    if (new TextEncoder().encode(objectKey).length > 1024)
      throw new Error("Object display key exceeds 1024 UTF-8 bytes.");
    const current = await this.current(signal);
    const reader = file.stream().getReader();
    let sent = 0;
    const body = new ReadableStream<Uint8Array>({
      async pull(controller) {
        if (signal.aborted) {
          await reader.cancel(signal.reason);
          controller.error(signal.reason);
          return;
        }
        const part = await reader.read();
        if (part.done) return controller.close();
        sent += part.value.byteLength;
        progress(sent, file.size);
        controller.enqueue(part.value);
      },
      cancel(reason) {
        return reader.cancel(reason);
      },
    });
    return requestBinary<T>(
      projectPath(projectId) +
        "/buckets/" +
        encodeURIComponent(bucketId) +
        "/uploads",
      "POST",
      body,
      {
        "X-Nucleus-Session": this.session.session_id,
        "X-Nucleus-CSRF": current.csrf_token,
        "Content-Type": "application/octet-stream",
        "X-Upload-Size": String(file.size),
        ...(objectKey ? { "X-Object-Key": encodeRFC8187(objectKey) } : {}),
      },
      signal,
    );
  }
  async downloadObject<T = Blob>(
    projectId: string,
    bucketId: string,
    objectId: string,
    signal = AbortSignal.timeout(30_000),
  ) {
    const current = await this.current(signal);
    return requestBinary<T>(
      projectPath(projectId) +
        "/buckets/" +
        encodeURIComponent(bucketId) +
        "/objects/" +
        encodeURIComponent(objectId),
      "GET",
      undefined,
      { "X-Nucleus-Session": this.session.session_id },
      signal,
      true,
    );
  }
  logout() {
    const signal = AbortSignal.timeout(30_000);
    return inBrowserSessionLock(signal, async () => {
      const state = await probeUnlocked(signal);
      if (state.session_id !== this.session.session_id) return;
      try {
        await request(
          sessionRoot(this.project) + "/logout",
          "POST",
          undefined,
          {
            "X-Nucleus-CSRF": state.csrf_token,
          },
          signal,
        );
      } catch (error) {
        // The server may have expired or revoked the session since the probe.
        if (
          error instanceof APIError &&
          (error.status === 401 || error.status === 403) &&
          (await probeUnlocked(signal)).session_id !== this.session.session_id
        )
          return;
        throw error;
      }
    });
  }
  async confirm(password: string, factorCode = "") {
    const current = await this.current();
    const headers = {
      "X-Nucleus-Session": this.session.session_id,
      "X-Nucleus-CSRF": current.csrf_token,
    };
    if (!this.project) {
      if (!password || !factorCode)
        throw new Error("Enter your password and TOTP or recovery code.");
      await request(
        sessionRoot(this.project) + "/step-up",
        "POST",
        { password, code: factorCode },
        headers,
      );
    } else if (!current.recent_password || password) {
      if (!password)
        throw new Error(
          "Password verification expired. Enter your password to continue.",
        );
      await request(
        sessionRoot(this.project) + "/step-up",
        "POST",
        { password },
        headers,
      );
    }
    // Submit once with precisely the cookie pair whose proof was checked.
    return <T>(
      path: string,
      method: string,
      body?: unknown,
      extra: Record<string, string> = {},
    ) => request<T>(path, method, body, { ...extra, ...headers });
  }
}
