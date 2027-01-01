# Packaging and deployment

An application package is built and assembled **on the build host**. The device never compiles
and never packages: it receives `.tar.gz` artifacts, installs them into its data directory and
starts the daemon. This page covers the artifact format, the host tooling, install and update
semantics, the deployment bundle that moves a complete stack onto a device, and the simulator
loop.

What runs where:

| Stage | Machine | Tool |
|---|---|---|
| Compile a native binary | build host | Go/Rust/C toolchain for the target ABI |
| Assemble and package a directory | build host | `capsulad-cli app package` |
| Include packages in a bundle | build host | `capsulad-cli deploy` input, `make deploy-bundle` |
| Install a package | device or simulator | `capsulad-cli app install` |
| Launch, supervise, restart | device or simulator | `capsulad` |

The Web UI's **Install an app** dialog also lists compatible official GitHub
releases. It checks the selected version and verifies the downloaded archive
before installation. Stop a running app first (and deselect a borrowed provider
if needed); updates preserve app settings and do not start the app automatically.
Uploaded archives and administrator-supplied URLs remain independent options.

## Artifact format

A package is a gzip-compressed POSIX (PAX) tar whose root contains `manifest.toml`. Entries are
relative, slash-separated paths. Directories and regular files only.

| Property | Value |
|---|---|
| Name | `<id>-<version>.tar.gz` by default |
| Root entry | `manifest.toml` (required) |
| Modes | `0755` when any execute bit was set on the source file, otherwise `0444` |
| Timestamps and ownership | zeroed; `uid`/`gid` 0, no user/group names |
| Per-file limit | 48 MiB |
| Unpacked package limit | 64 MiB |
| Entry count limit | 4096 |
| Installed location | `<data-dir>/apps/<app-id>` |
| App view | `/app`, read-only |

Rejected while packaging and again while extracting:

- an absolute path, or a path that escapes the package root through `..`;
- symlinks, hardlinks, devices and FIFOs;
- duplicate paths;
- a missing root `manifest.toml`;
- a file above 48 MiB, a package above 64 MiB unpacked, or more than 4096 entries.

The writer sorts entries, zeroes metadata and applies the mode policy, so the same source tree
always produces byte-identical output. Every regular file below the directory is included,
including dotfiles: keep `.git`, editor state and scratch build trees out of the package
directory. The executable bit is the only mode bit the launcher reads; the package tree is
immutable once installed.

