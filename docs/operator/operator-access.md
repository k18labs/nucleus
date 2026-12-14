# Operator account access

The first operator is created with `nucleus operator enroll`. On first sign-in,
the operator must finish TOTP enrollment before receiving an ordinary session.
Enrollment also returns ten one-time recovery codes. Save them in an operator
controlled recovery location; nucleus does not display them again.

To add an operator or auditor, run:

```sh
nucleus operator add --config PATH --role operator|auditor [--email EMAIL]
```

The command requires an already enrolled acting operator. It prompts for that
operator's email, password, and a TOTP or unused recovery code to complete MFA
login. It then requests a fresh TOTP or recovery code for the sensitive
operator-management step-up, followed by the new account's email and password.
Password and factor prompts are hidden. The command revokes its temporary
session when it exits.

If an operator loses the authenticator and all recovery codes, a host operator
can reset that exact account with:

```sh
nucleus operator mfa reset --config PATH --operator ID
```

This requires an interactive terminal. The command displays the normalized
email, ID, platform role, and status for the selected operator. Only the
`operator` role can be reset; auditor accounts are rejected without changing
their sessions or factor state. The command then requires the exact
`RESET MFA ID EMAIL` confirmation. It rechecks the confirmed email inside the
reset transaction, revokes that operator's sessions, removes factor and
recovery state, and records a metadata-only platform audit event atomically.
The operator must enroll TOTP again at next sign-in. The reset is host-local
and has no network endpoint.
