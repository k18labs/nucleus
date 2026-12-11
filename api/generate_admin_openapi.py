"""Regenerate the administration paths and schemas in the OpenAPI 3.1 contract."""
from pathlib import Path
import json
import re

SPEC = Path(__file__).with_name("openapi.yaml")
PROJECT = "/v1/projects/{project_id}"
paths = {}
schemas = {}


def ref(name):
    return {"$ref": "#/components/schemas/" + name}


def obj(name, props, optional=()):
    schemas[name] = {"type": "object", "additionalProperties": False,
                     "required": [key for key in props if key not in optional], "properties": props}


string = {"type": "string"}
identifier = {"type": "string", "minLength": 1}
timestamp = {"type": "string", "format": "date-time"}
nullable_time = {"type": ["string", "null"], "format": "date-time"}
integer = {"type": "integer", "minimum": 0}
rule_action = {"enum": ["record.read", "record.write", "record.delete"]}
effect = {"enum": ["allow", "deny"]}


def array(item):
    return {"type": "array", "items": item}


def page(name, item):
    obj(name, {"items": array(ref(item)), "next_cursor": {"type": ["string", "null"]}})


obj("PasswordProof", {"password": identifier})
obj("OperatorPasswordProof", {"password": identifier, "code": {"type": "string", "minLength": 6, "maxLength": 128}}, ["password", "code"])
obj("OperatorLoginChallenge", {"challenge_token": {"type": "string", "minLength": 43, "maxLength": 43, "writeOnly": True},
                               "challenge_expires_at": timestamp, "enrollment_required": {"type": "boolean"}})
obj("BrowserOperatorChallenge", {"challenge_expires_at": timestamp, "enrollment_required": {"type": "boolean"}})
schemas["OperatorLoginResult"] = {"oneOf": [ref("Credentials"), ref("OperatorLoginChallenge")]}
schemas["BrowserOperatorLoginResult"] = {"type": "object", "additionalProperties": False,
                                          "required": ["challenge_expires_at", "enrollment_required"],
                                          "properties": {"challenge_expires_at": timestamp,
                                                         "enrollment_required": {"type": "boolean"}}}
obj("OperatorLoginCompletion", {"challenge_token": {"type": "string", "minLength": 43, "maxLength": 43,
                                                       "writeOnly": True},
                                 "code": {"type": "string", "minLength": 6, "maxLength": 128, "writeOnly": True}})
obj("OperatorChallenge", {"challenge_token": {"type": "string", "minLength": 43, "maxLength": 43, "writeOnly": True}})
obj("OperatorEmptyRequest", {})
obj("OperatorMFACode", {"code": {"type": "string", "minLength": 6, "maxLength": 128, "writeOnly": True}})
obj("OperatorStepUpWithMFA", {"password": {**identifier, "writeOnly": True},
                               "code": {"type": "string", "minLength": 6, "maxLength": 128, "writeOnly": True}})
schemas["OperatorEnrollmentConfirmation"] = {"oneOf": [ref("OperatorMFACode"), ref("OperatorLoginCompletion")]}
obj("OperatorProvisioning", {"provisioning_uri": {"type": "string", "format": "uri", "writeOnly": True}})
obj("OperatorRecoveryCodes", {"recovery_codes": {"type": "array", "minItems": 10, "maxItems": 10,
                                                  "items": {"type": "string", "minLength": 35, "maxLength": 35,
                                                            "writeOnly": True}}})
obj("BrowserEnrollmentResult", {"csrf_token": identifier, "session_id": identifier,
                                 "access_expires_at": timestamp, "refresh_expires_at": timestamp,
                                 "recovery_codes": {"type": "array", "minItems": 10, "maxItems": 10,
                                                    "items": {"type": "string", "minLength": 35, "maxLength": 35,
                                                              "writeOnly": True}}})
obj("OperatorEnrollmentResult", {"access_token": {**identifier, "writeOnly": True},
                                  "refresh_token": {**identifier, "writeOnly": True},
                                  "access_expires_at": timestamp, "refresh_expires_at": timestamp,
                                  "token_type": {"type": "string", "const": "Bearer"},
                                  "recovery_codes": {"type": "array", "minItems": 10, "maxItems": 10,
                                                     "items": {"type": "string", "minLength": 35, "maxLength": 35,
                                                               "writeOnly": True}}})
obj("SessionCSRF", {"csrf_token": identifier, "session_id": identifier, "project_id": identifier, "access_current": {"type":"boolean"}, "recent_password": {"type":"boolean"}}, ["session_id", "project_id"])
obj("BrowserSession", {"session_id": identifier, "csrf_token": identifier,
                       "access_expires_at": timestamp, "refresh_expires_at": timestamp})
obj("OperatorIdentity", {"principal_type": {"const": "operator"}, "principal_id": identifier,
                         "platform_role": {"enum": ["operator", "auditor"]}})
