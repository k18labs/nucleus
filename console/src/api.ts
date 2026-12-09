import { parse, stringify } from "lossless-json";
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
export type Probe = {
  csrf_token: string;
  session_id?: string;
  project_id?: string;
  access_current: boolean;
  recent_password: boolean;
};
export const probe = (signal = AbortSignal.timeout(30_000)) =>
  inBrowserSessionLock(
    signal,
    () => request<Probe>("/v1/auth/browser/csrf", "GET", undefined, {}, signal),
    "shared",
  );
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
  async logout() {
    const state = await probe();
    // No matching session remains to revoke. The caller unmounts the old
    // workspace and probes again, preserving a newer sign-in in another tab.
    if (state.session_id !== this.session.session_id) return;
    try {
      await request(sessionRoot(this.project) + "/logout", "POST", undefined, {
        "X-Nucleus-CSRF": state.csrf_token,
      });
    } catch (error) {
      // Cookies can change between the probe and POST. If the old session
      // disappeared, clear its view without attempting another mutation.
      if (
        error instanceof APIError &&
        (error.status === 401 || error.status === 403)
      ) {
        if ((await probe()).session_id !== this.session.session_id) return;
      }
      throw error;
    }
  }
  async confirm(password: string) {
    const current = await this.current();
    const headers = {
      "X-Nucleus-Session": this.session.session_id,
      "X-Nucleus-CSRF": current.csrf_token,
    };
    if (!current.recent_password || password) {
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
