import { encodeJSON, segment, signalFor, type Call } from "./http.js";
import type {
  CallOptions,
  Collection,
  CollectionSchemaInput,
  Identity,
  ListOptions,
  NumericInput,
  Page,
  Project,
  RecordData,
  RecordInput,
  RecordListOptions,
  RecordRow,
} from "./types.js";

function query(options: RecordListOptions) {
  const params = new URLSearchParams();
  if (options.limit !== undefined) {
    if (
      !Number.isSafeInteger(options.limit) ||
      options.limit < 1 ||
      options.limit > 200
    )
      throw new RangeError("Limit must be 1 through 200.");
    params.set("limit", String(options.limit));
  }
  if (options.cursor !== undefined) params.set("cursor", options.cursor);
  if (options.filter !== undefined) {
    const bytes = new TextEncoder().encode(encodeJSON(options.filter));
    if (bytes.length > 16384) throw new RangeError("Filter exceeds 16 KiB.");
    params.set(
      "filter",
      btoa(String.fromCharCode(...bytes))
        .replaceAll("+", "-")
        .replaceAll("/", "_")
        .replace(/=+$/, ""),
    );
  }
  return params.size ? "?" + params.toString() : "";
}
function match(version: NumericInput) {
  const s = version.toString();
  if (
    (typeof version === "number" && !Number.isSafeInteger(version)) ||
    !/^[1-9]\d{0,18}$/.test(s) ||
    BigInt(s) > 9223372036854775807n
  )
    throw new RangeError("Expected a positive int64 version.");
  return { "If-Match": '"' + s + '"' };
}
export async function* paginate<T>(
  fetchPage: (cursor?: string) => Promise<Page<T>>,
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
    signal?.throwIfAborted();
    if (page.next_cursor === null) return;
    if (!page.next_cursor || page.next_cursor === cursor)
      throw new Error("Invalid continuation cursor.");
    cursor = page.next_cursor;
  }
}
export function projectAPI(projectId: string, call: Call) {
  const root = "/v1/projects/" + segment(projectId),
    collections = root + "/collections";
  const records = (id: string) => collections + "/" + segment(id) + "/records";
  function listRecords<T = RecordData>(
    collection: string,
    o: RecordListOptions = {},
  ) {
    return call<Page<RecordRow<T>>>({
      path: records(collection) + query(o),
      method: "GET",
      signal: signalFor(o),
    });
  }
  return {
    projectId,
    me: (o?: CallOptions) =>
      call<Identity>({
        path: root + "/auth/me",
        method: "GET",
        signal: signalFor(o),
      }),
    listProjects: (o: ListOptions = {}) =>
      call<Page<Project>>({
        path: "/v1/projects" + query(o),
        method: "GET",
        signal: signalFor(o),
      }),
    listCollections: (o: ListOptions = {}) =>
      call<Page<Collection>>({
        path: collections + query(o),
        method: "GET",
        signal: signalFor(o),
      }),
    createCollection: (
      name: string,
      schema: CollectionSchemaInput,
      o?: CallOptions,
    ) =>
      call<Collection>({
        path: collections,
        method: "POST",
        body: { name, schema },
        signal: signalFor(o),
      }),
    listRecords,
    records: <T = RecordData>(collection: string, o: RecordListOptions = {}) =>
      paginate(
        (cursor) => listRecords<T>(collection, { ...o, cursor }),
        o.cursor,
        o.signal,
      ),
    getRecord: <T = RecordData>(
      collection: string,
      id: string,
      o?: CallOptions,
    ) =>
      call<RecordRow<T>>({
        path: records(collection) + "/" + segment(id),
        method: "GET",
        signal: signalFor(o),
      }),
    createRecord: <T = RecordData>(
      collection: string,
      data: RecordInput,
      o?: CallOptions,
    ) =>
      call<RecordRow<T>>({
        path: records(collection),
        method: "POST",
        body: { data },
        signal: signalFor(o),
      }),
    updateRecord: <T = RecordData>(
      collection: string,
      id: string,
      version: NumericInput,
      data: RecordInput,
      o?: CallOptions,
    ) =>
      call<RecordRow<T>>({
        path: records(collection) + "/" + segment(id),
        method: "PATCH",
        body: { data },
        headers: match(version),
        signal: signalFor(o),
      }),
    deleteRecord: (
      collection: string,
      id: string,
      version: NumericInput,
      o?: CallOptions,
    ) =>
      call<void>({
        path: records(collection) + "/" + segment(id),
        method: "DELETE",
        headers: match(version),
        signal: signalFor(o),
      }),
  };
}
export type ProjectClient = ReturnType<typeof projectAPI>;
