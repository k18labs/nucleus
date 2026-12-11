import type { LosslessNumber } from "lossless-json";
import type { components } from "./generated/openapi.js";

type Schema = components["schemas"];
export type Identity = Schema["Identity"];
export type Project = Schema["ProjectInfo"];
export type Credentials = Schema["Credentials"];
export type ErrorCode = Schema["Error"]["code"];
export type NumericInput = number | bigint | LosslessNumber;
export type JSONValue =
  | null
  | boolean
  | string
  | LosslessNumber
  | JSONValue[]
  | { [key: string]: JSONValue };
export type JSONInput =
  | null
  | boolean
  | string
  | NumericInput
  | readonly JSONInput[]
  | { readonly [key: string]: JSONInput };
export type RecordData = { [key: string]: JSONValue };
export type RecordInput = { readonly [key: string]: JSONInput };
export type RecordRow<T = RecordData> = Omit<
  Schema["Record"],
  "data" | "version"
> & { data: T; version: LosslessNumber };
type Field<N, V> = Omit<
  Schema["Field"],
  | "precision"
  | "scale"
  | "min_length"
  | "max_length"
  | "default"
  | "minimum"
  | "maximum"
  | "enum"
> & {
  precision?: N;
  scale?: N;
  min_length?: N;
  max_length?: N;
  default?: V;
  minimum?: V;
  maximum?: V;
  enum?: V[];
};
type SchemaWith<F> = Omit<Schema["CollectionSchema"], "fields"> & {
  fields: Record<string, F>;
};
export type CollectionSchema = SchemaWith<Field<LosslessNumber, JSONValue>>;
export type CollectionSchemaInput = SchemaWith<Field<NumericInput, JSONInput>>;
export type Collection = Omit<
  Schema["Collection"],
  "schema" | "schema_version"
> & { schema: CollectionSchema; schema_version: LosslessNumber };
export type Page<T> = { items: T[]; next_cursor: string | null };
export interface CallOptions {
  signal?: AbortSignal;
  timeoutMs?: number;
}
export interface ListOptions extends CallOptions {
  limit?: number;
  cursor?: string;
}
export interface RecordListOptions extends ListOptions {
  filter?: Filter;
}
type FieldName = `record.${string}`;
type FilterValue =
  | Schema["FilterString"]
  | Schema["FilterBoolean"]
  | { kind: "integer"; integer: NumericInput };
type Comparison = Extract<
  Schema["Filter"],
  { field: string; op: "eq" | "neq" | "gt" | "gte" | "lt" | "lte" }
>["op"];
export type Filter =
  | { op: "true" | "false" }
  | { op: "and" | "or"; children: Filter[] }
  | { op: "not"; children: [Filter] }
  | ({ op: Comparison; field: FieldName } & (
      | { value: FilterValue; compare_field?: never }
      | { compare_field: FieldName; value?: never }
    ))
  | { op: "in"; field: FieldName; values: FilterValue[] };

export class NucleusError extends Error {
  constructor(
    readonly status: number,
    readonly code: ErrorCode | "HTTP_ERROR" | "INVALID_RESPONSE",
    message: string,
    readonly requestId?: string,
  ) {
    super(message);
    this.name = "NucleusError";
  }
}
