# Online provenance verification

This page documents the built-in online verifier used by `capsulad` to check build provenance
against evidence published by this repository's GitHub release workflows. It covers the service
layout, its HTTP protocol, how an administrator uses a verification result, and how anyone can
audit the result independently.

The verifier answers one question: **does a published GitHub build attestation bind this exact
SHA-256 digest to the expected repository and workflow?** It does not scan code, sandbox an app,
or decide whether an app may run. Verification is evidence, not a trust gate.

## What the verifier does and does not prove

A `verified` result means the service found a signed attestation that binds the submitted digest
to the expected GitHub repository and, when declared, workflow identity under its Sigstore trust
policy. It does not mean GitHub independently checked that the workflow actually built those
bytes.

The GitHub-authenticated identity comes from the signing certificate's OIDC-derived fields;
trusted timestamp and transparency-log material authenticate signing time where applicable. The
SLSA predicate is signed build output whose fields are controlled by the build workflow: the
verifier cross-checks them against certificate extensions where GitHub supplies one, but runner
environment and subject names have no independent certificate claim. Do not read every printed
predicate field as a separate GitHub assertion.

It does **not** prove that:

- the build inputs are honest, or that the workflow itself is free of malicious steps;
- a package or binary behaves safely at runtime; a verified app is still trusted code;
- the device actually received or executed the bytes the attestation covers;
- the verifier host ran the code, or that it cannot selectively withhold a valid result.

First-party app archives and third-party native binaries are covered differently. Built-in
applications are not installed packages and report a separate `PROVENANCE_BUILT_IN` status instead
of an online check:

| Kind | What the digest covers | Evidence source |
|---|---|---|
| `first_party_app` | The canonical `.tar.gz` package archive published in the official app channel. | Build attestations published by this repository's app release workflow. |
| `first_party_core` | The exact `capsulad` core executable. Supported by the verifier protocol but no longer requested by the daemon. | Build attestations published by this repository's core release workflow. |
| `github_attestation` | A native executable declared by a third-party package. | The Sigstore bundle attached to the request by the package. |

Official first-party packages are identified by the canonical archive hash, not by a filename,
version string or download URL. The subject name is also fixed by kind: `<libc>__<id>-<version>.tar.gz`
for an app archive and `capsulad` for the core executable. A matching digest published under a
different subject name is not accepted. A rebuilt or repacked archive has a different digest and
is not covered. The core release workflow attests core binaries from the release that introduced
this check; older releases may have no matching evidence and are reported as lacking evidence
rather than as verified.

Script packages (`quickjs`, `micropython`) cannot declare evidence, but a released first-party
script archive is still checked by its canonical digest. A third-party package supplies only the
declared native executable's digest and its bundle; the device never uploads the package archive,
the executable bytes, or any other package content for `github_attestation`.

## Service layout and local setup

The verifier is a small isolated Node.js 22 service in `provenance/`, outside the Go module and
the release path. It requires Node 22.22.2 or newer and has its own `package-lock.json`; install
and test it with:

```sh
cd provenance
npm ci
npm test
```

The deployable handler is `provenance/verify.mjs`, served behind Vercel by
`provenance/deploy/runtime/server.mjs`. The deployment build assembles those files, their
production dependencies and the generated claim into a Vercel Build Output, then archives the
result as `deployment.tar`. An optional `PROVENANCE_GITHUB_TOKEN` raises the GitHub API rate limit
for first-party lookups; it is used only for upstream requests and is never returned to a client.
The daemon retains a durable result bound to the exact installed package, outside its package
tree. Retention and logging on the remote verifier host are properties of that deployment and are
not promised here.

Production runs as a Vercel project built from the `provenance` directory. Setup lives in the
repository, not in a local `.vercel` directory:

- `.github/workflows/provenance-ci.yml` installs the locked verifier dependencies, runs
  `npm test`, runs the deployment-tooling tests, checks action/toolchain pins, builds the prebuilt
  output twice and compares the archives, and runs the packaged handler smoke.
- `.github/workflows/provenance-deploy.yml` runs only for the default branch of a non-fork
  repository, on pushes touching `provenance/**` or the provenance workflows, and by manual
  dispatch. It calls the CI workflow, builds once, attests `deployment.tar`, then deploys that
  downloaded artifact without rebuilding on Vercel. It creates no GitHub release or tag; the
  deployment evidence is uploaded as a workflow artifact.
