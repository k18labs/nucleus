import { encodeRFC8187, segment, signalFor, type Call } from "./http.js";
import type { CallOptions, ListOptions, NumericInput } from "./types.js";
import type { components } from "./generated/openapi.js";
import { LosslessNumber } from "lossless-json";

type Schema = components["schemas"];
export type StorageBucket = Omit<
  Schema["Bucket"],
  "quota_bytes" | "policy_version"
> & {
  quota_bytes: LosslessNumber;
  policy_version: LosslessNumber;
};
export type StorageObject = Omit<Schema["Object"], "size"> & {
  size: LosslessNumber;
};
export type BucketPolicyRule = Schema["BucketPolicyRule"];
export type BucketPolicySet = Omit<Schema["BucketPolicySet"], "version"> & {
  version: LosslessNumber;
};
export type UploadProgress = (sent: number, total: number) => void;
export interface UploadOptions extends CallOptions {
  objectKey?: string;
  sha256?: string;
  onProgress?: UploadProgress;
}

const DEFAULT_MAX_UPLOAD_BYTES = 64 * 1024 * 1024;

export function storageLimit(value = DEFAULT_MAX_UPLOAD_BYTES) {
  if (!Number.isSafeInteger(value) || value < 0)
    throw new RangeError(
      "maxStorageUploadBytes must be a non-negative safe integer.",
    );
  return value;
}

function pageQuery(options: ListOptions) {
  if (
    options.limit !== undefined &&
    (!Number.isSafeInteger(options.limit) ||
      options.limit < 1 ||
      options.limit > 200)
  )
    throw new RangeError("Limit must be 1 through 200.");
  const query = new URLSearchParams();
  if (options.limit !== undefined) query.set("limit", String(options.limit));
  if (options.cursor !== undefined) query.set("cursor", options.cursor);
  return query.size ? "?" + query.toString() : "";
}

function positiveVersion(value: NumericInput) {
  const s = value.toString();
  if (
    (typeof value === "number" && !Number.isSafeInteger(value)) ||
    !/^[1-9]\d{0,18}$/.test(s) ||
    BigInt(s) > 9223372036854775807n
  )
    throw new RangeError("Expected a positive int64 version.");
  return value;
}

function progressBody(
  blob: Blob,
  signal: AbortSignal,
  onProgress?: UploadProgress,
) {
  if (blob.size === 0) {
    onProgress?.(0, 0);
    return new Blob([]).stream();
  }
  const reader = blob.stream().getReader();
  let sent = 0;
  return new ReadableStream<Uint8Array>({
    async pull(controller) {
      if (signal.aborted) {
        await reader.cancel(signal.reason);
        controller.error(signal.reason);
        return;
      }
      const part = await reader.read();
      if (part.done) {
        controller.close();
        return;
      }
      sent += part.value.byteLength;
      onProgress?.(sent, blob.size);
      controller.enqueue(part.value);
    },
    async cancel(reason) {
      await reader.cancel(reason);
    },
  });
}

