/** Recheck shared cookies while holding the origin's refresh lock. Call after
 * an expired access response, with the state from the last login or refresh.
 * The caller decides whether replaying the original operation is safe. */
export type BrowserSession = { session_id: string; csrf_token: string };

export async function inBrowserSessionLock<T>(
  signal: AbortSignal | undefined,
  operation: () => Promise<T>,
  mode: LockMode = "exclusive",
): Promise<T> {
  if (!navigator.locks) throw new Error("Browser sessions require Web Locks.");
  return await navigator.locks.request(
    "nucleus.browser.refresh.v1",
    { signal, mode },
    operation,
  );
}

// Only the waiter is cancelled after a rotation has been sent. The Web Lock
// stays with the operation until fetch has received the replacement cookies.
export function withBrowserRefreshLock<T>(
  signal: AbortSignal,
  operation: (beginRotation: () => AbortSignal) => Promise<T>,
): Promise<T> {
  signal.throwIfAborted();
  const locked = inBrowserSessionLock(signal, () =>
    operation(() => {
      signal.throwIfAborted();
      return AbortSignal.timeout(30_000);
    }),
  );
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(signal.reason);
    signal.addEventListener("abort", abort, { once: true });
    locked
      .then(resolve, reject)
      .finally(() => signal.removeEventListener("abort", abort));
  });
}

export async function refreshBrowserSession(
  previous: BrowserSession,
  projectId?: string,
  signal = AbortSignal.timeout(30_000),
): Promise<BrowserSession> {
  return withBrowserRefreshLock(signal, async (beginRotation) => {
    const options: RequestInit = {
      credentials: "same-origin",
      mode: "same-origin",
      cache: "no-store",
      redirect: "error",
      signal,
    };
    const probe = await fetch("/v1/auth/browser/csrf", options);
    if (!probe.ok) throw new Error("Could not check the browser session.");
    const current = await probe.json();
    if (!current.session_id) throw new Error("Sign in again.");
    if (current.session_id !== previous.session_id)
      throw new Error("The signed-in account changed.");
    if (current.access_current === true) {
      return { session_id: current.session_id, csrf_token: current.csrf_token };
    }
    const path =
      projectId === undefined
        ? "/v1/auth/browser/operator/refresh"
        : `/v1/projects/${encodeURIComponent(projectId)}/auth/browser/session/refresh`;
    const response = await fetch(path, {
      ...options,
      signal: beginRotation(),
      method: "POST",
      headers: { "X-Nucleus-CSRF": current.csrf_token },
    });
    if (!response.ok)
      throw new Error("The browser session could not be refreshed.");
    const rotated = await response.json();
    if (
      rotated.session_id !== previous.session_id ||
      typeof rotated.csrf_token !== "string"
    )
      throw new Error("Unexpected session response.");
    return { session_id: rotated.session_id, csrf_token: rotated.csrf_token };
  });
}