- Repository variables: `PROVENANCE_PRODUCTION_URL` (an HTTPS origin without a path),
  `VERCEL_ORG_ID`, `VERCEL_PROJECT_ID`; `VERCEL_SCOPE` is optional. The `provenance-production`
  environment supplies the `VERCEL_TOKEN` secret.
- In Vercel, add `PROVENANCE_RESPONSE_SIGNING_KEY` as a **sensitive Production runtime**
  environment variable. Its value is standard Base64 of the P-384 private key in PKCS#8 DER
  format. It must match [`response-signing.pub.pem`](../internal/provenance/response-signing.pub.pem).
  Keep the private key in secure storage and Vercel only; do not put it in GitHub Actions
  secrets, the repository, the build environment, logs, or deployment evidence. Set it before
  deploying: a missing, invalid, or mismatched key fails the deployment smoke check.
- Vercel deployment protection must allow anonymous access to both the generated immutable
  deployment URLs and the production alias. Turn project-level protection (Vercel Authentication,
  password and trusted-IP gating) off for this project; the smoke tests and public audit call
  `/api/v1/deployment` and `/api/v1/verify` without a login.

The deploy job verifies the downloaded archive's own GitHub attestation before using it, with
`--repo`, `--signer-workflow m4l3vich/capsulad/.github/workflows/provenance-deploy.yml`,
`--source-digest` and `--deny-self-hosted-runners`. It then runs the pinned Vercel CLI as
`vercel deploy --prebuilt --prod --skip-domain`, smokes the immutable candidate URL, promotes it,
waits for the production alias to serve the expected commit, code digest, exact claim digest and
candidate deployment identity, and smokes the production URL. A failed pre-promotion smoke removes
the candidate; an ambiguous promotion timeout leaves it intact for manual verification; a failed
post-promotion smoke rolls the alias back. `evidence.mjs` builds
`receipt.json` from the observed pre- and post-promotion responses; the deploy job uploads the
evidence directory and `deployment-record.json` as the `provenance-evidence` workflow artifact.
The deployment workflow creates no GitHub release or tag, so the receipt is not published or
attested. The intended public host is
`https://capsulad-provenance.vercel.app`; this repository does not claim a live production
deployment unless the verification record says one was observed.

## Protocol

All endpoints accept and return JSON with `Content-Type: application/json`. Request bodies are
bounded; a body that is too large, not JSON, or contains unknown or invalid fields is rejected
before any upstream lookup.

The service signs the exact UTF-8 bytes of its JSON responses with ECDSA P-384 and SHA-384.
`X-Capsulad-Provenance-Signature` carries the ASN.1 DER signature encoded as unpadded
Base64url. Verify those bytes directly rather than reformatting the JSON. This authenticates
the response as coming from the signing-key holder; it does not prove which code it ran.

### `POST /api/v1/verify`

For a fresh, replay-resistant result, send `X-Capsulad-Provenance-Nonce` with 32 random bytes
encoded as unpadded Base64url. The verifier echoes a valid nonce as `nonce` in the signed JSON,
including on verifier errors. Public callers may omit this header, in which case `nonce` is
absent. To verify freshness, check the signature against the pinned public key and compare the
returned nonce to the one sent before trusting the result.

Request:

```json
{
  "kind": "first_party_app",
  "sha256": "b86a59f42d10d6fdb7d744e30ebc08e68259b61b5aa62bf716bc183eef1e390a"
}
```

A third-party check attaches its bundle; `workflow` is optional:

```json
{
  "kind": "github_attestation",
  "sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "repository": "owner/repo",
  "workflow": ".github/workflows/release.yml",
  "bundle": "<JSON or JSONL Sigstore bundle>"
}
```

| Field | Required | Constraint |
|---|---|---|
| `kind` | yes | `first_party_app`, `first_party_core` or `github_attestation`. |
| `sha256` | yes | Exactly 64 lowercase hexadecimal characters; no `sha256:` prefix. |
| `repository` | required for `github_attestation` | `owner/repo`. Rejected for `first_party_*`, which use the official repository. |
| `workflow` | optional for `github_attestation` | Exact workflow declaration: `.github/workflows/<name>.yml`, optionally suffixed `@refs/heads/<branch>` or `@refs/tags/<tag>`. |
| `bundle` | required for `github_attestation` | A Sigstore bundle as a JSON document or JSONL string. Never a binary or a URL. |

`first_party_app` and `first_party_core` accept only `kind` and `sha256`. Any other field is a
validation error. The service looks up attestations published by the official repository; the
caller cannot point a first-party check at another repository, and the workflow is fixed by the
kind (`release-apps.yml` for an archive, `release-core.yml` for the core executable).
`github_attestation` requires `repository` and an attached `bundle`, and is the only kind that can
verify a third-party build. The service never fetches a bundle from a caller-supplied URL and
never receives package or executable bytes.

