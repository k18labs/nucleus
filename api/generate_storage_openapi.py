"""Regenerate the v0.5 object-storage paths and schemas in OpenAPI."""
from pathlib import Path
import json
import re

SPEC = Path(__file__).with_name("openapi.yaml")
PROJECT = "/v1/projects/{project_id}"
paths = {}
schemas = {}


def ref(name):
    return {"$ref": "#/components/schemas/" + name}


def obj(name, props, required=None):
    schemas[name] = {"type": "object", "additionalProperties": False,
                     "required": list(props) if required is None else required,
                     "properties": props}


def page(name, item):
    obj(name, {"items": {"type": "array", "items": ref(item)},
               "next_cursor": {"type": ["string", "null"]}})


def operation(method, path, name, response=None, body=None, *, status=200, auth="either", paged=False):
    browser = {"browserAccess": []} if method == "GET" else {"browserAccess": [], "browserRefresh": []}
    security = {"either": [{"bearerAuth": []}, browser], "public": []}[auth]
    params = []
    for key in re.findall(r"{([^}]+)}", path):
        params.append({"name": key, "in": "path", "required": True,
                       "schema": {"type": "string", "minLength": 1}})
    if paged:
        params += [{"$ref": "#/components/parameters/Limit"}, {"$ref": "#/components/parameters/Cursor"}]
    if auth == "either":
        params.append({"$ref": "#/components/parameters/BrowserSessionID"})
        if method != "GET":
            for key in ("Origin", "X-Nucleus-CSRF"):
                params.append({"name": key, "in": "header", "required": False,
                               "schema": {"type": "string", "minLength": 1},
                               "description": "Required when using browser cookies."})
    op = {"operationId": name, "security": security}
    if params:
        op["parameters"] = params
    if body:
        op["requestBody"] = {"required": True, "content": {"application/json": {"schema": ref(body)}}}
    result = {"description": "Success."}
    if response:
        result["content"] = {"application/json": {"schema": ref(response)}}
    op["responses"] = {str(status): result}
    for code, component in [(400, "BadRequest"), (401, "Unauthenticated"), (403, "Denied"),
                            (404, "NotFound"), (409, "Conflict"), (413, "TooLarge"),
                            (429, "Limited"), (503, "Unavailable")]:
        op["responses"][str(code)] = {"$ref": "#/components/responses/" + component}
    paths.setdefault(path, {})[method.lower()] = op
    return op


string = {"type": "string"}
positive = {"type": "integer", "minimum": 0}
timestamp = {"type": "string", "format": "date-time"}
obj("Bucket", {"id": {"type": "string", "minLength": 1}, "project_id": {"type": "string", "minLength": 1},
                "name": {"type": "string"}, "quota_bytes": positive, "policy_version": positive,
                "created_at": timestamp})
obj("Object", {"id": {"type": "string", "minLength": 1}, "project_id": {"type": "string", "minLength": 1},
                "bucket_id": {"type": "string", "minLength": 1}, "object_key": string, "size": positive,
                "sha256": {"type": "string", "pattern": "^[0-9a-f]{64}$"},
                "content_type": {"const": "application/octet-stream"}, "created_at": timestamp})
page("BucketPage", "Bucket")
page("ObjectPage", "Object")
obj("NewBucket", {"name": {"type": "string", "minLength": 1, "maxLength": 128}})
obj("DownloadURL", {"url": {"type": "string", "format": "uri"}})
obj("BucketPolicyRule", {"action": {"enum": ["object.create", "object.read", "object.delete"]},
                         "effect": {"enum": ["allow", "deny"]},
                         "expression": {"type": "object", "required": ["op"],
                                        "properties": {"op": {"type": "string"}}, "additionalProperties": True}})
obj("BucketPolicySet", {"version": {"type": "integer", "minimum": 1},
                         "rules": {"type": "array", "items": ref("BucketPolicyRule")}})
obj("ReplaceBucketPolicies", {"expected_version": {"type": "integer", "minimum": 1},
                               "rules": {"type": "array", "items": ref("BucketPolicyRule")}})

buckets = PROJECT + "/buckets"
operation("GET", buckets, "listBuckets", "BucketPage", paged=True)
operation("POST", buckets, "createBucket", "Bucket", "NewBucket", status=201)
upload = operation("POST", buckets + "/{bucket_id}/uploads", "uploadObject", "Object", status=201)
upload["parameters"] += [
    {"name": "X-Upload-Size", "in": "header", "required": True,
     "schema": {"type": "integer", "minimum": 0}, "description": "Expected total object bytes."},
    {"name": "X-Content-SHA256", "in": "header", "required": False,
     "schema": {"type": "string", "pattern": "^[0-9a-f]{64}$"}},
    {"name": "X-Object-Key", "in": "header", "required": False,
     "schema": {"type": "string", "maxLength": 3079},
     "description": "Display metadata only. Use RFC 8187 UTF-8 extended form (UTF-8'' prefix and percent-encoded UTF-8 bytes). Legacy ASCII values without the prefix are accepted; values with the prefix are decoded as RFC 8187. Never a filesystem path."},
]
upload["requestBody"] = {"required": True, "content": {"application/octet-stream": {
    "schema": {"type": "string", "format": "binary"}}},
    "description": "Stream exactly X-Upload-Size bytes; Content-Type is ignored and stored bytes are served as application/octet-stream."}
objects = buckets + "/{bucket_id}/objects"
operation("GET", objects, "listObjects", "ObjectPage", paged=True)
download = operation("GET", objects + "/{object_id}", "downloadObject", auth="either")
download["responses"]["200"] = {"description": "Private object bytes.",
    "headers": {"Content-Disposition": {"schema": {"type": "string"}},
                "X-Content-Type-Options": {"schema": {"const": "nosniff"}}},
    "content": {"application/octet-stream": {"schema": {"type": "string", "format": "binary"}}}}
operation("DELETE", objects + "/{object_id}", "deleteObject", status=204)
operation("POST", objects + "/{object_id}/download-url", "createDownloadURL", "DownloadURL", status=201)
signed = operation("GET", PROJECT + "/storage/signed/{token}", "downloadSignedObject", auth="public")
signed["description"] = "Redeem a short-lived signed capability. Do not send cookies or Authorization credentials."
signed["responses"]["200"] = download["responses"]["200"]
policy_path = buckets + "/{bucket_id}/policies"
operation("GET", policy_path, "listBucketPolicies", "BucketPolicySet")
replace = operation("PUT", policy_path, "replaceBucketPolicies", "BucketPolicySet", "ReplaceBucketPolicies")
replace["responses"]["403"] = {"$ref": "#/components/responses/AdminDenied"}


def mapping(values, indent):
    lines = []
    for key, value in values.items():
        if isinstance(value, dict) and value:
            lines.append(" " * indent + json.dumps(key) + ":")
            lines.extend(mapping(value, indent + 2))
        else:
            lines.append(" " * indent + json.dumps(key) + ": " + json.dumps(value))
    return lines


def main():
    text = SPEC.read_text(encoding="utf-8")
    for section, values, indent in [("paths", paths, 2), ("schemas", schemas, 4)]:
        start, end = ("# " + marker + " generated storage " + section for marker in ("BEGIN", "END"))
        before, rest = text.split(start + "\n")
        _, after = rest.split(end, 1)
        text = before + start + "\n" + "\n".join(mapping(values, indent)) + "\n" + end + after
    SPEC.write_bytes(text.encode("utf-8"))


if __name__ == "__main__":
    main()
