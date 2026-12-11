#!/usr/bin/env python3
"""Generate the Go SDK's OpenAPI wire models and operation registry."""

from pathlib import Path
import re
import json
import argparse
import subprocess

import json


ROOT = Path(__file__).resolve().parents[2]
SPEC = ROOT / "api" / "openapi.yaml"
OUTPUT = ROOT / "sdk" / "go" / "openapi_generated.go"

MODELS = {
    "Login", "Refresh", "Credentials", "Identity", "Field", "Index", "CollectionSchema",
    "CreateCollection", "RecordData", "Collection", "CollectionPage", "Record", "RecordPage", "Function",
    "FunctionPage", "FunctionManifest", "FunctionRevision",
    "FunctionRevisionPage", "CreateFunction", "CreateFunctionRevision",
    "SetActiveFunctionRevision", "CreateSecret", "SecretValue",
    "SecretMetadata", "SecretPage", "Bucket", "NewBucket",
    "Object", "BucketPage", "ObjectPage", "DownloadURL",
    "BucketPolicyRule", "BucketPolicySet", "ReplaceBucketPolicies",
}

GO_TYPES = {
    "Login": "LoginRequest", "Refresh": "RefreshRequest",
    "Credentials": "AuthCredentials", "Identity": "Identity",
    "Collection": "Collection", "CollectionPage": "CollectionPage",
    "Record": "Record", "RecordPage": "RecordPage", "Field": "Field",
    "Index": "Index", "CollectionSchema": "CollectionSchema",
    "Function": "Function", "FunctionPage": "FunctionPage",
    "FunctionManifest": "FunctionManifest", "FunctionRevision": "FunctionRevision",
    "FunctionRevisionPage": "FunctionRevisionPage", "SecretMetadata": "SecretMetadata",
    "SecretPage": "SecretPage", "Bucket": "Bucket", "Object": "Object",
    "BucketPage": "BucketPage", "ObjectPage": "ObjectPage",
    "DownloadURL": "DownloadURL", "BucketPolicyRule": "BucketPolicyRule",
    "BucketPolicySet": "BucketPolicySet",
    "CreateCollection": "CreateCollectionRequest", "RecordData": "RecordDataRequest",
    "CreateFunction": "CreateFunctionRequest", "CreateFunctionRevision": "CreateFunctionRevisionRequest",
    "SetActiveFunctionRevision": "SetActiveFunctionRevisionRequest",
    "CreateSecret": "CreateSecretRequest", "SecretValue": "SecretValueRequest",
    "NewBucket": "NewBucketRequest", "ReplaceBucketPolicies": "ReplaceBucketPoliciesRequest",
}

FIELD_NAMES = {
    "ID": "ID", "ProjectID": "ProjectID", "CollectionID": "CollectionID",
    "BucketID": "BucketID", "RecordID": "RecordID", "RoleIDs": "RoleIDs",
    "PrincipalID": "PrincipalID", "ABIVersion": "ABIVersion",
    "Sha256": "Digest", "URL": "URL",
}


def go_name(name):
    pieces = name.split("_")
    acronyms = {"id": "ID", "abi": "ABI", "sha256": "Sha256", "url": "URL"}
    return "".join(acronyms.get(part, part[:1].upper() + part[1:]) for part in pieces)


def type_of(schema, components):
    if "$ref" in schema:
        name = schema["$ref"].rsplit("/", 1)[-1]
        return GO_TYPES.get(name, go_name(name))
    types = schema.get("type")
    if isinstance(types, list):
        non_null = [value for value in types if value != "null"]
        if len(non_null) == 1:
            return "*" + type_of({**schema, "type": non_null[0]}, components)
        return "json.RawMessage"
    if types == "array":
        return "[]" + type_of(schema.get("items", {}), components)
    if types == "object":
        additional = schema.get("additionalProperties", False)
        if isinstance(additional, dict):
            return "map[string]" + type_of(additional, components)
        if additional is True or not schema.get("properties"):
            return "map[string]json.RawMessage"
        return "json.RawMessage"
    if "const" in schema and isinstance(schema["const"], int):
        return "int"
    if types == "string" or "enum" in schema or "const" in schema:
        return "string"
    if types == "integer":
        return "int64"
    if types == "number":
        return "float64"
    if types == "boolean":
        return "bool"
    return "json.RawMessage"