Workflow matching is exact: workflow paths and Git refs are case-sensitive, while `owner/repo` is
case-insensitive. A `github_attestation` request may name the caller/source workflow path, with an
optional `@refs/heads/<branch>` or `@refs/tags/<tag>` binding. A third-party build may use a
reusable workflow in another repository: the certificate's signer identity can then be external,
while the verifier separately binds the signed caller repository and commit and honors the
optional caller-workflow declaration. First-party kinds reject an external signer and pin the
official repository and owner IDs, workflow path and release-tag pattern. First-party subjects
must fall under the expected archive or core subject class; for a third-party attestation the
attached file name is informational and the submitted digest is what binds.

Verification has two trusted-root paths. Public-repository evidence uses the Sigstore public-good
root and must carry a transparency-log entry and certificate-transparency proof. Private-repository
evidence uses a pinned GitHub TUF bootstrap to `https://tuf-repo.github.com`, requires an RFC 3161
timestamp, and rejects a transparency-log entry that belongs to the public instance. The instance
is selected from the signing certificate's issuer and source visibility, never from a caller
field. For private evidence, the service uses no GitHub credentials and does not read a private
repository: it verifies the attached bundle and its signed identities only.

Illustrative response (the commit and timestamp are examples, not an observed verifier result):

```json
{
  "status": "verified",
  "sha256": "b86a59f42d10d6fdb7d744e30ebc08e68259b61b5aa62bf716bc183eef1e390a",
  "detail": "attestation matches the submitted digest, repository and workflow",
  "repository": "m4l3vich/capsulad",
  "repository_id": "1454367395",
  "workflow": ".github/workflows/release-apps.yml",
  "workflow_ref": "refs/tags/apps-0.1.0",
  "commit_sha": "0123456789abcdef0123456789abcdef01234567",
  "verified_at_unix_ms": 1790000000000,
  "trusted_root_current": true
}
```

| Field | Presence | Meaning |
|---|---|---|
| `status` | always | `verified`, `not_found`, `verification_failed` or `unavailable`. |
| `sha256` | always | The normalized submitted digest. |
| `detail` | always | Short operator-readable explanation, at most 300 characters; a longer internal message is replaced with a generic reason. |
| `repository`, `repository_id` | when known | Verified caller/source repository identity; `repository_id` is the immutable numeric ID. A reusable signer can belong to a different repository. |
| `workflow` | when known | Caller/source workflow path recorded in the attestation, not necessarily the reusable signer path. |
| `workflow_ref` | when known | Actual verified Git ref alone, for example `refs/tags/apps-0.1.0`. The daemon renders `workflow@workflow_ref` into the existing `verified_workflow` field. |
| `commit_sha` | when known | Commit the attested build ran from. |
| `verified_at_unix_ms` | when known | Verification timestamp in Unix milliseconds, for display only. |
| `trusted_root_current` | when known | Whether the Sigstore trusted root used for the check was current. |

Status meanings:

- `verified` — a matching attestation was found and validated. Identity fields are trustworthy
  only as far as the trusted root and GitHub's signing infrastructure are.
- `not_found` — no attestation for that digest (or, for a first-party kind, none published by the
  official repository) was found. For first-party artifacts this is the expected result for older
  builds that predate attestation.
- `verification_failed` — an attestation was found but did not validate: digest mismatch,
  untrusted or expired signing material, wrong repository or wrong workflow.
- `unavailable` — the upstream GitHub or Sigstore lookup could not be completed. This is not
  evidence about the artifact.

HTTP status codes separate transport and validation outcomes from verification outcomes:

| HTTP | When |
|---|---|
| `400` | Malformed JSON, a missing or invalid field, an unsupported `kind`, a malformed digest, a forbidden field combination, or a body above the 1 MiB request limit. |
| `503` | Upstream GitHub or Sigstore lookup is unavailable, a bundle uses an untrusted Sigstore instance, or an internal check fails; the body carries `status: "unavailable"`. |
| `200` | Every completed verification, including `not_found` and `verification_failed`. |

A `not_found` or `verification_failed` result is a completed answer, not a server error. Clients
must not treat a `503` as a negative provenance verdict. A `400` body carries
`status: "invalid_request"` instead of one of the four verification statuses. Unknown paths return
`404` and unsupported methods return `405`; neither is evidence about an artifact.

