# Security policy

## Supported versions

Security fixes are applied to the current 0.1 release line. Pre-release builds
and older snapshots may require updating to the latest revision before a fix
can be applied.

| Version | Supported |
| --- | --- |
| 0.1.x | Yes |
| Earlier versions | No |

## Privately report a vulnerability

Use the private **Report a vulnerability** flow on the repository's
**Security → Advisories** page. This creates a private GitHub security advisory
visible to the maintainers. Do not open a public issue or discussion for an
unfixed vulnerability, and do not include credentials, enrollment tokens, or
private user data in a report.

Please include:

- the affected revision or version and operating system;
- the configuration or deployment profile involved, with secrets removed;
- reproduction steps or a minimal proof of concept;
- the security impact you observed; and
- any suggested remediation or disclosure constraints.

Maintainers will coordinate validation, remediation, and disclosure in the
private advisory. Please allow time for investigation before public disclosure.

## Current security boundary

The v0.1 server binds only to loopback and exposes health endpoints. Public
authentication, project data APIs, and a public enrollment route are not part
of v0.1. The local host operator and host operating system are trusted; host
administrator compromise is outside the confidentiality boundary. Standalone
SQLite is supported only on a local filesystem with one active nucleus server
per database.

Architecture and tests are not a certification. See `design.md` for the threat
model and planned controls, and do not infer support for later roadmap features
from that design.
