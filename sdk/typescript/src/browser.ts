import { projectAPI } from "./database.js";
import { originOf, segment, signalFor, transport, type Call } from "./http.js";
import {
  inBrowserSessionLock,
  withBrowserRefreshLock,
  type BrowserSession,
} from "./browser-refresh.mjs";
import { NucleusError, type CallOptions } from "./types.js";
import type { components } from "./generated/openapi.js";
import { storageAPI, storageLimit } from "./storage.js";
import { realtimeAPI } from "./realtime.js";

type Probe = components["schemas"]["SessionCSRF"];
export interface BrowserOptions {
  projectId: string;
  maxStorageUploadBytes?: number;
}
function signedOut() {
  return new NucleusError(401, "UNAUTHENTICATED", "Sign in to this project.");
}
export function createBrowserClient({
  projectId,
  maxStorageUploadBytes,
}: BrowserOptions) {
  const origin = originOf(location.origin),
    auth = "/v1/projects/" + segment(projectId) + "/auth",
    base = auth + "/browser/session";
  const send = transport(origin, true);
  let selected: string | undefined;
  const probe = (signal: AbortSignal) =>
    send<Probe>({ path: "/v1/auth/browser/csrf", method: "GET", signal });
  function check(p: Probe, expected: string | undefined) {
    if (!expected || p.project_id !== projectId || p.session_id !== expected)
      throw signedOut();
  }
  async function state(signal: AbortSignal) {
    const expected = selected;
    if (!expected) throw signedOut();
    // The server can commit rotation before its Set-Cookie headers arrive.
    // Observe the shared pair only after earlier rotations finish.
    return withBrowserRefreshLock(signal, async (beginRotation) => {
      const current = await probe(signal);
      check(current, expected);
      if (current.access_current)
        return { session_id: expected, csrf_token: current.csrf_token };
      const fresh = await send<BrowserSession>({
        path: base + "/refresh",
        method: "POST",
        signal: beginRotation(),
        headers: { "X-Nucleus-CSRF": current.csrf_token },
      });
      if (fresh.session_id !== expected) throw signedOut();
      return fresh;
    });
  }
  const call: Call = async <T>(r: Parameters<Call>[0]) => {
    const s = await state(r.signal);
    return send<T>({
      ...r,
      headers: {
        ...r.headers,
        "X-Nucleus-Session": s.session_id,
        ...(r.method === "GET" ? {} : { "X-Nucleus-CSRF": s.csrf_token }),
      },
    });
  };
  return {
    ...projectAPI(projectId, call),
    ...storageAPI(projectId, call, storageLimit(maxStorageUploadBytes)),
    ...realtimeAPI(projectId, origin, call),
    async restore(o?: CallOptions) {
      const signal = signalFor(o);
      const p = await inBrowserSessionLock(
        signal,
        () => probe(signal),
        "shared",
      );
      selected = p.project_id === projectId ? p.session_id : undefined;
      return selected !== undefined;
    },
    login(email: string, password: string, o?: CallOptions) {
      const signal = signalFor(o);
      return inBrowserSessionLock(signal, async () => {
        const p = await probe(signal);
        if (p.session_id)
          throw new NucleusError(
            409,
            "ABORTED",
            "A browser session is already active.",
          );
        const c = await send<BrowserSession>({
          path: base,
          method: "POST",
          body: { email, password },
          signal,
          headers: { "X-Nucleus-CSRF": p.csrf_token },
        });
        selected = c.session_id;
      });
    },
    async refresh(o?: CallOptions) {
      await state(signalFor(o));
    },
    stepUp(password: string, o?: CallOptions) {
      return call<void>({
        path: base + "/step-up",
        method: "POST",
        body: { password },
        signal: signalFor(o),
      });
    },
    completeInvitation(token: string, password: string, o?: CallOptions) {
      // The public completion endpoint receives only the invitation supplied here.
      return transport(
        origin,
        false,
      )<void>({
        path: auth + "/invitations/complete",
        method: "POST",
        body: { token, password },
        signal: signalFor(o),
      });
    },
    logout(o?: CallOptions) {
      const signal = signalFor(o),
        expected = selected;
      return inBrowserSessionLock(signal, async () => {
        const p = await probe(signal);
        if (
          expected &&
          p.session_id === expected &&
          p.project_id === projectId
        ) {
          await send<void>({
            path: base + "/logout",
            method: "POST",
            signal,
            headers: { "X-Nucleus-CSRF": p.csrf_token },
          });
        }
        if (selected === expected) selected = undefined;
      });
    },
  };
}