### `GET /api/v1/deployment`

Returns the deployment evidence record (schema 1) for the verifier itself. It is JSON with:

| Object | Contents |
|---|---|
| `service`, `canonical_url` | Service name and the canonical public origin. |
| `api` | The `verify` and `deployment` endpoint URLs. |
| `source` | Repository, immutable `repository_id`, commit SHA and ref, commit time, workflow path, workflow run ID/attempt/URL and source URL. |
| `build` | `code_sha256` for the deployed Build Output code, `claim_sha256`, evidence tag name (an identifier only; no release is created) and toolchain versions. |
| `evidence` | Evidence URLs, digest scope, and `verification` hints including `archive_command` and `receipt_command`. The URLs are derived identifiers and are not published by this workflow. Treat these as untrusted host-provided hints; construct your audit command from the trusted repository and signer workflow. |
| `deployment` | Vercel deployment ID and URL when the platform provides them, environment and region, and the host and URL observed on the request. |
| `runtime` | `platform`, function runtime and build toolchain. |
| `environment` | Required and optional runtime environment variable names and their stated effects; no secret values. |
| `trust` | What the record attests and explicitly does not attest; `runtime_attestation` is `false`. |

`code_sha256` covers `.vercel/output/config.json` and `.vercel/output/functions`, excluding
`deployment-claim.json`; the full `deployment.tar` digest is in the receipt, which is not
published by the deployment workflow. The evidence URLs therefore name locations that do not
exist; the durable evidence is the archive attestation in the repository attestation store. The
deployment ID and URL come from Vercel's system environment; the observed host is what the request
actually reached and is not proof that it is the canonical host.

The record does not prove that Vercel executed those exact bytes for every request, that TLS or
the CDN behaved honestly, or that the verifier has no selective behavior. It is deployment
evidence, not remote-execution proof.

## Using the verifier from `capsulad`

Verification is built in and always uses the fixed HTTPS origin
`https://capsulad-provenance.vercel.app`. There is no flag, environment variable or data-directory
file that changes or disables it: the origin is compiled into the daemon and the CLI, and a
stopped-daemon CLI install or deployment uses the same origin without extra configuration.

Every `capsulad` check requires a valid signature from the public key pinned in the binary
and a matching per-request nonce. A missing, invalid, or replayed signature is treated as verifier
unavailability, never as a verdict. The fixed origin selects where requests go; it does not select
or override the trusted key. The client constructor still accepts plain HTTP only for a loopback
test verifier; the production origin is never plain HTTP.

Provenance is checked once, while a package is staged for installation, and the verdict is
persisted with the installed identity. There is no manual verification action: App Details,
`TOPIC_APPLICATION` snapshots and their watcher rebuilds read the persisted install record only
and never contact the verifier. The framework `GetBinaryProvenance` RPC is a read-only accessor
with no refresh control, and `capsulad-cli` exposes no provenance command. A package that has no
record (for example, one installed by copying files into the apps directory outside the daemon)
reads as unverified; reinstall it through the normal install path to record evidence. App launch
and other lifecycle actions never wait for the public verifier; the bounded install-time check
described below is the only online check.

The install-time mapping from the verifier response is:

| Verifier result | Reported status |
|---|---|
| `verified` | `PROVENANCE_VERIFIED` |
| `not_found` | `PROVENANCE_NOT_PROVIDED` |
| `verification_failed` | `PROVENANCE_VERIFICATION_FAILED` |
| `unavailable`, timeout, invalid response | `PROVENANCE_UNVERIFIED` |
| verifier unavailable in this build | `PROVENANCE_UNVERIFIED` |
| declared third-party subject or bundle unreadable | `PROVENANCE_VERIFICATION_FAILED` |
| compiled-in application | `PROVENANCE_BUILT_IN` |

A native package that declares evidence commits to it: if its declared bundle is missing,
unreadable or not Sigstore-shaped, or its `subject` is not the native entrypoint the launcher
executes, the result is verification failed rather than unverified. A package without a
declaration is still checked as an official first-party archive, so an unofficial package reports
not provided. `PROVENANCE_UNSUPPORTED_RUNTIME` remains reserved for a runtime to which no evidence
rule applies; the current first-party archive check covers released script packages too.

Built-in Clock and Ring are compiled into `capsulad`. They have no package install record and
report `PROVENANCE_BUILT_IN`, identifying them as covered by the running core binary rather than
by per-app evidence. No verifier lookup is made for them, and the built-ins still run.