A package may include one optional root `README.md`. That file is the operator-facing user
guide shown in the authenticated Web UI application detail; it is not the per-interface `docs`
Markdown declared in the manifest. Keep it a regular, bounded (64 KiB) UTF-8 Markdown file and
include it in the staged package directory. It may be absent: archives without a guide remain
installable and are shown as having no guide. See
[manifest.md](manifest.md#user-guide-readmemd) for the rendering and safety rules.

Packaging validates the manifest before writing. A manifest error therefore fails the package
step with the same message an install would produce; see [manifest.md](manifest.md).

## Packaging on the build host

```sh
capsulad-cli app package DIR [-out FILE]
```

`DIR` must contain `manifest.toml` at its root. Without `-out`, the artifact is written to the
current directory as `<id>-<version>.tar.gz`. The command prints `wrote <file> (<id> <version>)`.

```sh
capsulad-cli app package ./my-app -out build/apps/my-app.tar.gz
```

### Repository build targets

| Command | Result |
|---|---|
| `make dumbassistant` | Builds the first-party assistant for the selected `GOOS`/`GOARCH`, stages `build/apps/org.capsulad.dumbassistant/` and runs `app package` there, producing `build/apps/org.capsulad.dumbassistant-<version>.tar.gz`. |
| `make deploy-bundle` | Assembles `build/deploy-bundle/` and `build/deploy-bundle.tar.gz` from already-built artifacts. It builds or reuses the daemon, the CLI and the native runtime, but never packages an app. |
| `BUNDLE_CLI=0 make deploy-bundle` | Writes the same bundle without `capsulad-cli`: the CLI is not built and not copied. A separately installed `<data-dir>/capsulad-cli` is left untouched. |
| `MIGRATIONS_DIR=DIR make deploy-bundle` | Stages ordered POSIX-shell migrations from `DIR` (default `deploy/migrations`) into `migration/` plus a `v1.1.0`-compatible `migration/migrate.sh` dispatcher. Set `MIGRATIONS_DIR=` to omit migrations. |

`BUNDLE_CLI` accepts only `0` and `1`; the default is `1` and any other value is rejected.
`make deploy-bundle` requires every app directory under `build/apps/` to have a matching
`<id>-*.tar.gz`; otherwise it fails and tells you which build target to run. The default bundle
contains `capsulad`, `capsulad-cli`, `lib/` (the native runtime plus headers), `apps/*.tar.gz`,
any migrations under `deploy/migrations/` (staged into `migration/`) and, on stock,
`boot/S99capsulad.sh` and `boot/S99sysmon.sh`; `BUNDLE_CLI=0`
writes the same layout without `capsulad-cli`, and `MIGRATIONS_DIR=` omits `migration/`. Alpine
carries `boot/capsulad` instead.

### Cross builds

Only the Go and native toolchains care about the target; the packager must run on the build
host. The Makefile therefore builds a host-executable `build/bin/capsulad-cli-host` when
`GOOS`/`GOARCH` differ from the host, and the development-app script falls back to it (or to
`CAPSULAD_CLI=/path/to/capsulad-cli`).

```sh
# Device target: aarch64; glibc 2.33 or older on RK3308, 2.28 or older on Amlogic stock.
GOOS=linux GOARCH=arm64 CC=aarch64-linux-gnu-gcc make dumbassistant

# Amlogic on Alpine (musl): same layout, different libc.
GOOS=linux GOARCH=arm64 TARGET_ABI=linux-musl CC=aarch64-linux-musl-gcc make dumbassistant

# Native runtime for the same target must be built for that ABI.
GOOS=linux GOARCH=arm64 NATIVE_TARGET=aarch64-unknown-linux-gnu make deploy-bundle
GOOS=linux GOARCH=arm64 DEPLOY_PLATFORM=mini-amlogic-alpine make deploy-bundle
```

`make deploy-bundle` derives `TARGET_ABI` from `DEPLOY_PLATFORM` (`linux-musl` for
`mini-amlogic-alpine`, `linux-gnu` otherwise) and refuses a native app archive whose manifest `abi`
does not name the bundle's libc, so a glibc package cannot ride an Alpine bundle. The refusal
applies to `entrypoint.runtime = "native"` archives: QuickJS and MicroPython packages are
libc-independent and carry no `abi`, and an archive declaring an unknown runtime is refused.

The device rejects a native entrypoint whose `architecture` is not `aarch64`/`arm64` or whose
`abi` does not contain the profile's requirement (`linux` on the stock images, `musl` on
Alpine). The simulator accepts host binaries, so a `darwin` or `x86_64` build works there and
fails on the device. Build native binaries for the target libc; a newer glibc fails at process
startup, and a glibc binary fails to load on Alpine.

## Install, update and remove

```sh
capsulad-cli -data-dir /data/capsulad app install PATH
capsulad-cli -data-dir /data/capsulad app remove ID
```

`PATH` is a `.tar.gz` or, for development convenience, an unpacked package directory. The same
two operations are available from the authenticated Web UI **Apps** page, which uploads the
archive to `POST /api/apps`, removes a package with `DELETE /api/apps/<app-id>`, installs from
an http(s) URL through `POST /api/apps/url`, and reads storage figures from
`GET /api/apps/storage` and `GET /api/apps/<app-id>/storage`.

There are two paths, chosen by whether capsulad is reachable — never by a retry:

