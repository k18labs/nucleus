import { projectAPI } from "./database.js";
import { originOf, segment, signalFor, transport, type Call } from "./http.js";
import { NucleusError, type CallOptions, type Credentials } from "./types.js";
import { storageAPI, storageLimit } from "./storage.js";
import { realtimeAPI } from "./realtime.js";
import { secretsAPI } from "./secrets.js";
import { functionsAPI } from "./functions.js";

export interface TokenProvider {
  read(scope: string): Credentials | null | Promise<Credentials | null>;
  write(scope: string, credentials: Credentials | null): void | Promise<void>;
}
export class MemoryTokenProvider implements TokenProvider {
  #sessions = new Map<string, Credentials>();
  read(scope: string) {
    const c = this.#sessions.get(scope);
    return c ? { ...c } : null;
  }
  write(scope: string, credentials: Credentials | null) {
    if (credentials) this.#sessions.set(scope, { ...credentials });
    else this.#sessions.delete(scope);
  }
}
export interface NodeOptions {
  origin: string;
  projectId: string;
  tokens: TokenProvider;
  maxStorageUploadBytes?: number;
}
const locks = new WeakMap<TokenProvider, Map<string, Promise<void>>>();
// All clients sharing one provider serialize rotation, sign-in and sign-out
// for its origin/project pair. A cancelled waiter never sends its mutation.
function serialized<T>(
  provider: TokenProvider,
  key: string,
  signal: AbortSignal,
  fn: () => Promise<T>,
): Promise<T> {
  signal.throwIfAborted();
  let queue = locks.get(provider);
  if (!queue) {
    queue = new Map();
    locks.set(provider, queue);
  }
  const previous = queue.get(key) ?? Promise.resolve();
  const task = previous.then(() => {
    signal.throwIfAborted();
    return fn();
  });
  const end = task.then(
    () => {},
    () => {},
  );
  queue.set(key, end);
  void end.then(() => {
    if (queue.get(key) === end) queue.delete(key);
  });
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(signal.reason);
    signal.addEventListener("abort", abort, { once: true });
    task
      .then(resolve, reject)
      .finally(() => signal.removeEventListener("abort", abort));
  });
}
function signedOut() {
  return new NucleusError(401, "UNAUTHENTICATED", "Sign in to this project.");
}
export function createNodeClient({
  origin: input,
  projectId,
  tokens,
  maxStorageUploadBytes,
}: NodeOptions) {
  const origin = originOf(input),
    base = "/v1/projects/" + segment(projectId) + "/auth";
  if (
    !tokens ||
    typeof tokens.read !== "function" ||
    typeof tokens.write !== "function"
  )
    throw new TypeError("Supply a token provider.");
  const scope = origin + base,
    send = transport(origin, false);
  const run = <T>(signal: AbortSignal, fn: () => Promise<T>) =>
    serialized(tokens, scope, signal, fn);
  const session = async (signal: AbortSignal) => {
    const current = await tokens.read(scope);
    signal.throwIfAborted();
    if (!current) throw signedOut();
    if (Date.parse(current.access_expires_at) > Date.now()) return current;
    if (!(Date.parse(current.refresh_expires_at) > Date.now())) {
      await tokens.write(scope, null);
      throw signedOut();
    }
    // A lost response can mean the server consumed the old refresh token.
    // Clear the old pair before dispatch so no caller replays it.
    await tokens.write(scope, null);
    // Finish an admitted shared rotation even if its first waiter leaves.
    // Cancelled callers still exit immediately and never issue their data request.
    if (signal.aborted) {
      await tokens.write(scope, current);
      signal.throwIfAborted();
    }
    let fresh: Credentials;
    try {
      fresh = await send<Credentials>({
        path: base + "/refresh",
        method: "POST",
        body: { refresh_token: current.refresh_token },
        signal: AbortSignal.timeout(30_000),
      });
    } catch (err) {
      // The nucleus limiter explicitly rejects this request before rotation.
      if (
        err instanceof NucleusError &&
        err.status === 429 &&
        err.code === "RESOURCE_EXHAUSTED"
      )
        await tokens.write(scope, current);
      throw err;
    }
    await tokens.write(scope, fresh);
    return fresh;
  };
  const call: Call = async <T>(r: Parameters<Call>[0]) => {
    const c = await run(r.signal, () => session(r.signal));
    return send<T>({
      ...r,
      headers: { ...r.headers, Authorization: "Bearer " + c.access_token },
    });
  };
  const stepUp = (password: string, o?: CallOptions) =>
    call<void>({ path: base + "/step-up", method: "POST", body: { password }, signal: signalFor(o) });
  return {
    ...projectAPI(projectId, call),
    ...storageAPI(projectId, call, storageLimit(maxStorageUploadBytes)),
    ...realtimeAPI(projectId, origin, call),
    ...secretsAPI(projectId, call),
    ...functionsAPI(projectId, call, stepUp),
    login(email: string, password: string, o?: CallOptions) {
      const signal = signalFor(o);
      return run(signal, async () => {
        const c = await send<Credentials>({
          path: base + "/login",
          method: "POST",
          body: { email, password },
          signal,
        });
        await tokens.write(scope, c);
      });
    },
    refresh(o?: CallOptions) {
      const signal = signalFor(o);
      return run(signal, async () => {
        await session(signal);
      });
    },
    stepUp(password: string, o?: CallOptions) {
      return stepUp(password, o);
    },
    completeInvitation(token: string, password: string, o?: CallOptions) {
      return send<void>({
        path: base + "/invitations/complete",
        method: "POST",
        body: { token, password },
        signal: signalFor(o),
      });
    },
    logout(o?: CallOptions) {
      const signal = signalFor(o);
      return run(signal, async () => {
        const c = await session(signal);
        await send<void>({
          path: base + "/logout",
          method: "POST",
          headers: { Authorization: "Bearer " + c.access_token },
          signal,
        });
        await tokens.write(scope, null);
      });
    },
  };
}