For a third-party native app, the daemon reads the executable only to compute its SHA-256 locally.
It sends the digest, the declared repository and workflow, and the bundle text declared in
`[github_attestation]`. It never sends the executable itself. `PROVENANCE_NOT_PROVIDED` and
`PROVENANCE_VERIFICATION_FAILED` change the reported status and detail only. A `verified` result
is evidence an administrator may use; an unverified or failed result is not a warning that the app
is malicious, and a verified result is not a statement that it is safe.

The Web UI shows the same status in app details. It does not automatically uninstall, disable or
refuse to launch an app based on provenance.

## Installation checks and confirmation

When a verifier is available, the daemon makes one provenance check during
`ApplicationService.InstallApplication`, while the package is still in its staging tree and before
the atomic swap. The staged tree has already been unpacked and validated; the daemon computes the
same canonical artifact identity that a later app-details check uses and performs one bounded
check against the built-in verifier. It sends only the digest and, for a native package with a
declaration, the declared repository, workflow and bundle; package and executable bytes are never
uploaded. The check does not modify the staged tree, the manifest, the previous installation or app
settings. A verifier timeout or outage yields unverified, not a negative verdict. Cancellation
before commit leaves the installed package unchanged. Provenance is not a launch or safety gate.
Installation remains an integrity and format gate; evidence itself never decides installation,
though a native artifact without readable evidence requires explicit operator consent. If no
verifier client is available in this build, no install-time network request is made; the local
evidence decision still runs and can require confirmation.

A native package with a readable `[github_attestation]` declaration is checked against the bundle
it ships. A package without one is checked as an official first-party archive by its canonical
digest. A script package cannot attach evidence but is still checked as an official first-party
archive. Built-in Clock and Ring are not installed and are not part of this check.

### Durable per-install evidence

After a successful swap, the install records the outcome outside the package tree under
`<data-dir>/security/provenance-installs/<app-id>.json`, one owner-managed JSON file per app
(directory mode `0700`, file mode `0600`), written atomically so the daemon, a stopped-daemon CLI
install and a deployment can share it safely. It contains the artifact digest, outcome,
evidence kind and available verified identity metadata; it does not contain the bundle, verifier
origin, credentials or package paths. A receipt write failure does not undo the installed package:
the install remains valid, and after restart the missing receipt is shown as unverified. After
restart the app ID, version and canonical digest are checked locally in the background against the
installed tree before display; startup does not contact the verifier.
Stored verified evidence is bound to the verifier origin and the pinned response signing policy.
Changing that origin or signing key, or upgrading from unsigned receipts, downgrades the saved
verdict to unverified. Reinstalling the package records a fresh outcome.
Deploy the signed API before rolling out clients that require it. A signing-key rotation must
be coordinated with a client release that pins the replacement key.
The record survives a daemon restart and a device reboot and is never reused for different bytes:

- replacing an app, including reinstalling the same ID and version with different bytes,
  invalidates the previous record;
- uninstalling removes it with the app.

App-details snapshots and watcher rebuilds read the record for the currently installed identity
and never contact the verifier. Evidence cannot move to a package that was installed later under
the same ID. The record is evidence, not permission: it never changes launch, sandboxing, routing
or service access, and a missing or failed record never disables or removes an app.

### Unattested native confirmation

The daemon requires an explicit confirmation before committing a native executable package when
the exact staged artifact has no actually readable attached `[github_attestation]` bundle and no
successful externally verified official evidence. The warning is:

> This application is a binary executable without GitHub build attestations. Its source code and
> build process cannot be independently verified, which may pose a risk to your privacy.
>
> Are you sure you want to install {application_name}?

`{application_name}` is the manifest display name. The decision is bound to the exact staged
artifact, not to the archive name, URL or version string. A script package never receives this
warning merely because it has no provenance. A package that attaches evidence does not take the
missing-evidence path; its attached evidence is evaluated instead. Only a bounded, successfully
read Sigstore-shaped bundle counts as attached. The in-toto statement must identify its
schema with `_type`, not `type`. A declaration alone or a missing or malformed bundle does
not suppress the warning. An attached bundle that does not verify is recorded as
verification failed; it does not itself block installation and does not trigger the
missing-evidence warning. When the verifier is unreachable, no external official evidence can be
obtained.

The confirmation is explicit in both operator interfaces. The Web UI and CLI show the warning and
a safe default; nothing is installed until the operator confirms, and a dismissed dialog, a
declined prompt, end of input or a non-interactive caller without the explicit override installs
nothing. The confirmation covers one exact staged artifact: if the retry supplies different bytes,
the previous confirmation is rejected and nothing is installed; start a new attempt.