| State | What happens |
|---|---|
| capsulad is listening on its socket | The CLI streams the package to the daemon's `ApplicationService.InstallApplication` (a directory is packaged first); the daemon validates it, refuses a running app, swaps the package atomically and reloads its registry, so the package is **active immediately**. `app remove` uses `ApplicationService.UninstallApplication` the same way. |
| capsulad is not running (socket absent or actively refusing) | The CLI installs or removes in `<data-dir>/apps` itself and prints `restart capsulad to activate the installed package`. This is the deployment and recovery path. |

If the socket answers nothing but accepts no connection proof — a timeout, a permission error or
any other transport failure — the CLI refuses rather than guessing:
`cannot tell whether capsulad is running …`. Writing the package tree of a daemon that may be
live is never attempted.

- Only one package is unpacked at a time (the data partition cannot hold two staging trees), and
  an upload that stops making progress is bounded: 60 s without progress (no message received and
  no buffered bytes consumed), or 30 minutes in total, ends the call with nothing installed. The
  bound applies while the package is still being received, unpacked or verified — before the
  commit point; once the validated package starts its atomic swap the call waits for and reports
  the real result, so a completed install is never reported as a timeout. A second upload waits
  up to 30 s for the slot.
- The browser upload is additionally bounded by the Web UI's own HTTP read deadline of 10
  minutes per request, which is shorter than the daemon's 30-minute total budget: a browser
  upload slower than that is cut by the HTTPS server, while `capsulad-cli` (which streams over
  the local socket) is bounded only by the daemon's idle and total budgets.
- Installation stages the package on the same filesystem, validates the manifest, preflights a
  declared `[native_sdk]` requirement against the installed runtime, sets the previous
  installation aside, renames the staged tree into `<data-dir>/apps/<app-id>`, and only then
  removes the old tree. A failed install leaves the previous installation intact and never
  exposes a partial package. The upload is streamed straight into the staging tree, so a package
  is never written twice on the 78.5 MiB data partition.
- A running app is never touched: replacing, removing or installing over it is refused with
  `app <id> is running (run <run-id>); stop it before replacing the package` (or
  `… before removing`). Stop the run first with `app stop <run-id>`. The daemon serialises
  install/remove against launch, so a process is never started from a tree that is being
  swapped.
- With the daemon reachable, an accepted install or removal is visible to `app list`, the Web UI
  and every other reader at once; there is no restart step. A package installed while capsulad
  is stopped becomes visible at the next start. `capsulad-cli deploy` restarts the daemon when
  it is allowed to.
- The install prints `installed <id> (<version>) into <dir>`, `updated <id> (<old> -> <new>)` or
  `reinstalled <id> (<version>)`; the live path adds `active now: the daemon reloaded its
  application registry`.
- A newly installed or replaced app is never started implicitly: `start_on_boot` and
  `background` describe what the daemon does at start, and an update must not resurrect an app
  that had to be stopped for the replacement. Launch it from the Web UI or with
  `app start <id>`.
- Removing an app deletes its package directory. App settings live in
  `<data-dir>/app-settings/<app-id>/settings.json` and are not removed by uninstall, and a stored
  default-provider selection is left as the administrator set it; reinstalling the same ID finds
  its stored settings again.
- Built-in system apps have no package directory and cannot be installed, replaced or removed.

Installation verifies the archive's integrity (format, limits and, for the official catalog, its
published checksum) and makes one bounded provenance check on the exact staged artifact before the
atomic swap. The check runs while the package is
still in its staging tree, never modifies that tree or the previous installation, and never
changes app settings, launch, sandboxing or service access. An unavailable verifier or internal
timeout yields unverified. Cancelling before commit leaves the previous installation untouched.

A successful install records the outcome outside the package directory, bound to the exact
canonical digest of the installed tree. The record survives a daemon restart and a device reboot.
Replacing the app with different bytes — including reinstalling the same ID and version —
invalidates the previous record, and uninstalling removes it. App details display the applicable
record without network access. There is no manual recheck; reinstalling the package records a new
outcome. Evidence is never reused for a later package.

