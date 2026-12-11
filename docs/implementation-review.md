# Nucleus implementation branch review

## Change scope

This branch contains the staged Nucleus implementation through v0.8 in 186 commits, plus the local v0.9 and v1.0 worktree changes. Against `origin/main`, the current combined diff spans roughly 406 files and adds approximately 84,000 lines. It includes backend services and persistence, REST/gRPC contracts, the console, TypeScript and Go SDKs, migrations, container/release workflows, operator documentation, and acceptance evidence.

## Local evidence

The v1.0 operations plan and compatibility register record fresh local Go and race suites, PostgreSQL 17.12 and RustFS 1.0.7 integration, API/SDK/browser/fresh-install checks, and an unsigned local release rehearsal. Review those records and rerun the repository workflows before merging.

## Open release gates

- Hosted CI and signed GitHub release have not run for this branch.
- Independent authentication/security review remains required.
- Production-provider PostgreSQL PITR, S3/object reconciliation, keyring alignment, and traffic cutover remain unverified.
- Delegated Linux cgroup enforcement and native ARM64 isolation execution remain unverified.
- Linux reference-host and full v1.0 performance acceptance remain open.

The branch does not claim production readiness or completed release acceptance. See `docs/compatibility/roadmap-acceptance.md`, `docs/superpowers/plans/2026-12-10-nucleus-v1.0-operations.md`, and `docs/operator/backup-restore.md` for evidence and limits.