### Wire contract

`InstallApplicationOpen` has an optional `confirmed_unattested_sha256` field (field number 2,
exactly 64 lowercase hexadecimal characters when set). It carries the digest from the challenge
on the preceding attempt. An empty field means no acknowledgement. The daemon compares it with
the canonical digest of the package currently staged for the retry; a mismatch is rejected even
if the new package carries evidence. Submit a new attempt and review any new challenge.

When confirmation is required and the acknowledgement is absent, the RPC ends before the swap with
gRPC `FAILED_PRECONDITION` and a `google.rpc.ErrorInfo` detail:

| ErrorInfo field | Value |
|---|---|
| `reason` | `NATIVE_PROVENANCE_CONFIRMATION_REQUIRED` |
| `domain` | `capsulad.framework.v1` |
| `metadata["app_name"]` | Manifest display name. |
| `metadata["artifact_sha256"]` | Lowercase canonical digest of the staged artifact. |

The Web backend maps that detail to HTTP `409 Conflict` with a JSON body containing the stable
code and the same facts:

```json
{
  "error": "This native application has no GitHub attestation information. Its origin is not verified; it may access private data. Confirm before installing.",
  "code": "native_provenance_confirmation_required",
  "app_name": "Example Player",
  "artifact_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
```

`code`, `app_name` and `artifact_sha256` are the stable fields. The `error` sentence is
operator-facing text and may change; clients should key on `code`.

A non-empty acknowledgement that does not match the staged digest is rejected with an ordinary
`FAILED_PRECONDITION` (no provenance `ErrorInfo`), because the bytes reviewed are no longer the
bytes being installed. The Web backend maps that to a plain conflict without the stable consent
code. Start a new install attempt to evaluate the new bytes.

This code is distinct from the existing catalog-offer and concurrent-install conflicts. Retrying
a browser upload sends the acknowledged digest in the
`X-Capsulad-Confirmed-Unattested-Sha256` request header. Retrying a URL or catalog install sends
`confirmed_unattested_sha256` in the JSON request body. Both carry the exact `artifact_sha256`
from the same `409`; a body or header for a different artifact is not a confirmation. A browser
upload retries the same selected file. A URL or catalog install fetches again; if the origin now
serves different bytes, the staged digest differs and the daemon rejects the acknowledgement.

The MCP tools `install_app` and `begin_upload` (`kind=app`) accept the same value as
`confirmed_unattested_sha256`. A refusal is a failed tool call with `confirmation_required`, the
same stable code, `app_name` and `artifact_sha256`; a staged upload that reached the refusal cannot
be reused, so the caller starts a new upload and streams the package again.

The CLI prompts only on an interactive terminal and accepts only an explicit affirmative answer
(`y` or `yes`, case-insensitive); the default and end of input decline. Piped input is not a
terminal and is not treated as consent. Its non-interactive override is
`capsulad-cli app install PATH -allow-unattested`. An automated caller that cannot prompt must
choose the override deliberately; without it, no TTY means the install is declined with a hint
that names the override. An automated release installer that installs a SHA-pinned first-party
artifact checks that digest through its existing release manifest and does not prompt; this is
integrity checking, not an attestation. A direct offline or administrator-supplied package install
uses the same interactive rule, rechecks the same archive after confirmation, and records the same
durable outcome for the next daemon start.

A verifier timeout or outage yields unverified, not a negative verdict. Cancelling an
install before commit leaves the previous installation untouched. Only the missing-evidence
condition above requires confirmation.

Remote evidence is limited. A successful attestation binds
a digest to a GitHub build identity; it does not audit the source for safety, prove the build
workflow is honest, or say what the program does when launched. The install-time record is
evidence about the artifact that was installed, not a runtime proof or a sandbox decision.

## Independent audit

Anyone can reproduce the first-party check without the verifier:

```sh
# The release asset digest must equal the digest under test.
sha256sum gnu__org.capsulad.airplay-0.1.0.tar.gz

# Verify with GitHub's own CLI, pinning the official signer workflow and
# GitHub-hosted runners the service requires for first-party evidence.
gh attestation verify gnu__org.capsulad.airplay-0.1.0.tar.gz \
  --repo m4l3vich/capsulad \
  --signer-workflow m4l3vich/capsulad/.github/workflows/release-apps.yml \
  --deny-self-hosted-runners
```

