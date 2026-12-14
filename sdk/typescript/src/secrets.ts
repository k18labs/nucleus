import { segment, signalFor, type Call } from "./http.js";
import { paginate } from "./database.js";
import type { CallOptions, ListOptions } from "./types.js";
import type { components } from "./generated/openapi.js";

export type SecretMetadata = components["schemas"]["SecretMetadata"];
export type SecretPage = components["schemas"]["SecretPage"];

function query(options: ListOptions) {
  if (
    options.limit !== undefined &&
    (!Number.isSafeInteger(options.limit) ||
      options.limit < 1 ||
      options.limit > 200)
  )
    throw new RangeError("Limit must be 1 through 200.");
  const params = new URLSearchParams();
  if (options.limit !== undefined) params.set("limit", String(options.limit));
  if (options.cursor !== undefined) params.set("cursor", options.cursor);
  return params.size ? "?" + params.toString() : "";
}

export function secretsAPI(projectId: string, call: Call) {
  const root = "/v1/projects/" + segment(projectId) + "/secrets";
  return {
    listSecrets: (options: ListOptions = {}) =>
      call<SecretPage>({
        path: root + query(options),
        method: "GET",
        signal: signalFor(options),
      }),
    secrets: (options: ListOptions = {}) =>
      paginate(
        (cursor) =>
          call<SecretPage>({
            path: root + query({ ...options, cursor }),
            method: "GET",
            signal: signalFor(options),
          }),
        options.cursor,
        options.signal,
      ),
    createSecret: (name: string, value: string, options?: CallOptions) =>
      call<SecretMetadata>({
        path: root,
        method: "POST",
        body: { name, value },
        signal: signalFor(options),
      }),
    createSecretVersion: (
      secretId: string,
      value: string,
      options?: CallOptions,
    ) =>
      call<SecretMetadata>({
        path: root + "/" + segment(secretId) + "/versions",
        method: "PUT",
        body: { value },
        signal: signalFor(options),
      }),
    revokeSecret: (secretId: string, options?: CallOptions) =>
      call<void>({
        path: root + "/" + segment(secretId),
        method: "DELETE",
        signal: signalFor(options),
      }),
  };
}