obj("NewProject", {"name": identifier, "slug": identifier})
obj("ProjectInfo", {"id": identifier, "name": string, "slug": string, "status": string, "created_at": timestamp})
page("ProjectPage", "ProjectInfo")
obj("ProjectUser", {"id": identifier, "email": string, "status": string,
                    "created_at": timestamp, "verified_at": nullable_time})
page("UserPage", "ProjectUser")
obj("InviteUser", {"email": identifier})
obj("Invitation", {"user_id": identifier, "verification_url": {"type": "string", "format": "uri"}, "expires_at": timestamp})
obj("CompleteInvitation", {"token": identifier, "password": identifier})
role = {"principal_type": identifier, "principal_id": identifier, "role_name": identifier}
obj("RoleChange", role)
obj("Membership", {**role, "created_at": timestamp})
page("MembershipPage", "Membership")
obj("ProjectSession", {"id": identifier, "user_id": identifier, "created_at": timestamp,
                       "access_expires_at": timestamp, "expires_at": timestamp, "revoked_at": nullable_time})
page("SessionPage", "ProjectSession")
# Project policies are schema-bound at runtime; the policy engine validates the AST.
expression = {"type": "object", "required": ["op"], "properties": {"op": identifier}}
obj("PolicyRule", {"effect": effect, "expression": expression})
obj("InheritedPolicyRule", {"effect": effect, "expression": expression, "scope": {"enum": ["project", "record"]},
                            "resource_id": identifier, "version": integer}, ["resource_id"])
obj("PolicySet", {"action": rule_action, "version": integer, "rules": array(ref("PolicyRule")),
                  "inherited_rules": array(ref("InheritedPolicyRule"))}, ["inherited_rules"])
obj("ReplacePolicy", {"expected_version": integer, "rules": array(ref("PolicyRule"))})
obj("PolicySample", {"expression": expression, "sample_data": {"type": "object"}})
obj("PolicyPreview", {"matches": {"type": "boolean"}})
obj("AuditEvent", {**{k: string for k in ("id", "project_id", "actor_type", "actor_id", "action", "target_type",
                                         "target_id", "outcome", "request_id")}, "created_at": timestamp},
    ["project_id", "actor_type", "actor_id"])
page("AuditPage", "AuditEvent")
obj("AdminDeniedError", {"code": {"type": "string", "enum": ["PERMISSION_DENIED", "STEP_UP_REQUIRED"]},
                         "message": string, "request_id": {"type": "string", "format": "uuid"}})
SENSITIVE = {"createProject", "adoptStarter", "inviteUser", "disableUser", "grantRole",
             "revokeRole", "revokeSession", "replacePolicy"}


def operation(method, path, name, response=None, body=None, *, status=200, auth="either", paged=False):
    pair = {"browserAccess": [], "browserRefresh": []}
    security = {"either": [{"bearerAuth": []}, {"browserAccess": []} if method == "GET" else pair], "public": [],
                "bearer": [{"bearerAuth": []}], "login": [{"browserLogin": []}, pair],
                "cookie": [pair], "refresh": [pair]}[auth]
    params = []
    for key in re.findall(r"{([^}]+)}", path):
        params.append({"name": key, "in": "path", "required": True, "schema": rule_action if key == "action" else identifier})
    if paged:
        params.extend({"$ref": "#/components/parameters/" + key} for key in ("Limit", "Cursor"))
    if auth in {"either", "cookie"}:
        params.append({"$ref": "#/components/parameters/BrowserSessionID"})
    if method != "GET" and auth in {"either", "cookie", "refresh", "login"}:
        for key in ("Origin", "X-Nucleus-CSRF"):
            params.append({"name": key, "in": "header", "required": auth != "either", "schema": identifier,
                           "description": "Required when using browser cookies."})
    op = {"operationId": name, "security": security}
    if auth == "login":
        op["description"] = "Supply a pre-authentication login cookie, or a stale session cookie pair, and its matching CSRF header. A current renewable session must sign out first."
    if params:
        op["parameters"] = params
    if body:
        op["requestBody"] = {"required": True, "content": {"application/json": {"schema": ref(body)}}}
    result = {"description": "Success."}
    if response:
        result["content"] = {"application/json": {"schema": ref(response)}}
    op["responses"] = {str(status): result}
    for code, component in [(400, "BadRequest"), (401, "Unauthenticated"), (403, "Denied"), (404, "NotFound"),
                            (409, "Conflict"), (412, "Stale"), (413, "TooLarge"), (429, "Limited"), (503, "Unavailable")]:
        if code == 403 and name in SENSITIVE:
            component = "AdminDenied"
        op["responses"][str(code)] = {"$ref": "#/components/responses/" + component}
    paths.setdefault(path, {})[method.lower()] = op


operator = "/v1/auth/operator"
for suffix, body in [("login", "Login"), ("refresh", "Refresh")]:
    result = "OperatorLoginResult" if suffix == "login" else "Credentials"
    operation("POST", operator + "/" + suffix, "operator" + suffix.title(), result, body, auth="public")