`gh attestation verify` validates the bundle against Sigstore and reports the repository,
workflow, ref and commit it trusts. A bare `--repo` is not equivalent: it accepts another workflow
in the same repository, while the verifier restricts first-party archives to
`release-apps.yml`. Core evidence is restricted to `release-core.yml`.

For third-party evidence, independently establish the expected **signer** workflow before
verifying the attached bundle. For a reusable workflow, the signer can be in a different
repository from the declared caller workflow, so do not substitute the caller path for it:

```sh
gh attestation verify path/to/native-binary --bundle provenance/build-bundle.jsonl \
  --repo owner/repo --signer-workflow "$TRUSTED_SIGNER_WORKFLOW"
# Add --deny-self-hosted-runners if the package's policy requires it.
```

Separately inspect the verified certificate and signed statement for the expected caller/source
repository, commit, and any declared caller workflow and ref. The command alone is not a complete
reproduction of the service's caller-identity policy.

The same check through the service (use a local or self-hosted deployment if the canonical host
is not live; `/api/v1/deployment` is what ties a response to a specific deployed artifact):

```sh
curl -sS https://capsulad-provenance.vercel.app/api/v1/verify \
  -H 'Content-Type: application/json' \
  --data '{"kind":"first_party_app","sha256":"b86a59f42d10d6fdb7d744e30ebc08e68259b61b5aa62bf716bc183eef1e390a"}'
```

For a GitHub attestation, pass the bundle as JSON text rather than as a file path:

```sh
jq -n --rawfile bundle provenance/build-bundle.jsonl \
  --arg digest "$(sha256sum bin/myapp | cut -d' ' -f1)" \
  '{kind:"github_attestation",sha256:$digest,repository:"owner/repo",
    workflow:".github/workflows/release.yml",bundle:$bundle}' |
  curl -sS https://capsulad-provenance.vercel.app/api/v1/verify \
    -H 'Content-Type: application/json' --data-binary @-
```

Compare the service's `repository`, `repository_id`, `workflow` and `commit_sha` with the output of
`gh attestation verify`. Agreement is meaningful only when both use a current trusted root. If the
service reports `unavailable`, audit with `gh attestation verify` directly rather than treating the
service result as negative evidence.

## Deployment evidence

The verifier is deployed from GitHub Actions with the same prebuilt-artifact discipline as the
core release:

1. CI installs from `provenance/package-lock.json`, runs the verifier and deployment-tooling tests,
   checks toolchain/action pins, and rebuilds the prebuilt output to compare archives.
2. The build job generates the claim, creates the Vercel Build Output and `deployment.tar`, verifies
   the archive/code digests, and attests `deployment.tar`. A separate local-smoke job verifies and
   extracts the downloaded `deployment.tar`, then runs the packaged handler against a positive
   fixture before deployment can proceed.
3. The deploy job downloads that artifact and verifies its attestation with the pinned signer
   workflow, source commit and GitHub-hosted-runner restriction before deploying the extracted
   Build Output with the pinned Vercel CLI. It smokes the immutable candidate URL, promotes it,
   waits for the production alias to serve the expected commit, code digest, exact claim digest and
   candidate deployment identity, smokes production, and rolls back on failure.
4. `evidence.mjs` writes `receipt.json` from the observed pre- and post-promotion responses; the
   deploy job uploads it with `deployment.tar`, `deployment-claim.json`, `SHA256SUMS`,
   `receipt.sha256` and `release.md` as the short-lived `provenance-evidence` workflow artifact.
   This workflow creates no GitHub release or tag. `/api/v1/deployment` exposes the deployment
   metadata and `/provenance/deployment-claim.json` exposes the embedded static claim; `/` is not
   served.
   The endpoint's `evidence.verification` commands are only hints; construct the receipt command
   from the trusted repository and signer workflow as shown below.

