import { segment, signalFor, type Call, type Method } from "./http.js";
import type { CallOptions, ListOptions } from "./types.js";
import type { components } from "./generated/openapi.js";

export type FunctionMetadata = components["schemas"]["Function"];
export type FunctionPage = components["schemas"]["FunctionPage"];
export type FunctionManifest = components["schemas"]["FunctionManifest"];
export type FunctionRevision = components["schemas"]["FunctionRevision"];
export type FunctionRevisionPage = components["schemas"]["FunctionRevisionPage"];

function query(options: ListOptions) {
  if (options.limit !== undefined && (!Number.isSafeInteger(options.limit) || options.limit < 1 || options.limit > 100))
    throw new RangeError("Limit must be 1 through 100.");
  const params = new URLSearchParams();
  if (options.limit !== undefined) params.set("limit", String(options.limit));
  if (options.cursor !== undefined) params.set("cursor", options.cursor);
  return params.size ? "?" + params.toString() : "";
}

export function functionsAPI(projectId: string, call: Call, stepUp?: (password: string, options?: CallOptions) => Promise<void>) {
  const root = "/v1/projects/" + segment(projectId) + "/functions";
  const mutate = async <T>(password: string, options: CallOptions | undefined, request: { path: string; method: Method; body: unknown }) => {
    if (!stepUp) throw new Error("Function management requires password step-up support.");
    const signal = signalFor(options);
    await stepUp(password, { ...options, signal });
    return call<T>({ ...request, signal });
  };
  const readAPI = {
    listFunctions: (options: ListOptions = {}) => call<FunctionPage>({ path: root + query(options), method: "GET", signal: signalFor(options) }),
    listFunctionRevisions: (functionId: string, options: ListOptions = {}) => call<FunctionRevisionPage>({ path: root + "/" + segment(functionId) + "/revisions" + query(options), method: "GET", signal: signalFor(options) }),
  };
  if (!stepUp) return readAPI;
  return {
    ...readAPI,
    createFunction: (name: string, artifact: string, manifest: FunctionManifest, password: string, options?: CallOptions) => mutate<FunctionMetadata>(password, options, { path: root, method: "POST", body: { name, artifact, manifest } }),
    addFunctionRevision: (functionId: string, artifact: string, manifest: FunctionManifest, password: string, options?: CallOptions) => mutate<FunctionRevision>(password, options, { path: root + "/" + segment(functionId) + "/revisions", method: "POST", body: { artifact, manifest } }),
    setActiveFunctionRevision: (functionId: string, revisionId: string, password: string, options?: CallOptions) => mutate<FunctionMetadata>(password, options, { path: root + "/" + segment(functionId) + "/activate", method: "POST", body: { revision_id: revisionId } }),
  };
}