def render(doc):
    schemas = doc["components"]["schemas"]
    lines = ["// Code generated from api/openapi.yaml by sdk/go/generate_contracts.py. DO NOT EDIT.",
             "package nucleus", "", "import \"encoding/json\"", ""]
    for name in sorted(MODELS):
        schema = schemas.get(name)
        if not schema or schema.get("type") != "object":
            raise SystemExit(f"OpenAPI component {name} must be an object schema")
        properties = schema.get("properties", {})
        required = set(schema.get("required", []))
        lines.append(f"// {GO_TYPES[name]} is generated from the {name} OpenAPI schema.")
        lines.append(f"type {GO_TYPES[name]} struct {{")
        for wire_name, prop in properties.items():
            field_type = type_of(prop, schemas)
            if name == "Record" and wire_name == "data":
                field_type = "map[string]json.RawMessage"
            if name == "Collection" and wire_name == "schema":
                field_type = "json.RawMessage"
            if name == "Collection" and wire_name == "updated_at":
                field_type = "string"
                required = required | {wire_name}
            if name == "FunctionManifest" and wire_name == "abi_version":
                field_type = "int"
            if name == "FunctionPage" and wire_name == "items":
                lines.append("\tItems []Function `json:\"items\"`")
                lines.append("\tNextCursor *string `json:\"next_cursor,omitempty\"`")
                continue
            if name == "BucketPolicyRule" and wire_name == "expression":
                field_type = "json.RawMessage"
            if wire_name not in required and not field_type.startswith("*"):
                field_type = "*" + field_type
            options = "" if wire_name in required else ",omitempty"
            if name == "CollectionPage" and wire_name == "next_cursor":
                options = ",omitempty"
            field_name = go_name(wire_name)
            field_name = FIELD_NAMES.get(field_name, field_name)
            lines.append(f"\t{field_name} {field_type} `json:\"{wire_name}{options}\"`")
        lines.extend(["}", ""])

    lines.extend(["// OpenAPIOperation describes an operation in the authoritative REST contract.",
                  "type OpenAPIOperation struct {", "\tMethod string", "\tPath string", "}",
                  "", "// openAPIOperations is the generated REST operation catalog.",
                  "var openAPIOperations = map[string]OpenAPIOperation{"])
    for path, path_item in doc.get("paths", {}).items():
        for method, operation in path_item.items():
            operation_id = operation.get("operationId")
            if operation_id:
                lines.append(f"\t{json.dumps(operation_id)}: {{Method: {json.dumps(method.upper())}, Path: {json.dumps(path)}}},")
    lines.extend(["}", "", "// LookupOpenAPIOperation returns the method and path for an OpenAPI operation ID.",
                  "func LookupOpenAPIOperation(operationID string) (OpenAPIOperation, bool) {",
                  "\toperation, ok := openAPIOperations[operationID]", "\treturn operation, ok", "}", ""])
    return "\n".join(lines)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--check", action="store_true", help="fail if the generated file is stale")
    args = parser.parse_args()
    # The repository's reproducible TypeScript toolchain already installs js-yaml.
    parsed = subprocess.run(
        ["node", "-e", "const yaml=require('js-yaml');const fs=require('fs');process.stdout.write(JSON.stringify(yaml.load(fs.readFileSync(0,'utf8'))))"],
        input=SPEC.read_text(encoding="utf-8"), text=True, check=True, capture_output=True,
    )
    document = json.loads(parsed.stdout)
    result = render(document)
    result = subprocess.run(["gofmt"], input=result, text=True, check=True, capture_output=True).stdout
    if args.check:
        if not OUTPUT.exists() or OUTPUT.read_text(encoding="utf-8") != result:
            raise SystemExit("Go SDK OpenAPI output is stale; run python sdk/go/generate_contracts.py")
    else:
        OUTPUT.write_text(result, encoding="utf-8", newline="\n")