A native executable package requires an explicit confirmation when the exact staged artifact has
no actually readable attached `[github_attestation]` bundle and no successful externally verified
official evidence. When the verifier is unreachable, no official evidence can be obtained, so a
native package with no readable attached bundle takes this path. The warning, shown in the Web UI
and CLI, is:

> This application is a binary executable without GitHub build attestations. Its source code and
> build process cannot be independently verified, which may pose a risk to your privacy.
>
> Are you sure you want to install {application_name}?

`{application_name}` is the manifest display name. Cancel, **No**, a dismissed dialog, a declined
prompt, end of input or a non-interactive caller without the override installs nothing. A script
package never receives this missing-evidence warning, and a package with an actually readable
attached bundle is evaluated against it instead; a bundle that does not verify is recorded as
verification failed without triggering the missing-evidence warning. The acknowledgement is bound
to the exact staged canonical digest: a retry with different bytes is rejected and needs a new
install attempt. The wire details — `InstallApplicationOpen.confirmed_unattested_sha256`, the
`FAILED_PRECONDITION`/`ErrorInfo` challenge, the Web `409` body and retry fields, and the CLI
`-allow-unattested` override — are in
[ONLINE_PROVENANCE.md](../ONLINE_PROVENANCE.md#installation-checks-and-confirmation) and
[services.md](services.md#applicationservice).

A direct offline install (capsulad stopped) applies the same interactive rule, rechecks the same
archive after confirmation and records the durable outcome for the next daemon start. Automated release or deployment
installers that consume a SHA-pinned first-party artifact through their existing repository trust
path do not prompt. See [ONLINE_PROVENANCE.md](../ONLINE_PROVENANCE.md) for the service limits and
the difference between an attested digest and an audited source tree.

## Deployment bundle

A deployment bundle moves a whole stack onto an existing device. It is a directory or a
`.tar.gz` with this layout:

| Entry | Meaning |
|---|---|
| `capsulad` | Daemon binary; installed as `<data-dir>/capsulad`, mode `0755`. |
| `capsulad-cli` | Optional CLI binary; the default bundle carries it and `BUNDLE_CLI=0` omits it. Installed as `<data-dir>/capsulad-cli`, mode `0755`, when present. |
| `lib/` | Shared native runtime and headers. Replaces managed runtime files in `<data-dir>/lib`. |
| `apps/*.tar.gz` | Application packages. Installed or atomically updated. Other names are reported and ignored. |
| `migration/` | Optional ordered POSIX-shell data migrations (`*.sh` scripts and/or `<name>/migrate.sh` directories, plus an auto-generated `migrate.sh` compatibility dispatcher for `v1.1.0` deployers). Unapplied migrations run once in lexicographical name order with the daemon stopped, after packages, `lib/` and binaries are installed and before the restart. |
| `boot/S99capsulad.sh`, `boot/S99sysmon.sh` | Stock service and rcS dispatcher; both are required for a stock daemon bundle and installed only on restart. Alpine uses `boot/capsulad` instead. |

Unknown top-level entries are reported and ignored. `._*` files from BSD tar are ignored.
Symlinks anywhere in the bundle are rejected. The bundle itself is capped at 64 MiB per file,
128 MiB unpacked and 8192 entries. The bundle is staged outside the data directory (the
temporary directory unless `-staging` says otherwise), so unpacking an archive never needs free
space on the 78.5 MiB partition that already holds the daemon.

Each migration in `migration/` is either a self-contained POSIX-shell script (`<name>.sh`, e.g.
`0001-v1.1.0-bundled-wakewords.sh`) or a subdirectory (`<name>/migrate.sh` with companion files
beside it, accessible through `$0`). Every script is validated with `sh -n` before the daemon is
stopped, and pending steps execute in sorted name order through `/bin/sh` as root once the
installed stack is in place, with the daemon still stopped. Before running each step, the
deployer computes its SHA-256 digest (file bytes for a single `.sh` script; deterministic
relative-path directory hash for a `<name>/` directory or legacy `migration/migrate.sh` bundle)
and checks `<data-dir>/migrations.applied` (`<sha256>  <name>` per line) for that `(name, sha256)`
pair. Steps whose exact `(name, sha256)` pair is already recorded are skipped automatically; a
newly added step or an edited step with a new digest runs once and atomically appends its record
after exit 0, while a failure stops the sequence without recording the failed step so retrying
the deployment skips already-completed steps and resumes at the failure. Each step's working
directory is the data directory and it receives `CAPSULAD_DATA_DIR`, `CAPSULAD_PLATFORM`,
`CAPSULAD_MIGRATION_NAME` and `CAPSULAD_MIGRATION_SHA256`; `CAPSULAD_FROM_VERSION` and
`CAPSULAD_TO_VERSION` are added when the caller supplies them (`update apply` supplies the
running version and requested release automatically; a manual `deploy` can pass
`-migration-from-version` and `-migration-to-version`). Each step has a 5-minute timeout and its
output goes to the deployment log (and therefore to `<data-dir>/update.log` during an official
update). A non-zero exit aborts the deployment, restores the replaced files and restarts the
previous stack, but data a script already changed is not rolled back: write migrations to be
idempotent or self-recovering. A bundle with migrations requires a restart (`-restart auto`
triggers one; `-restart never` is refused).

Repository migrations live under `deploy/migrations/` and are staged automatically by
`make deploy-bundle`, `make installer-artifacts` and `tools/release.sh core` (override with
`MIGRATIONS_DIR=DIR` / `--migrations-dir DIR`, or omit with `MIGRATIONS_DIR=` /
`--no-migrations`). Staging also generates a `migration/migrate.sh` shim marked with
`# capsulad-migration-dispatcher` so an existing `v1.1.0` deployer performing an official update
delegates to the newly installed `capsulad-cli migrate run`; newer deployers recognize the marker
and execute the sibling migrations directly. Legacy single-script `migration/migrate.sh` bundles
without the marker remain supported. Inspect applied migrations on a device with
`capsulad-cli migrate status` (or `capsulad-cli -json migrate status`).

### CLI-free bundles

`make deploy-bundle BUNDLE_CLI=0` writes the same layout without `capsulad-cli`. `BUNDLE_CLI`
accepts only `0` and `1` (default `1`); any other value is rejected. Deploy only replaces the
files the bundle carries, so a separately installed `<data-dir>/capsulad-cli` is neither removed
nor updated by a CLI-free bundle, and a board without one keeps no on-device CLI.

Deploy and recovery then need a CLI pushed separately, for example
`adb push build/bin/capsulad-cli /tmp/capsulad-cli` and running it from `/tmp`. The tmpfs copy
disappears on reboot, so it must be pushed again before the next deploy or recovery. Do not run
the CLI from `/data` while the same deployment replaces that file; run the pushed copy instead.
An interrupted deployment is recovered as for any other deployment (restart the stack through
the boot service and check the installed binary before retrying).

A CLI-free bundle removes the CLI's bytes from the tarball and from the deployment write path,
including its pre-deploy free-space requirement. `<data-dir>` reclaims that space only when no
separately installed CLI remains.

```sh
capsulad-cli -data-dir /data/capsulad deploy build/deploy-bundle.tar.gz
capsulad-cli -data-dir /data/capsulad deploy build/deploy-bundle -dry-run
```

| Flag | Default | Meaning |
|---|---|---|
| `-init-script PATH` | `/etc/init.d/S99capsulad.sh` on stock | Boot service invoked to stop and restart the daemon; Alpine uses `/etc/init.d/capsulad`. |
| `-restart auto\|always\|never` | `auto` | See below. |
| `-dry-run` | off | Validate and print the plan; change nothing. |
| `-staging DIR` | temporary directory | Parent of the staging tree (`capsulad-deploy-*`). Never inside the data directory; on the same filesystem only with room for the largest staged tree beside both reserves. |
| `-timeout DURATION` | `45s` | Time allowed for the restarted daemon to report healthy. |
| `-migration-from-version VERSION` | empty | Exported to bundle migrations as `CAPSULAD_FROM_VERSION`. |
| `-migration-to-version VERSION` | empty | Exported to bundle migrations as `CAPSULAD_TO_VERSION`. |

`-restart` values:

| Value | Behavior |
|---|---|
| `auto` | Restart if the bundle carries a daemon, `lib/`, any app package or any migration. A boot-hook-only bundle does not restart. |
| `always` | Always restart. |
| `never` | Never stop or restart the daemon. The boot hook is not installed and packages become active at the next manual daemon restart. Replacing the daemon binary is refused while a daemon answers on the socket; a daemon that is already stopped stays stopped. |

Deployment order: every bundle entry is validated first; the data filesystem is checked for the
space the binary writes cannot free themselves; when a restart is scheduled the daemon is stopped
through the boot service and its pid is verified gone (`-restart never` instead stops live runs of
the apps the bundle replaces, if the daemon is reachable); packages are installed or updated and
`lib/` is synced with nothing running; on stock, the original vendor supervisor is preserved
and the service and dispatcher are installed (the Bluetooth hook is left unchanged); a bundled
CLI is installed or replaced; the daemon is replaced last; pending migrations in `migration/` run
in order with the daemon still stopped; the daemon is restarted through the boot service; and
`capsulad -health` must succeed within the timeout. A replaced binary is kept
recoverable only until the health gate passes: as a sibling `<file>.prev` when the staged file
is on the data filesystem, otherwise gzip-compressed in the staging tree after the target was
removed, because `/data` cannot hold the old and new daemon at once. Boot files are copied in
place, never renamed (overlayfs refuses that). If a step fails after the stop, the previous
binaries and boot files are restored and the previous stack is restarted; a backup that cannot
be restored keeps the staging tree, which is named in the error. These transaction backups are
not durable; retain the device backup separately.

`capsulad-cli deploy` applies the install provenance policy without adding a per-app prompt. It
checks each bundled package against the built-in verifier before stopping the daemon and writes
the outcome to the durable receipt after that package's individual commit. An unavailable check does
not block the deployment or add a confirmation step. The installer passes the CLI's explicit
non-interactive `-allow-unattested` for artifacts it selected from its SHA-pinned release bundle,
and developer scripts that intentionally install unreviewed native builds do the same. These
automation paths are opt-ins, not defaults: an interactive `app install` still asks, and a
non-interactive caller without the flag is declined.

On supported stock firmware, the installer can migrate the recognized `/data/capsdemo`
installation to `/data/capsulad` with its apps and persistent state intact.
Migration restores the original Bluetooth script from the lower image; it does
not merge two data roots. Install app archives after the core migration.
Other legacy layouts, including `/data/local/capsulad`, still require the
[backed-up manual recovery procedure](../../installer/README.md#upgrading-datacapsdemo-on-stock-firmware).

`-dry-run` never executes bundle content. A real deployment runs `-version` on the bundle's own
daemon file in place (raising its mode when needed) before installing it, and never executes it
under the operator's environment.

## Device paths

| Path | Contents |
|---|---|
| `/data/capsulad` | Data directory used by the stock-device boot service. Alpine uses `/var/lib/capsulad`. |
| `/data/capsulad/apps/<app-id>` | Installed package. |
| `/data/capsulad/app-settings/<app-id>/settings.json` | App settings and revision. |
| `/data/capsulad/assets` | Shared asset store. |
| `/data/capsulad/security/provenance-installs/<app-id>.json` | Durable per-app install provenance receipt, bound to installed bytes; directory `0700`, files `0600`. |
| `/data/capsulad/lib` | Native runtime (`libcapsulad`, `capsulad-native.json`, script hosts). |
| `/data/capsulad/run/hal.sock` | Framework Unix socket (host path). |
| `/run/capsulad/hal.sock` | The same socket inside an app's mount namespace. |
| `/data/capsulad/capsulad.log` | Daemon `ERROR` records, each preceded by up to 20 records logged just before it (that app's and the framework's for an app error; everything for a framework error), bounded at 4 KiB per error and about 4 KiB of context per minute; capped at 500 KiB; older logs rotate to `/tmp/capsulad-logs` up to 2 MiB total. The full log, including app output, is in memory: `capsulad-cli logs`. |

## Simulator

The simulator runs the daemon on the development host with virtual display, ring, panel,
microphone and speaker. It accepts the same packages.

```sh
mkdir -p run/demo
capsulad-cli -data-dir run/demo auth init -hostname localhost -ip 127.0.0.1
capsulad -platform simulator -data-dir run/demo -dev-admin run/demo/run/dev.sock &

CGO_ENABLED=1 go build -trimpath -o bin/hello .
capsulad-cli app package . -out hello.tar.gz
capsulad-cli -data-dir run/demo app install hello.tar.gz
capsulad-cli -data-dir run/demo app start com.example.hello
```

`auth init` creates the HTTPS certificate and sets an admin password (generated when `-password` is
empty). The daemon listens on `<data-dir>/run/hal.sock`; every CLI
command resolves that path from `-data-dir`. `-dev-admin` adds a development-only admin socket
for simulator tooling. `capsulad-cli dev …` injects wakeword, gesture, key, raw and state events into a running
simulator.

A host build loads the host `libcapsulad`; the simulator also accepts `quickjs` and `micropython`
packages when their hosts are installed beside it. The sandbox mode is whatever the host kernel
probes; on a stock device it is normally `mountns`, so do not assume the simulator's isolation
proves the device's.

## Versioning and replacement

`version` is free-form and compared for equality only. There is no implicit downgrade or upgrade
rule: installing a package with the same ID replaces the installed tree atomically, whatever its
version string. Settings survive replacement because they are stored outside the package tree.
Rollback means keeping the previous `.tar.gz` and installing it again; the deployment bundle's
`.prev` files are not a rollback mechanism.

Manifest schema is not compatible across daemon versions. A package from an older stack can
declare a key the current daemon rejects, and an unknown key makes the registry skip that package.
Deploy the daemon and its app packages together: the deployment bundle stops the daemon, installs
or updates every bundled package, then replaces and restarts the daemon, so the new daemon never
starts against old manifests. A daemon-only update over packages from an older stack leaves those
apps unavailable until the packages are reinstalled, and so does a package that is not in the
bundle. With `-restart never` the previous daemon remains active until the manual restart; the
stack is fully updated only after that restart.

## End-to-end checklist

```sh
# 1. Build and package on the build host.
capsulad-cli app package ./my-app -out build/apps/my-app.tar.gz

# 2. Install on the target and restart the daemon so the registry sees it.
capsulad-cli -data-dir /data/capsulad app install build/apps/my-app.tar.gz

# 3. Start and observe.
capsulad-cli -data-dir /data/capsulad app start org.example.myapp
capsulad-cli -data-dir /data/capsulad app runs org.example.myapp
capsulad-cli -data-dir /data/capsulad logs -app org.example.myapp -n 50
```

Limits to remember:

- The device never packages; every `.tar.gz` comes from a build host.
- A package above the size or entry budget is rejected before it is installed.
- A running app cannot be replaced or removed.
- `app install` does not restart the daemon; use `deploy` or restart `capsulad`.
- The boot hook is installed only by a bundle that carries it and only with a restart.