# Task 2 report

## Status

DONE. Commit `cad94b403f1d38ac64b7e2032d56e36933e32f05` implements the shared database service and project-scoped policy repository on top of `63a489b`.

## Service behavior and interfaces

- Construct the service with `database.NewService(database.NewSQLiteRepository(db), policy.NewSQLiteRepository(db))`. Each of its seven methods takes a request-scoped `identity.ProjectScope` from the authentication layer.
- Each operation checks its role permission and loads current rules for that project, resource type, and action once. SQLite binds the three predicates and a limit of `policy.MaxRules+1`. The repository rejects excess rules and malformed rows without returning a partial rule set.
- Wildcard allow rules can authorize creates. Record creation evaluates normalized data including schema defaults. Update authorizes the stored record, merges the partial patch, validates the complete proposed record, and rechecks policy on that proposal. Delete authorizes the stored record. Both mutation paths require the client version to match the authorized snapshot and use the repository's atomic version predicate.
- ListRecords accepts a `*policy.Expression` filter. A nil pointer omits the filter. Results contain the records, last scanned creation time and ID, a more-candidates flag, and an error. Each call evaluates at most 1,000 candidates in batches of at most 200. A page with zero visible records may have a continuation key. The service caps positive limits at 200, uses 50 for zero, and rejects negative limits.
- Collection listing computes the wildcard decision and resource-specific exceptions from the current rules. A new scoped repository method binds the exception IDs as a JSON array and applies the inclusion or exclusion predicate before sorting and limiting results. Existing repository method signatures remain available.
- The service uses `database.ErrDenied` and preserves the existing typed invalid, not-found, and conflict errors. Errors loading or evaluating authorization rules fail closed.

## Validation and design decisions

- Rule rows can apply across collections. The loader verifies positive versions, effects, JSON keys, AST structure, operators, scalar literals, and configured limits. Authorization binds referenced field names and types to the selected collection. Duplicate or noncanonical property names and invalid UTF-8 in policy JSON are rejected.
- Filters accept only declared record fields representable by the existing typed policy engine. Integers and booleans use their native kinds. Text, timestamps, UUIDs, and references use string comparisons. JSON and fixed-point decimal fields have no matching policy scalar kind. Filter comparison on a missing or null value excludes the candidate. Authorization evaluation errors deny the operation.
- Both administrative collection operations require role permission and policy allow. Resource-specific collection read rules are evaluated for the collection ID. Record-specific read, write, and delete rules use record IDs.
- Current role and membership resolution belongs to the authenticated request boundary. A real SQLite integration test calls access validation, project scope resolution, and the database service and demonstrates immediate effects of removing a permission or membership.

## TDD and verification

- Initial RED run of `go test ./internal/database ./internal/policy -count=1` identified missing service, denial sentinel, and policy repository APIs.
- During self-review, a regression test returned an empty result for a permitted 203rd collection. Filtering in the repository before applying the SQL limit fixed this case. A second test showed duplicate `op` keys selecting the last decision. Strict recursive property checking fixed this and a separately reproduced Unicode case-folding alias.
- Focused final run of `go test ./internal/database ./internal/policy -count=1` passed both packages.
- `go test ./... -count=1` passed all 11 packages on Go 1.27.4, Windows amd64.
- `gofmt -l internal/policy internal/database` produced no output. `git diff --cached --check` passed, and the tracked worktree was clean after committing.
- Reviewed tenant predicates and SQL bindings, wildcard versus targeted rule behavior, mutation version checks, bounded rule and candidate queries, last-scanned key handling, and the staged file list.

## Files changed

- `internal/database/service.go` and `internal/database/service_test.go`
- `internal/database/records.go` and `internal/database/sqlite_repository.go`
- `internal/policy/policy.go`
- `internal/policy/sqlite_repository.go` and `internal/policy/sqlite_repository_test.go`

## Review fix round 1

All five Important findings have regression coverage.

1. Ordinary authorization now requires a concrete resource ID. An explicit wildcard mode accepts only record creation (record.write), collection creation, and the collection.read listing baseline. It rejects requests carrying both a concrete ID and the wildcard flag. Tests cover targeted rules and omitted IDs.
2. The policy JSON decoder checks operand and scalar property types before unmarshalling. It rejects explicit null, empty field references, unexpected empty arrays, duplicate keys, and incorrect tagged scalar payloads. RED evidence included an allow expression with `field:null` loading as unconditional true.
3. Record operations verify the role and load a project/action rule set with at least one applicable allow before looking up the collection. The regression test observed different outcomes between absent and present collections without rules, with malformed rules, and with only deny rules. Each case now returns `ErrDenied`. A missing collection under a valid allow returns `ErrNotFound`.
4. The policy query checks BLOB byte length in its projection. An oversized rule yields an invalid row that denies the whole action, including when another valid rule would allow access. A multibyte fixture verifies that SQLite character count alone is insufficient. A temporary five-iteration Go benchmark on a 2 MiB persisted expression with an embedded NUL measured 4,245,412 Go heap bytes per lookup before the projection guard and 33,406 afterwards.
5. Missing or null record operands have a distinct evaluation outcome. They deny the affected candidate, and listing continues through later authorized rows. A test verifies absent and explicit-null rows between three visible records. A second regression showed that the missing operand could mask schema errors in a subsequent rule for the same row. The evaluator now processes the remaining applicable rules and fails the request on malformed policy.

### Verification

- Focused RED runs reproduced the missing resource ID allow, null operand allow, collection-existence difference, and interrupted listing. The expanded missing-operand case also demonstrated malformed policy being ignored before the final change.
- `go test ./internal/policy ./internal/database -count=1` passed both packages.
- `go test ./... -count=1` passed all 11 packages on Windows amd64.
- `gofmt -l internal/policy internal/database` produced no output. `git diff --check` passed.
- The separate Minor observation on ownership of the update patch map remains tracked for final branch review as requested.

## Review fix round 2

The service now checks whether a scoped allow rule can match the requested resource ID before loading a collection or its schema. Create requires a wildcard allow. Get, update, and delete require either a wildcard allow or an allow for the exact record. Listing may use any scoped allow, and evaluates each scanned record using its ID and data.

- `TestServiceChecksResourceSelectorBeforeCollectionLookup` initially reproduced the existence disclosure. With only a targeted allow for another record, create on an absent collection and concrete operations on absent collections or records returned `ErrNotFound`. All now return `ErrDenied` consistently, including when the collection and mismatched record exist.
- The same test confirms that the targeted record is readable, that an applicable selector preserves not-found for a missing collection, and that targeted-only listing includes the authorized record.
- Reviewed all service entry points against the ordering of selector preflight, collection/schema lookup, row lookup, and policy condition evaluation.
- Focused selector, missing-rule, and mutation authorization tests passed. `go test ./... -count=1` passed all 11 packages, formatting was clean, and `git diff --check -- internal/database` passed.
- The separate tracked plan edit was excluded from this fix.

### Focused selector test command and output

```text
go test ./internal/database ./internal/policy -run '^TestServiceChecksResourceSelectorBeforeCollectionLookup$' -count=1
ok  	github.com/k18labs/nucleus/internal/database	0.095s
ok  	github.com/k18labs/nucleus/internal/policy	0.072s [no tests to run]
```