operation("POST", operator + "/login/complete", "completeOperatorLogin", "Credentials", "OperatorLoginCompletion", auth="public")
operation("POST", operator + "/enrollment/begin", "beginOperatorEnrollment", "OperatorProvisioning", "OperatorChallenge", auth="public")
operation("POST", operator + "/enrollment/confirm", "confirmOperatorEnrollment", "OperatorEnrollmentResult", "OperatorEnrollmentConfirmation", auth="public")
operation("POST", operator + "/recovery-codes/regenerate", "regenerateOperatorRecoveryCodes", "OperatorRecoveryCodes", "OperatorStepUpWithMFA", auth="bearer")
browser_operator = "/v1/auth/browser/operator"
operation("POST", browser_operator + "/session", "browserOperatorLogin", "BrowserOperatorLoginResult", "Login", auth="login")
operation("POST", browser_operator + "/enrollment/begin", "browserBeginOperatorEnrollment", "OperatorProvisioning", "OperatorEmptyRequest", auth="login")
operation("POST", browser_operator + "/session/complete", "browserCompleteOperatorLogin", "BrowserSession", "OperatorMFACode", auth="login")
operation("POST", browser_operator + "/enrollment/confirm", "browserConfirmOperatorEnrollment", "BrowserEnrollmentResult", "OperatorMFACode", auth="login")
operation("POST", browser_operator + "/recovery-codes/regenerate", "regenerateBrowserOperatorRecoveryCodes", "OperatorRecoveryCodes", "OperatorStepUpWithMFA", auth="cookie")
operation("GET", operator + "/me", "operatorGetMe", "OperatorIdentity")
operation("POST", operator + "/logout", "operatorLogout", status=204, auth="bearer")
operation("POST", operator + "/step-up", "operatorStepUp", body="OperatorPasswordProof", status=204, auth="bearer")
operation("POST", PROJECT + "/auth/step-up", "userStepUp", body="OperatorPasswordProof", status=204, auth="bearer")
operation("GET", "/v1/auth/browser/csrf", "getBrowserCSRF", "SessionCSRF", auth="public")
for kind, login, group in [("Operator", "/v1/auth/browser/operator/session", "/v1/auth/browser/operator"),
                            ("User", PROJECT + "/auth/browser/session", PROJECT + "/auth/browser/session")]:
    response = "BrowserOperatorLoginResult" if kind == "Operator" else "BrowserSession"
    operation("POST", login, "browser" + kind + "Login", response, "Login", auth="login")
    operation("POST", group + "/refresh", "browser" + kind + "Refresh", "BrowserSession", auth="refresh")
    operation("POST", group + "/logout", "browser" + kind + "Logout", status=204, auth="refresh")
    body = "OperatorPasswordProof" if kind == "Operator" else "PasswordProof"
    operation("POST", group + "/step-up", "browser" + kind + "StepUp", body=body, status=204, auth="cookie")

operation("GET", "/v1/projects", "listProjects", "ProjectPage", paged=True)
operation("POST", "/v1/projects", "createProject", "ProjectInfo", "NewProject", status=201)
operation("POST", PROJECT + "/adopt-starter", "adoptStarter", "ProjectInfo")
operation("GET", PROJECT + "/users", "listUsers", "UserPage", paged=True)
operation("POST", PROJECT + "/invitations", "inviteUser", "Invitation", "InviteUser", status=201)
operation("POST", PROJECT + "/auth/invitations/complete", "completeInvitation", body="CompleteInvitation", status=204, auth="public")
operation("POST", PROJECT + "/users/{user_id}/disable", "disableUser", status=204)
operation("GET", PROJECT + "/memberships", "listMemberships", "MembershipPage", paged=True)
for verb in ("grant", "revoke"):
    operation("POST", PROJECT + "/memberships/" + verb, verb + "Role", body="RoleChange", status=204)
operation("GET", PROJECT + "/sessions", "listSessions", "SessionPage", paged=True)
operation("POST", PROJECT + "/sessions/{session_id}/revoke", "revokeSession", status=204)
policy = PROJECT + "/collections/{id}/policies/{action}"
operation("GET", policy, "listPolicies", "PolicySet")
operation("PUT", policy, "replacePolicy", "PolicySet", "ReplacePolicy")
operation("POST", policy + "/preview", "previewPolicy", "PolicyPreview", "PolicySample")
operation("GET", PROJECT + "/audit", "listProjectAudit", "AuditPage", paged=True)
operation("GET", "/v1/audit", "listPlatformAudit", "AuditPage", paged=True)


# Emit YAML mappings and sequences with JSON-quoted scalar values. Both
# forms are part of YAML 1.2 and require only the Python standard library.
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
        start, end = ("# " + marker + " generated admin " + section for marker in ("BEGIN", "END"))
        before, rest = text.split(start + "\n")
        _, after = rest.split(end, 1)
        text = before + start + "\n" + "\n".join(mapping(values, indent)) + "\n" + end + after
    SPEC.write_bytes(text.encode("utf-8"))


if __name__ == "__main__":
    main()
