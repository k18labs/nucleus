# Release artifacts

Pushing a stable semantic version tag (`vMAJOR.MINOR.PATCH`, with no prerelease
or build metadata) from a clean checkout
starts the Linux release workflow. It runs formatting, module verification,
build, vet, unit/integration, race, vulnerability, license, generated-code,
API/migration compatibility, SDK, browser and fresh-install gates before it builds `nucleus` archives for Linux
amd64 and arm64 with CGO disabled. Each archive includes the Apache-2.0 license
and project README. The server's `version` command reports the tag used for the
build.

The workflow creates a **draft** GitHub release. Drafts are for maintainer
review and are not public release announcements. The draft includes the two
server archives, one Docker-loadable image archive per architecture,
`SHA256SUMS`, an SPDX SBOM generated from the checked-out source tree, and a
per-architecture image SBOM generated from the built OCI image. Each
binary archive, image archive, SBOM, and the checksum manifest has a keyless Sigstore signature
bundle (`.sigstore.json`) created using the GitHub Actions OIDC identity.
The isolated `nucleus-worker` executable is omitted while its security gate
remains open. GitHub Actions also creates provenance and SBOM attestations for
the archives and images. The attestations require GitHub's artifact
attestation service. Sigstore signature bundles carry the signing certificate
and transparency-log proof. Offline verification still requires a separately
trusted Sigstore root; retaining a bundle alone is not enough to establish
trust.

Release validation also runs the full Go suite with PostgreSQL 17.12 required,
then applies the explicit PostgreSQL skip/conformance assertion and runs
RustFS-backed S3 integration tests before artifact creation. PostgreSQL runs
as a digest-pinned service isolated to the GitHub Actions job; tests create
and drop uniquely named schemas. The job verifies the server version is
exactly PostgreSQL 17.12. For the first
semantic release, there is no prior release contract to compare; later tags
must have a reachable previous release tag or the compatibility gate fails.

After review and approval of the release gates, a maintainer may publish the
draft. Do not publish a release while required security review, supported
platform validation, or performance gates remain unresolved. Registry
publication and Windows/macOS artifacts are not provided yet. See the
[container guide](container.md) for runtime setup.

Verify a signature and its expected GitHub workflow identity, replacing
`ASSET` with the downloaded file name:

```sh
cosign verify-blob "ASSET" \
  --bundle "ASSET.sigstore.json" \
  --certificate-identity-regexp '^https://github.com/k18labs/nucleus/.github/workflows/release-linux.yml@refs/tags/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Verify archive checksums from the release download directory:

```sh
sha256sum --check SHA256SUMS
```

`SHA256SUMS` includes the archives and SPDX files, but not its own detached
signature bundle. Verify the `SHA256SUMS.sigstore.json` bundle with the first
`cosign verify-blob` example above.

The `cosign verify-blob` command above uses cosign's configured Sigstore trust
root. For offline verification, first obtain and authenticate the appropriate
Sigstore trusted-root material through your organization's trusted process,
then pass it explicitly with `--trusted-root`:

```sh
cosign verify-blob "ASSET" \
  --bundle "ASSET.sigstore.json" \
  --trusted-root ./trusted-root.json \
  --certificate-identity-regexp '^https://github.com/k18labs/nucleus/.github/workflows/release-linux.yml@refs/tags/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Keep trusted-root acquisition and authentication separate from the artifact
download being verified. Do not accept a root file supplied only beside the
artifact bundle as its own trust anchor.

Load one of the Docker-compatible image archives into Docker:

```sh
docker load --input nucleus_v1.0.0_linux_amd64.docker.tar
```

Verify provenance for an archive with GitHub CLI, replacing the filename with
the downloaded asset:

```sh
gh attestation verify nucleus_v1.0.0_linux_amd64.tar.gz \
  --repo k18labs/nucleus \
  --signer-workflow k18labs/nucleus/.github/workflows/release-linux.yml
```

Verify the SPDX SBOM attestation against the same archive:

```sh
gh attestation verify nucleus_v1.0.0_linux_amd64.tar.gz \
  --repo k18labs/nucleus \
  --signer-workflow k18labs/nucleus/.github/workflows/release-linux.yml \
  --predicate-type https://spdx.dev/Document/v2.3
```

For offline GitHub attestation verification, obtain `trusted_root.jsonl` using
`gh attestation trusted-root` on a connected trusted machine and authenticate
it through your organization's trust process. Download the relevant
attestation bundle while online, then verify the file, bundle, repository,
workflow identity, and trusted root together:

```sh
gh attestation download nucleus_v1.0.0_linux_amd64.tar.gz \
  --repo k18labs/nucleus \
  --predicate-type https://slsa.dev/provenance/v1

gh attestation verify nucleus_v1.0.0_linux_amd64.tar.gz \
  --repo k18labs/nucleus \
  --signer-workflow k18labs/nucleus/.github/workflows/release-linux.yml \
  --bundle <digest-named-bundle.jsonl> \
  --custom-trusted-root ./trusted_root.jsonl
```

`gh attestation download` writes a digest-named JSONL bundle in the current
directory. Record the filename it reports and supply that path to `--bundle`.
Repeat download and verification with `--predicate-type
https://spdx.dev/Document/v2.3` and a distinct bundle filename for the SPDX
attestation. When the CLI offers no `--predicate-type` on download, download
all available bundles and select the expected predicate during verification.
Never trust bundle metadata in place of validating the artifact digest and
signer identity.

For a container image archive, run the same two commands with the exact local
archive path, for example `dist/nucleus_v1.0.0_linux_amd64.docker.tar`, and
the same `--repo` and `--signer-workflow` flags. The workflow attests
provenance for the image archive and an SPDX predicate for that archive using
the matching architecture-specific image SBOM. GitHub attestation verification
queries GitHub unless a downloaded bundle and authenticated custom trusted root
are supplied.

The source SBOM inventories the checked-out source tree and its detected
dependencies; it is not a byte-for-byte inventory of either binary archive.
Image SBOMs inventory the corresponding built OCI image. These files are
included with the release, individually signed, and bound to their relevant
archive digests by GitHub SBOM attestations. Consumers can inspect them with
any SPDX-compatible tool.