The full `deployment.tar` digest is covered by the attestation stored in the repository's
attestation store; `code_sha256` narrows that to the Build Output that serves requests. The
`provenance-evidence` artifact, including `receipt.json`, is retained for seven days and is not
published or attested, so the recorded pre- and post-promotion observations are not durable. The
archive attestation and a reproducible rebuild are the durable audit chain. It is not a claim
that the verifier ran remotely in any particular environment, nor a claim that the public host
was reachable at any past time. The
[verification record](VERIFICATION.md#online-provenance-verifier) states exactly what was observed.

To audit a deployment without a published release, choose the target commit, fetch the claim the
deployment serves, and pin the known signer workflow. A successful attestation check below binds
the rebuilt archive—and therefore the claim it contains—to that commit:

```sh
# COMMIT is the target commit of the deployment being audited.
COMMIT=<commit-sha>
curl -fsSL https://capsulad-provenance.vercel.app/provenance/deployment-claim.json \
  -o deployment-claim.json
```

Rebuild the archive independently on Linux x64 with the exact Node version recorded in the claim;
confirm that version is the one pinned by the checked-in signer workflow at `$COMMIT`. Check out
that commit in a clean directory and run the builder with the absolute claim path:

```sh
# $COMMIT is the target commit bound by the attestation below.
CLAIM="$PWD/deployment-claim.json"
SOURCE=/tmp/capsulad-provenance-source
rm -rf "$SOURCE"
git clone --filter=blob:none https://github.com/m4l3vich/capsulad "$SOURCE"
git -C "$SOURCE" fetch --depth=1 origin "$COMMIT"
git -C "$SOURCE" checkout --detach FETCH_HEAD
test "$(git -C "$SOURCE" rev-parse HEAD)" = "$COMMIT"

NODE_VERSION=$(jq -r .toolchain.node "$CLAIM")
WORKFLOW_NODE=$(sed -n 's/.*node-version: "\([0-9.]*\)".*/\1/p' \
  "$SOURCE/.github/workflows/provenance-deploy.yml" | head -1)
test "$(uname -s)-$(uname -m)" = "Linux-x86_64"
test "$(node --version)" = "v$NODE_VERSION"
test "$NODE_VERSION" = "$WORKFLOW_NODE"

cd "$SOURCE"
node provenance/deploy/build.mjs \
  --claim "$CLAIM" \
  --out /tmp/capsulad-provenance-rebuild

gh attestation verify /tmp/capsulad-provenance-rebuild/deployment.tar \
  --repo m4l3vich/capsulad \
  --signer-workflow m4l3vich/capsulad/.github/workflows/provenance-deploy.yml \
  --source-digest "$COMMIT" \
  --deny-self-hosted-runners
```

`build.mjs` accepts the final validated claim and overwrites its `code_sha256` with the digest
computed from the rebuilt Build Output. A successful attestation check means the rebuilt archive
is byte-identical to the attested CI subject; because the archive contains the claim, it also
authenticates the claim bytes. Then compare the rebuilt code digest with the live deployment
metadata (the response is signed by the deployment key):

```sh
test "$(jq -r .code_sha256 /tmp/capsulad-provenance-rebuild/build-summary.json)" \
  = "$(curl -fsSL https://capsulad-provenance.vercel.app/api/v1/deployment \
       | jq -r .build.code_sha256)"
```

`build.claim_sha256` in the same response must equal the SHA-256 of the claim file, and
`source.commit_sha` must equal `$COMMIT`. Without the published receipt, the pre- and
post-promotion observations cannot be audited after the workflow artifact expires; the archive
attestation and the code digest comparison remain.

Do not accept a different repository workflow merely because it signed some archive, and do not
execute the endpoint's suggested commands or other host-supplied shell text. The attestation's
signer workflow and commit are GitHub-authenticated through the certificate; the observed-response
fields are the deployment's own record.

## Limits and privacy

- A bundle can contain build metadata, repository paths and other identifiers. The verifier
  validates and bounds a bundle as untrusted input; it does not redact arbitrary fields inside a
  bundle, but it returns only the short `detail` and verified identity fields, never the bundle
  contents. Do not submit confidential build material.
- Input size and parsing limits are safety measures. They do not decide trust; trust comes only
  from a validated attestation. The daemon accepts at most 768 KiB of raw bundle, hashes at most
  256 MiB of executable and bounds one internal hash-plus-HTTP check at 12 s, with two checks
  globally and one in flight per app. Both the daemon and the public handler cap each POST body at
  1 MiB, and the daemon caps its response read at 256 KiB. The install-time check is bounded by
  its install call and the verifier client's request timeout. A caller that goes away ends the
  check without a verdict; if the internal budget expires while the caller is still there, the
  result is `PROVENANCE_UNVERIFIED`, never a negative verdict. Snapshots return the persisted
  result and never retry it; reinstalling the package is the only way to produce a new outcome.
- GitHub and Sigstore availability, rate limits and trusted-root rotation can make a check
  `unavailable`. The device treats that as unverified, never as verified and never as a hard
  failure.
- The service can be unreachable. `capsulad` operates offline; a check that cannot reach the
  fixed verifier reports `PROVENANCE_UNVERIFIED` and never blocks launch or service access.
- The verifier holds no app permissions and cannot grant any. Verification does not change
  sandboxing, routing or service access.