export function storageAPI(
  projectId: string,
  call: Call,
  maxUploadBytes = DEFAULT_MAX_UPLOAD_BYTES,
) {
  const root = "/v1/projects/" + segment(projectId),
    buckets = root + "/buckets";
  const listBuckets = (options: ListOptions = {}) =>
    call<{ items: StorageBucket[]; next_cursor: string | null }>({
      path: buckets + pageQuery(options),
      method: "GET",
      signal: signalFor(options),
    });
  const listObjects = (bucketId: string, options: ListOptions = {}) =>
    call<{ items: StorageObject[]; next_cursor: string | null }>({
      path: buckets + "/" + segment(bucketId) + "/objects" + pageQuery(options),
      method: "GET",
      signal: signalFor(options),
    });
  return {
    listBuckets,
    buckets: (options: ListOptions = {}) => {
      const page = (cursor?: string) => listBuckets({ ...options, cursor });
      return paginate(page, options.cursor, options.signal);
    },
    createBucket(name: string, options?: CallOptions) {
      if (!name.trim() || name.length > 128)
        throw new TypeError(
          "A bucket name of 1 through 128 characters is required.",
        );
      return call<StorageBucket>({
        path: buckets,
        method: "POST",
        body: { name },
        signal: signalFor(options),
      });
    },
    listObjects,
    objects(bucketId: string, options: ListOptions = {}) {
      const page = (cursor?: string) =>
        listObjects(bucketId, { ...options, cursor });
      return paginate(page, options.cursor, options.signal);
    },
    uploadObject(bucketId: string, file: Blob, options: UploadOptions = {}) {
      if (
        !(file instanceof Blob) ||
        !Number.isSafeInteger(file.size) ||
        file.size > maxUploadBytes
      )
        throw new RangeError(
          "Upload exceeds the configured client storage limit.",
        );
      if (
        options.objectKey !== undefined &&
        new TextEncoder().encode(options.objectKey).length > 1024
      )
        throw new RangeError("Object display key exceeds 1024 UTF-8 bytes.");
      if (
        options.sha256 !== undefined &&
        !/^[0-9a-f]{64}$/.test(options.sha256)
      )
        throw new TypeError(
          "sha256 must be 64 lowercase hexadecimal characters.",
        );
      const signal = signalFor(options);
      return call<StorageObject>({
        path: buckets + "/" + segment(bucketId) + "/uploads",
        method: "POST",
        body: progressBody(file, signal, options.onProgress),
        rawBody: true,
        headers: {
          "Content-Type": "application/octet-stream",
          "X-Upload-Size": String(file.size),
          ...(options.sha256 ? { "X-Content-SHA256": options.sha256 } : {}),
          ...(options.objectKey
            ? { "X-Object-Key": encodeRFC8187(options.objectKey) }
            : {}),
        },
        signal,
      });
    },
    downloadObject(bucketId: string, objectId: string, options?: CallOptions) {
      return call<Blob>({
        path:
          buckets + "/" + segment(bucketId) + "/objects/" + segment(objectId),
        method: "GET",
        responseType: "blob",
        signal: signalFor(options),
      });
    },
    deleteObject(bucketId: string, objectId: string, options?: CallOptions) {
      return call<void>({
        path:
          buckets + "/" + segment(bucketId) + "/objects/" + segment(objectId),
        method: "DELETE",
        signal: signalFor(options),
      });
    },
    createDownloadURL(
      bucketId: string,
      objectId: string,
      options?: CallOptions,
    ) {
      return call<Schema["DownloadURL"]>({
        path:
          buckets +
          "/" +
          segment(bucketId) +
          "/objects/" +
          segment(objectId) +
          "/download-url",
        method: "POST",
        signal: signalFor(options),
      });
    },
    listBucketPolicies(bucketId: string, options?: CallOptions) {
      return call<BucketPolicySet>({
        path: buckets + "/" + segment(bucketId) + "/policies",
        method: "GET",
        signal: signalFor(options),
      });
    },
    replaceBucketPolicies(
      bucketId: string,
      expectedVersion: NumericInput,
      rules: BucketPolicyRule[],
      options?: CallOptions,
    ) {
      if (!Array.isArray(rules)) throw new TypeError("rules must be an array.");
      return call<BucketPolicySet>({
        path: buckets + "/" + segment(bucketId) + "/policies",
        method: "PUT",
        body: { expected_version: positiveVersion(expectedVersion), rules },
        signal: signalFor(options),
      });
    },
  };
}

async function* paginate<T>(
  fetchPage: (
    cursor?: string,
  ) => Promise<{ items: T[]; next_cursor: string | null }>,
  cursor?: string,
  signal?: AbortSignal,
): AsyncGenerator<T> {
  for (;;) {
    signal?.throwIfAborted();
    const page = await fetchPage(cursor);
    for (const item of page.items) {
      signal?.throwIfAborted();
      yield item;
    }
    if (page.next_cursor === null) return;
    if (!page.next_cursor || page.next_cursor === cursor)
      throw new Error("Invalid continuation cursor.");
    cursor = page.next_cursor;
  }
}
