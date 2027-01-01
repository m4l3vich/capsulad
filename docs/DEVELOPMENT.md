# Development and deployment

This is the working manual for building, packaging, testing and deploying capsulad. The system
overview is in [ARCHITECTURE.md](ARCHITECTURE.md), the application contract is the
[application manual](app_development/README.md), and measured evidence is in
[VERIFICATION.md](VERIFICATION.md).

## Prerequisites

| Tool | Needed for |
|---|---|
| Go 1.22.5 or newer | daemon, CLI, tools, Go SDK |
| Rust 1.88 or newer with Cargo | `libcapsulad`, Rust binding |
| C compiler | Go SDK cgo shim, C/C++ example, script hosts |
| Node.js + npm | rebuilding the Web UI (`web/`) and the Simon and Soundboard contract tests (`node --test`); the built SPA is checked in |
| Python 3 | the PA unit tests (`make test-pa`), the MicroPython host prelude self-test (`make test-interpreter`), and regenerating the Web UI icon subset (a venv, see [Web UI](#web-ui)) |
| `protoc` | regenerating Go bindings and the embedded descriptor after schema changes |

## Repository layout

| Path | Contents |
|---|---|
| `cmd/capsulad` | daemon entrypoint and flags |
| `cmd/capsulad-cli` | administrative CLI: apps, deploy, certificates, settings, Wi-Fi, logs, platform tools |
| `cmd/ledmap`, `cmd/waketrain`, `cmd/wakeword-negatives` | bring-up and training tools |
| `internal/daemon` | wiring, gRPC services, supervision, routing and output loops |
| `internal/bus` | reverse-RPC app bus |
| `internal/presentations`, `internal/routing` | dynamic outputs and capture stack |
| `internal/audio`, `internal/input`, `internal/wakeword` | realtime services |
| `internal/bluetooth`, `internal/wifi`, `internal/discovery` | BlueZ, Wi-Fi and mDNS integrations |
| `internal/backend/profile` | data-only board profiles: Rockchip rev 4 stock, Amlogic A113X stock/Alpine and the neutral simulator |
| `internal/backend/rockchip`, `internal/backend/amlogic` | board backends: paths, quirks, vendor ABIs |
| `internal/backend/linuxdev`, `internal/backend/syswatchdog` | shared device plumbing (evdev/IIO/LED class, watchdog) |
| `internal/backend/simulator.go` | complete virtual backend |
| `internal/backend/rockchip/inspect` | offline stock-firmware inspector |
| `internal/sandbox` | Linux namespace/UID launcher and runtime discovery |
| `internal/artifact`, `internal/manifest`, `internal/registry` | package format, manifest schema, installation |
| `internal/assets` | shared read-only asset store |
| `internal/websecurity` | self-signed TLS, PBKDF2-SHA256 password (legacy Argon2id verification), API keys, sessions |
| `internal/webui`, `web` | HTTPS server, MCP frontend, embedded SPA and its protobuf WebSocket |
| `provenance` | isolated Node 22.22.2+ online attestation verifier, its tests and Vercel deployment config |
| `internal/provenance` | origin-bound client, install-time policy and durable per-app receipts for the built-in online verifier |
| `internal/sounds` | embedded framework UI cues and their CC BY-SA `COPYING` |
| `sdk/native` | Rust shared engine behind the C ABI: UDS gRPC, HTTP/TLS, remote gRPC, primitives, header and C example |
| `sdk/go`, `sdk/rust`, `sdk/cpp` | bindings and examples over the shared library |
| `interpreter` | pinned QuickJS/MicroPython hosts, script SDKs, samples and smoke test |
| `apps/dumbassistant`, `apps/marusia`, `apps/cadence`, `apps/opencapsula` | the four optional assistants |
| `apps/simon`, `apps/soundboard`, `apps/hardwaretest`, `apps/pa`, `apps/radio`, `apps/homeassistant`, `apps/airplay` | first-party app packages. Each package root `README.md` is also the app's packaged user guide |
| `deploy/mini-rockchip-stock`, `deploy/mini-amlogic-stock`, `deploy/mini-amlogic-alpine` | boot hooks and bring-up scripts per platform |
| `installer` | the separate host module for the cross-platform terminal installer |
| `proto` | framework and standard contract schemas (media, clock, ring, web) |
| `docs` | architecture, application manual, development, verification, online provenance, behavior, hardware, wakeword and glossary |
| `tools` | release, build, image, ABI and deployment helper scripts |

## Build profiles and targets

The release build surface has two inputs:

| Variable | Values | Default |
|---|---|---|
| `LIBC` | `gnu`, `musl` | `gnu` |
| `PROFILE` | `release`, `debug` | `release` |

The three public targets are:

| Command | Builds |
|---|---|
| `make core LIBC=gnu\|musl` | daemon, CLI, `libcapsulad` + metadata, QuickJS and MicroPython hosts, and the wakeword trainer |
| `make apps LIBC=gnu\|musl` | all ten first-party app archives, including AirPlay |
| `make installer` | the terminal installer for darwin/linux/windows on amd64 and arm64 |

Outputs are separated by both inputs:

```text
build/<libc>/<profile>/bin/capsulad
build/<libc>/<profile>/bin/capsulad-cli
build/<libc>/<profile>/lib/...
build/<libc>/<profile>/apps/*.tar.gz
build/installer/<os>-<arch>/capsulad-installer[.exe]
```

`make core` and `make apps` run inside the matching pinned builder image
(`tools/images/gnu.Dockerfile` or `tools/images/musl.Dockerfile`) on an arm64 host. The
builder selects the compiler, Rust target, ABI and glibc ceiling; there are no `CC`,
`GOOS`, `GOARCH`, `TARGET_ABI`, `NATIVE_TARGET` or `BUNDLE_*` inputs in the release path.
AirPlay is still built by its own pinned container recipe inside `make apps`.

`tools/release.sh core|apps|installer` turns those outputs into the flat GitHub release
assets and `release.json`/`apps.json`. Platform and boot-hook selection lives in that
script, not in Make.

Core bundles install `lib/capsulad-waketrain`; the daemon starts it only for training. When running
from a build directory with a separate data directory, pass `-wakeword-trainer "$PWD/build/lib/capsulad-waketrain"`.

Build provenance verification uses the built-in online verifier in `provenance/` at the fixed
origin `https://capsulad-provenance.vercel.app`. Installs check the staged package once before
commit and retain the result for that exact installation across restart: official first-party
archives are checked by their canonical digest and a native package by the bundle declared in its
`[github_attestation]` table. App details and `GetBinaryProvenance` only read that record; there
is no manual recheck command. Built-in Clock/Ring report a distinct built-in status and are not
checked online. The verifier is not a launch or safety gate. Native packages without an actually
readable attached bundle or successfully verified official evidence also require explicit
confirmation; direct non-interactive CLI installs require `-allow-unattested`. See
[ONLINE_PROVENANCE.md](ONLINE_PROVENANCE.md) for the service setup, install protocol and audit.

### Local builds for the installer

```sh
make installer-artifacts PLATFORM=mini-rockchip-stock
```

Use `mini-rockchip-stock`, `mini-amlogic-stock`, `mini-amlogic-alpine` or `fat-rockchip-stock`.
The target derives the libc from the speaker platform (`musl` for Alpine, `gnu`
for stock) and takes `PROFILE=release` (default) or `PROFILE=debug`. It requires
Docker with `linux/arm64` support for the core and app builds, including AirPlay,
and host Go for the installer and staging tools. On success it stages both
manifests and their archives in a fresh directory under `build/installer-artifacts/`
and prints the host installer command with `-artifacts` on stderr alongside the
build log. This is an interactive command, not a path-returning shell interface.
It does not contact or modify a speaker. Run `make web` first if you changed
Web UI sources and need to refresh the embedded assets.

### Other targets and CI

The older granular targets (`native`, `interpreter`, `deploy-bundle`, the individual app
targets and the `sdk` targets) remain available as development and implementation helpers.
They are not part of the release interface and are not used by CI.

`make test` and `make test-apps` run on the host and are not device builds. `make web`
rebuilds the checked-in Web UI assets. Go targets whose `GOOS` is `darwin` still use
`-linkmode=external`, and the CLI still builds with `-tags=grpcnotrace`. The provenance verifier
is outside the Go module and is tested separately with `cd provenance && npm ci && npm test`.

CI is split the same way:

- `.github/workflows/ci.yml` runs on pull requests, pushes to `master`, and as the release gate.
- `.github/workflows/release-core.yml` runs on `v*` tags and publishes `release.json`
  plus the four platform bundles as the repository's latest stable release.
- `.github/workflows/release-apps.yml` runs on `apps-*` tags and updates the rolling
  `apps` prerelease with `apps.json`, `apps-meta.json` and the libc-prefixed app archives.
- `.github/workflows/provenance-ci.yml` tests the Node verifier and deployment tooling, checks
  pins, and reproduces the prebuilt deployment archive.
- `.github/workflows/provenance-deploy.yml` deploys the attested prebuilt verifier from the
  default branch of the main repository, keeps its deployment evidence as a workflow artifact,
  and creates no release or tag. It needs the repository variables and
  `provenance-production` environment described in
  [ONLINE_PROVENANCE.md](ONLINE_PROVENANCE.md#service-layout-and-local-setup).

Both release workflows build on native arm64 runners inside the pinned builder images.
`tools/release.sh` maps a platform to its libc and boot hook, assembles the bundles, and
stages the flat GitHub assets. The app channel is marked prerelease so `latest/download/`
continues to resolve the core release.
Publish a compatible core before publishing assistant packages that require new
framework presets or RPCs. The app workflow records the latest core tag in
`apps.json`; verify it identifies that compatible release before tagging `apps-*`.
Bump the package version whenever an installed app's behavior or binary changes,
so the catalog can offer the update rather than treating it as already installed.

The core release is titled `capsulad v<version>` and its body is the annotated tag message
(or `TODO` for a tag without one) followed by the six installer download links. The `apps`
prerelease body is a fixed rolling-release notice; it does not repeat the tag message.


## Cross build for the device

The Capsula Mini rev 4 (RK3308) is aarch64 with glibc 2.33. The Amlogic A113X Mini is
aarch64 with **glibc 2.28** on its stock image and **musl** on Alpine; see
[Amlogic A113X targets](#amlogic-a113x-targets) for the musl build and its current limit.

```sh
make daemon GOOS=linux GOARCH=arm64                         # daemon + CLI only
make release GOOS=linux GOARCH=arm64 \
  NATIVE_TARGET=aarch64-unknown-linux-gnu                   # plus native SDK and bindings
```

`NATIVE_TARGET` is mandatory whenever the Go target differs from the host; the native
target refuses to package a host library. The Go SDK uses cgo, so its cross build needs a
target C compiler:

```sh
CGO_ENABLED=1 GOOS=linux GOARCH=arm64 CC=aarch64-linux-gnu-gcc go build -C sdk/go ./...
```

For a reproducible glibc baseline, build inside an arm64 Bullseye container:
`docker run --rm --platform linux/arm64 -v "$PWD":/src -w /src golang:1.22-bullseye make
daemon-release GOOS=linux GOARCH=arm64` (the daemon) and the same form with
`rust:1.88-bullseye` for `make native … NATIVE_TARGET=aarch64-unknown-linux-gnu`.

Check the result before installing anything; every symbol must be at or below the target's glibc (2.33 on RK3308, 2.28 on Amlogic stock):

```sh
readelf --version-info build/bin/capsulad | grep -o 'GLIBC_[0-9.]*' | sort -u
readelf --version-info build/lib/libcapsulad.so.1.0.0 | grep -o 'GLIBC_[0-9.]*' | sort -u
```

## Web UI

```sh
make web        # npm ci && npm run build into internal/webui/dist, then go generate ./internal/webui
make capsulad   # re-embed the new assets
```

`make web` runs `npm ci`, which needs network access on a machine without a populated npm
cache. With `web/node_modules` already present, `cd web && npm run build` works offline.

`npm run build` also runs `npm run build:kit` (before Vite). It compiles the stylesheet injected
into application settings documents from `web/src/settings-kit.css` and
`web/tailwind.settings.config.js` (Tailwind 3.4.17 + daisyUI 4.12.23) into the checked-in
`internal/appui/assets/kit.css`, which `internal/appui` embeds. The build scans
`internal/appui/assets/*.html` and `apps/*/ui/settings.html` (class attributes and literal class
strings in the inline script), verifies every scanned class against the generated CSS, rejects
remote `url()`/`@import`/font references, and enforces a 160 KiB ceiling. `npm run check:kit`
fails when the checked-in copy is stale. The `theme.config.js` palette is shared with the SPA, so
the `capsulad` (light) and `capsulad-dark` themes are byte-for-byte the same tokens in both
outputs; add a class used by a settings document to the config's safelist when the checked-in
build must keep emitting it.

Vite writes the ignored `internal/webui/dist` directory. The daemon embeds its
checked-in compressed copy `internal/webui/distgz`, so an ordinary Go build needs no Node
toolchain. `go generate ./internal/webui` (the last step of `make web`) derives `distgz` with
Go alone: each file gzip-compressed at the best level with an empty header, or copied unchanged
when gzip saves less than 10% (the icon font). The output is deterministic for a Go release, and
`TestEmbeddedDistMatchesSource` compares the decoded assets with `dist` when present.
CI runs this comparison after `make web`. The 1,255,369-byte bundle
embeds as 421,065 bytes. The daemon sends a stored-gzip file as-is with `Content-Encoding: gzip`
and `Vary: Accept-Encoding` when the request accepts gzip, and decodes it while streaming for a
client that does not; status, `Content-Type`, `Cache-Control`, the `/index.html` redirect, the
SPA fallback and the security headers are unchanged. A `Range` request applies to the encoded
bytes when gzip is accepted and to the decoded bytes otherwise. For frontend work, run Vite against a live simulator daemon; Vite
serves sources and proxies `/api`, `/healthz` and `/ws` to the daemon's real HTTPS surface.
Every user-visible string lives in `web/src/locales/en-GB.json` (the source catalogue) and
`ru-RU.json`; add a locale by importing its catalogue, adding it to the `MESSAGES` map in
`src/lib/i18n.js`, and adding one `AVAILABLE_LOCALES` entry. The catalogues are JSON so
`@intlify/unplugin-vue-i18n` precompiles them at build time; the bundle uses the runtime-only
vue-i18n build, and `scripts/check-csp.mjs` fails the build if `new Function` or `eval` returns.
Official app display names are the exception: the daemon relays the package-provided `name`
from the channel's `apps-meta.json`, and the console falls back to the app ID when it is absent.
`npm test` checks key parity, placeholders and locale-sensitive formatting. The Access page
downloads the server certificate from `/api/cert.pem` and the same self-signed certificate as a
CA file from `/api/ca.pem`; a plaintext HTTP request to the HTTPS listener gets a guidance page
instead of a TLS error.
The served tree also carries `LICENSE-material-symbols.txt` and `THIRD-PARTY.md`, copied
verbatim from `web/public` by the Vite build and reachable at `/LICENSE-material-symbols.txt`
and `/THIRD-PARTY.md`, so a released binary ships the Apache-2.0 notice for the font it
serves. The generated settings-document kit adds `LICENSE-tailwindcss.txt` and
`LICENSE-daisyui.txt` (full MIT copyright and permission texts for the installed
`tailwindcss` and `daisyui` versions) and lists both in `THIRD-PARTY.md`; the generated
`internal/appui/assets/kit.css` banner repeats those notices so the embedded stylesheet is
self-describing. `web/src/assets/LICENSE-material-symbols.txt` stays the source-tree copy next
to the font; the web tests keep the two licence copies byte-identical.

The icon font is a checked-in derived asset, not a post-build edit. `web/src/assets` holds a
40,336-byte subset of Material Symbols Rounded (90 glyphs: 30 icon ligatures, their 20
`.fill` alternates, `.notdef`, and 39 ASCII components — space, period, underscore,
`digit_zero`–`digit_nine` and lowercase `a`–`z`, with uppercase mapped to the same glyphs;
FILL/GRAD/opsz/wght axes intact) and
`icon-font.json` with its glyph/fill lists, source hash and output hash. `npm run build` runs
`npm run check:icons` first: it verifies the hash, size limit and declared glyphs, extracts
every static `<Icon>` body plus the toast, Wi-Fi signal and settings-section lists in
`src/lib/iconNames.js`, and fails when an icon has no glyph, a `.fill` alternate is missing,
the subset is stale, or a source references the full `material-symbols` package — the bare
specifier, any `material-symbols/...` subpath (a stylesheet, the `.woff2` files, the scss
entry points) or a `url()` to its font. A `<Icon>` that cannot contribute a name also fails
with its source line: a self-closing `<Icon ... />` or a tag without `</Icon>` has no slot
text, so it would otherwise ship a missing glyph. After adding or
changing an icon name, regenerate the subset (a Python venv, not the SPA build):

```sh
cd web
python3 -m venv ../build/font-venv
../build/font-venv/bin/pip install -r scripts/requirements-fonts.txt
../build/font-venv/bin/python scripts/build-icon-font.py
```

`npm run fonts` runs the same script with the `python3` on `PATH`; use it only from an
environment that already has the pinned packages.

The generator pins `material-symbols` 0.48.3 and fontTools 4.68.0, rejects a name the font
does not provide, keeps every existing `<icon>.fill` alternate, shapes each icon at FILL 0 and
FILL 1 against the full font, rejects changed variable axes, and produces the same bytes on
two runs before writing. The `.fill` glyphs are not optional trimming: Material Symbols uses
GSUB FeatureVariations to swap the base ligature for its filled alternate when FILL ≥ 0.99,
so dropping them changes the rendered icon. The subset filename and `icon-font.json` must
change together.

```sh
mkdir -p build/dev-web
./build/bin/capsulad-cli -data-dir build/dev-web auth init -hostname localhost \
  -ip 127.0.0.1 -password devpass123
./build/bin/capsulad -platform simulator -data-dir build/dev-web \
  -dev-admin build/dev-web/run/dev.sock -web-addr 127.0.0.1:8443
cd web && npm run dev            # https://localhost:5173 with HMR
```

`CAPSULAD_WEB_TARGET` overrides the proxy target (default `https://127.0.0.1:8443`). The
dev server reuses the daemon certificate (`build/dev-web/security`, or
`CAPSULAD_DEV_SECURITY_DIR`) and serves HTTPS because session cookies are
`Secure; SameSite=Strict`; set `CAPSULAD_DEV_HTTPS=0` only for browsers that accept Secure
cookies from `localhost`.

The simulator reports the official catalog as unsupported because it has no release platform.
To exercise the catalog UI and install flow without GitHub, stage a local fixture and run the
daemon with it:

```sh
make simon                                   # or any app target, writing build/apps/*.tar.gz
sh tools/dev-catalog.sh build/catalog-fixture
./build/bin/capsulad -platform simulator -data-dir build/dev-web \
  -dev-admin build/dev-web/run/dev.sock -web-addr 127.0.0.1:8443 \
  -catalog-fixture build/catalog-fixture \
  -catalog-platform CAPSULA_MINI_ROCKCHIP_STOCK
```

`tools/dev-catalog.sh` stages the archives with the release-only `stage-apps` tool into
`apps.json`, `apps-meta.json` and libc-prefixed package files, so names come from each
package's `manifest.toml` instead of a locale. `-catalog-fixture` is dev-only: the daemon
refuses it unless the backend is `simulator` and `-dev-admin` is set, and it still validates
the fixture manifest, platform and archive digests through the normal catalog and install
paths. Without the flag, the simulator continues to report the catalog as unavailable.

`sh tools/dev-media.sh build/dev-web` installs the stopped `dev.media` fixture for exercising the
Overview "Now playing" card: it starts READY and stopped, so the card reads "Nothing is playing"
until playback actually starts (a simulator tap, the app's `Play` action or an operator media
command), and the row appears, turns paused and disappears live without a reload. The card is a
projection — playing, buffering and resumable paused players (paused with `MEDIA_PLAY`), and a
provider with none is omitted — so a stopped or idle provider is deliberately absent there while
`capsulad-cli media list`, `ListPlayers` and the explicit transport controls still report and
reach it.

The same listener also serves the daemon's MCP frontend at `https://HOST:8443/mcp`: an
API-key surface on the same port and process. Use `assistant` for day-to-day voice control,
`operator` for administration, and `status` for read-only polling. The browser's Access page
creates status keys. See [MCP.md](MCP.md) for the exact grants.

```sh
./build/bin/capsulad-cli -data-dir build/dev-web auth key create agent --scope assistant
```

## Application artifacts

An app package is a gzip-compressed tar with `manifest.toml` at the root, sorted entries,
zeroed timestamps/ownership and modes normalized to 0755 or 0444, so the same tree produces
identical bytes. Absolute paths, `..`, links, devices, FIFOs and duplicate paths are
rejected. Pinned limits: 48 MiB per file, 64 MiB unpacked, 4096 entries. The app-facing
contract for the artifact, manifest and install flow is
[app_development/packaging-deployment.md](app_development/packaging-deployment.md).

Packaging runs on the build host, never on the device. A package may carry one optional root
`README.md` user guide — inert Markdown the Web UI serves from
`GET /api/apps/{appID}/guide` and renders as text in the app detail, for a running or a stopped
app alike (built-in apps use embedded guides; a package without one is reported as having no
guide). Every first-party build script stages its own, and the guide is capped at 64 KiB, must
be a regular file and must be valid UTF-8. See
[app_development/manifest.md](app_development/manifest.md#user-guide-readmemd).

Each app build target compiles its tree
and then packages it with `capsulad-cli app package DIR`, which writes `<id>-<version>.tar.gz`
beside the package directory: `make dumbassistant` leaves
`build/apps/org.capsulad.dumbassistant-<version>.tar.gz`, `make marusia` leaves
`build/apps/org.capsulad.marusia-<version>.tar.gz`, `make cadence` leaves
`build/apps/org.capsulad.cadence-<version>.tar.gz` (add `TARGET_ABI=linux-musl` for the
Alpine board, which also rewrites the staged manifest and checks the binary's loader), and
`make opencapsula` leaves `build/apps/org.capsulad.opencapsula-<version>.tar.gz`. The
OpenCapsula client is native; use a matching target toolchain for a device build.
The product apps follow the same layout:
`make simon` leaves `build/apps/org.capsulad.simon-<version>.tar.gz`, `make pa`
`org.capsulad.pa-<version>.tar.gz` and `make radio` `org.capsulad.radio-<version>.tar.gz`.
`apps/simon/build.sh`, `apps/pa/build.sh`, `apps/radio/build.sh` and
`apps/homeassistant/build.sh` take `PACKAGE=0` to stage the directories without archives,
`CAPSULAD_CLI=/path/to/capsulad-cli` to choose the packager, and `OUT=`
(`apps/radio/Makefile` wraps that script for local use). Every first-party package stages its
own root `README.md` next to `manifest.toml`, because that file is the app's user guide in the
Web UI; a build script that cannot find it fails rather than packaging a guide-less app.
A cross build packages with the host-executable `build/bin/capsulad-cli-host`
(`make capsulad-cli-host`), because the cross-target CLI cannot run on the build host.

The device receives archives only:

```sh
capsulad-cli app install build/apps/org.capsulad.dumbassistant-<version>.tar.gz
capsulad-cli app install build/deploy-bundle/apps/org.capsulad.simon-<version>.tar.gz
capsulad-cli app list
capsulad-cli app start APP_ID [NAME=VALUE ...]
capsulad-cli app runs [APP_ID]
capsulad-cli app stop RUN_ID
capsulad-cli app remove APP_ID
```


### Packaging one first-party app

Each first-party app has a Make target. Subject to the target toolchain and
prerequisites below, it stages one package and writes an
`<id>-<version>.tar.gz` archive beside it under `build/apps`. There is no
separate generic target; invoke the app's target directly.

| Command | App |
|---|---|
| `make dumbassistant` | `org.capsulad.dumbassistant` |
| `make marusia` | `org.capsulad.marusia` |
| `make cadence` | `org.capsulad.cadence` |
| `make opencapsula` | `org.capsulad.opencapsula` |
| `make simon` | `org.capsulad.simon` |
| `make soundboard` | `org.capsulad.soundboard` |
| `make hardwaretest` | `org.capsulad.hardwaretest` |
| `make pa` | `org.capsulad.pa` |
| `make radio` | `org.capsulad.radio` |
| `make homeassistant` | `org.capsulad.homeassistant` |
| `make airplay` | `org.capsulad.airplay` |

Script apps (`simon`, `soundboard`, `pa`) contain no native binary. Native
host builds are development artifacts, not device packages; a device build
must use a matching Linux architecture, libc and glibc baseline.

```sh
make capsulad-cli          # the packager; `make native` too for the native apps
make soundboard            # build/apps/org.capsulad.soundboard-<version>.tar.gz
```

For reproducible Linux/arm64 device packages, use the pinned builder:

```sh
make apps LIBC=gnu          # stock targets, all ten release apps
make apps LIBC=musl         # Alpine, all ten release apps
make app APP=soundboard LIBC=gnu # one installable Linux/arm64 archive
make app APP=airplay LIBC=musl   # one archive via the pinned FFmpeg builder
```

These archives land in `build/<libc>/<profile>/apps/`. `make app` accepts
the app names in the table above and does not build the other apps. The individual
development targets can also cross-build with a matching compiler, runtime and sysroot,
but a Darwin cross build must not pass the target `CC` into the phony
`capsulad-cli-host` build: it uses Darwin's external linker. Use the pinned
builder unless the host and target toolchains are configured separately.
`hardwaretest` is a development app and is not included in `make apps`.

For AirPlay's single-app device build use the pinned recipe:

```sh
make airplay-target AIRPLAY_TARGET_ABI=linux-gnu
make airplay-target AIRPLAY_TARGET_ABI=linux-musl
```

Its archives are under `build/apps/target/<abi>/`. The `make airplay`
development target instead packages automatically when its **target** GOOS
is Linux; a Darwin target only stages.

`app install` accepts an archive and treats a package directory as a developer convenience, not
a separate format. It validates the manifest, the settings-UI document and any `[native_sdk]`
requirement, stages the package under `<data-dir>/apps`, and renames it into place. An
existing installation becomes an atomic `update`; a live run must be stopped first. Built-in
system apps have no package and cannot be installed, removed or shadowed.

A live or offline install checks the exact staged tree before
commit and records the outcome in `<data-dir>/security/provenance-installs/<app-id>.json` after a
successful swap. The receipt is bound to the installed digest and is ignored after replacement or
removal. A native package without an actually readable attached GitHub bundle and without
successful externally verified official evidence prompts for confirmation; the CLI's
`-allow-unattested` flag is the deliberate non-interactive opt-in. A verification outage does not
block an otherwise valid install. See
[ONLINE_PROVENANCE.md](ONLINE_PROVENANCE.md#installation-checks-and-confirmation).

Install and remove act on the **running** daemon. `app install` dials the socket first: when the
daemon answers, the CLI streams the archive to `ApplicationService/InstallApplication` and the
daemon installs it into the live registry, rescanning the catalog, dropping the cached
provenance for that id and publishing an invalidation to the Web UI, so a new or replaced
package is usable immediately and needs no restart. `app remove` likewise reaches
`ApplicationService/UninstallApplication`. The same operations are exposed to the
session-authenticated Web UI as `POST /api/apps` (raw `.tar.gz` body, 65 MiB cap — the 64 MiB
unpacked budget plus gzip slack) and `DELETE /api/apps/{appID}`, behind the Assets-style
admin session on the Apps page; API keys are refused. The Apps page also installs a package
from an http(s) URL through `POST /api/apps/url`, and reads storage figures from
`GET /api/apps/storage` and `GET /api/apps/{appID}/storage`.

Only when the socket is provably absent (`ENOENT`, `ECONNREFUSED`, `ENOTSOCK`) does the CLI fall
back to the previous on-disk path under `<data-dir>/apps` and print that the daemon must be
restarted to see the change. Any other dial failure (timeout, permission, transport) refuses
rather than writing the package tree behind a daemon that may be live, and a daemon that answers
with `UNIMPLEMENTED` is told to be redeployed or stopped, never silently downgraded. A streamed
upload is supervised — one storage admission at a time, 60 s idle and 30 min total, with a
free-space guard and a native-SDK preflight — so a stalled or oversized transfer is refused
(too slow, too large, no space, malformed) instead of occupying the package tree. A compiled-in
system app, a not-installed app and a **running** app are refused with their own message —
`app <id> is running (run <run-id>); stop it before replacing the package`, `… before removing`,
`app <id> is a built-in system application and cannot be replaced`/`… uninstalled`,
`app <id> is not installed`.

A fresh install is not started automatically (`start_on_boot` applies at daemon start only), an
update never resurrects an app the user stopped, and removal keeps the app's stored settings
under `<data-dir>/app-settings/<app-id>/settings.json` and never rewrites a persisted
default-provider selection. With the daemon stopped or with `deploy -restart never`, the
on-disk path above still applies: those packages become visible at the next start. (Host and
simulator evidence for the live install/remove path and the Apps page is recorded in
[VERIFICATION.md](VERIFICATION.md#verified-only-on-the-simulator-or-host).)

`app start` on a running app delivers an invocation instead of spawning a second process; every
app is a singleton. A launch while the existing run is stopping is refused with
`FAILED_PRECONDITION`.

## Terminal installer

`installer/` is a separate host Go module (`capsulad/installer`) for the cross-platform
terminal installer. It is never built into a device image: `make installer` builds
`build/installer/capsulad-installer` for the host and `make test-installer` runs its fake-device
and in-process TLS suites. The installer talks to stock over ADB and Alpine over SSH, discovers
the platform, streams a pre-change backup, deploys a release bundle (which must carry
`capsulad-cli`) detached, then configures credentials, Wi-Fi, first-party apps and Marusia. Its
release manifest, artifact layout, security model and limits are in
[installer/README.md](../installer/README.md).

## Deployment bundles

`make deploy-bundle` writes `build/deploy-bundle/` and `build/deploy-bundle.tar.gz` from the
current build outputs. Assembly never compiles or packages an app: it copies the ready-made
`<id>-<version>.tar.gz` archives from `build/apps` and fails, naming the target to run, when a
staged package directory has no archive. Build the app artifacts on the build host first when
they belong in the bundle. The bundle contains host-targeted binaries unless you built with
`GOOS`/`GOARCH` and `NATIVE_TARGET` for the device: a host bundle is for simulator work, and
installing it on the Capsula Mini fails the daemon's self-check (`-version` cannot execute
there). `BUNDLE_CLI=0` opts into a CLI-free device bundle; the default (`BUNDLE_CLI=1`) keeps
the documented adb flow. The target is rebuilt from an empty directory, so changing the mode
cannot leave a CLI from a previous bundle in the output.

Release core bundles carry no app archives: `tools/release.sh core` and `tools/release.sh apps`
populate the separate core and app channels, and the installer fetches them independently. The
development `make deploy-bundle` helper can still include `apps/*.tar.gz`, but it only copies
ready-made archives. It refuses to assemble while `build/apps` still holds a staged directory or
archive for the retired `org.capsulad.radio.tuner` companion, printing the `rm -rf` cleanup
instead of shipping it; a fresh bundle never stages that package.

```text
capsulad                    daemon binary
capsulad-cli                CLI binary (omitted with BUNDLE_CLI=0)
lib/                        native runtime, metadata and headers
apps/*.tar.gz               application packages
migration/                  ordered POSIX-shell data migrations (from deploy/migrations/)
boot/S99capsulad.sh         stock service
boot/S99sysmon.sh           stock rcS dispatcher
```

`make deploy-bundle`, `make installer-artifacts` and `tools/release.sh core` automatically stage
ordered migrations from `deploy/migrations/` (`*.sh` scripts and/or `<name>/migrate.sh`
directories) into `migration/`, together with a generated `migration/migrate.sh` compatibility
dispatcher so `v1.1.0` deployers delegate to the newly installed `capsulad-cli migrate run`.
Override the source directory with `MIGRATIONS_DIR=DIR` / `--migrations-dir DIR`, or omit
migrations with `MIGRATIONS_DIR=` / `--no-migrations`.

`lib/` carries regular files only: the real runtime library (`libcapsulad.so.1.0.0` on the
device), `capsulad-native.json` and any host extras. `make deploy-bundle` copies regular files
and never dereferences the build tree's `libcapsulad.so -> libcapsulad.so.1 -> libcapsulad.so.1.0.0`
links, so one library is 4 MiB in the bundle instead of 12 MiB. The deployer rebuilds the ABI
layout after installing the files: it reads `library` from the installed `capsulad-native.json`,
links that SONAME to the matching `libcapsulad.so.1.0.0`, and links `libcapsulad.so` to the
SONAME, relative to the lib directory, refusing an absolute or escaping target and leaving a
conflicting regular file alone with a warning. A hand-assembled bundle follows the same rule —
ship the real file, not the links — and the preflight resolves the declared library from the
bundle's regular files or from the installed layout. A runtime file whose installed copy is
byte-identical is skipped rather than rewritten, so redeploying an unchanged runtime needs no
free space on the data partition and cannot fail there.

### Official core updates

On a supported managed board, `capsulad-cli update check` queries the official
release channel using the running daemon's platform and version. `update apply
VERSION` explicitly pins the currently offered upgrade; `update status` reads
durable progress. Unknown development versions, unsupported boards, unavailable
channels and downgrades are refused. The equivalent Settings control requires a
browser session, CSRF proof and explicit confirmation.
The core publisher refuses to replace a previously published version. Apply
rechecks that the confirmed version is still offered, then downloads exactly the
size and SHA-256 pinned by that manifest. Version pinning therefore identifies
the immutable published release, while the digest detects changed or incomplete
artifact bytes; neither check independently authenticates the publisher beyond
the official GitHub channel.


Acceptance starts a detached copy of the installed CLI on `/tmp` tmpfs; it is
not success. One cross-process lock covers download and deployment. The release
manifest pins the bounded archive and its digest, and staging checks available
space for the archive, extracted bundle and rollback reserve before stopping the
daemon. The existing `deploy -restart always` transaction applies the archive
and performs its normal health and rollback checks. A release bundle may carry
ordered migrations in `migration/`; the deploy transaction runs each unapplied
migration in name order with the daemon stopped, exports the running version and
the requested release as `CAPSULAD_FROM_VERSION`/`CAPSULAD_TO_VERSION` (plus
`CAPSULAD_MIGRATION_NAME` and `CAPSULAD_MIGRATION_SHA256`), records each
succeeded `(name, sha256)` in `<data-dir>/migrations.applied`, and appends its
output to the update log. Success is recorded only
after the running daemon reports the requested version. Status survives daemon
restarts; an interrupted worker is reported as failed. Inspect
`<data-dir>/update.log` and any retained staging directory before retrying a
failed or uncertain deployment.

The CLI uses the managed `<data-dir>/run/hal.sock`; a different `-socket`
override is rejected. `update check`, `update apply VERSION`, and `update status`
return JSON. Apply starts work asynchronously. The archive and extracted tree
share tmpfs with the copied CLI and compressed rollback backup: free space is
measured after copying the helper, then reserved for the download plus estimated
extraction and backup before deployment's own preflight.
For an official update that changes `lib/`, the deployer also snapshots the
existing runtime tree outside the data filesystem before stopping the daemon.
The snapshot is bounded by the deployment file, total-byte and entry limits;
insufficient staging space or unsupported special files refuse the update.
Rollback restores that tree, including symbolic links, before restarting the
previous daemon. A failed restoration retains the snapshot for recovery.

The session-only browser API is `GET /api/update/check` (`current`, `latest`,
`available`), `POST /api/update/apply` with JSON `{"version":"…","confirm":true}`,
and `GET /api/update/status`. The latter returns `state`, optional `version`
and `error`, and `updated_at`. States are `idle`, `starting`, `downloading`,
`deploying`, `succeeded`, and `failed`; HTTP 202 means only that a worker was
started. Errors are JSON objects with an `error` string.

### Install from release assets without the installer

Use this procedure when the owner authorizes you to install capsulad for them.
It assumes the speaker already runs supported firmware; it does not jailbreak
or flash the device.

1. **Identify the target.** Use `adb devices -l` and pin the serial with
   `adb -s SERIAL` on jailbroken stock firmware. Prefer USB so a Wi-Fi interruption
   does not also cut off recovery access. On Alpine, use root SSH and verify the host
   key before trusting it. Check `id -u` for root, and confirm the speaker's model,
   identity and firmware using `/etc/os-release`, `/proc/device-tree/compatible`
   and `uname -m`. See [the installer's discovery and backup steps](../installer/README.md#what-the-interface-does)
   for identity sources and platform checks, including how to distinguish Fat
   Capsula from a Rockchip Mini. Stop if the target is unconfirmed or unsupported.
2. **Get the matching release bundle.** From the
   [latest core release](https://github.com/m4l3vich/capsulad/releases/latest),
   download `release.json`. Under `firmwares`, select the detected platform:
   `mini-rockchip-stock`, `mini-amlogic-stock`, `fat-rockchip-stock`, or `mini-amlogic-alpine`.
   Download its `bundle.path` from that same release tag and verify the archive
   against `bundle.sha256` before extracting it. Use the `capsulad-cli` inside
   that bundle, not a local build or the CLI from another release.
3. **Back up and stage.** On stock, stream the vendor userspace backup to the
   host before changing the device. Use the paths in the installer's
   **Discovery and backup** step above; check the transfer succeeded and the
   archive is readable before proceeding. If replacing an existing install,
   also back up its capsulad state off-device. Extract the verified bundle on
   the host, then push the extracted directory with `adb -s SERIAL push` or
   copy it over verified SSH (for example with `scp -r`) into a fresh root-only
   staging directory under `/tmp` on the speaker, never into the data directory.
4. **Validate and deploy.** Run the commands below in the root device shell.
   Set `bundle` to the absolute path of the staged directory, `platform` to the
   detected manifest key, and `data_dir` to `/data/capsulad` on stock or
   `/var/lib/capsulad` on Alpine (keep the existing data directory if customized).
   Do not treat a legacy `/data/capsdemo` layout as a fresh install: review the
   `-migrate-capsdemo` procedure under [Manual deployment](#manual-deployment).
   For a v1.0.0 upgrade, follow the
   [credential migration procedure](../installer/README.md#upgrading-from-v100).

   ```sh
   chmod 0755 "$bundle/capsulad-cli"
   "$bundle/capsulad-cli" -data-dir "$data_dir" deploy "$bundle" \
     -platform "$platform" -staging /run -timeout 180s -dry-run
   ```

   Only proceed if validation succeeds. On a fresh install, initialize the admin
   password and certificate **before** starting the daemon. Run
   `"$bundle/capsulad-cli" -data-dir "$data_dir" auth init -hostname "$web_host" -password-stdin`
   with the password supplied privately on stdin and `web_host` set to the DNS name
   the owner will use. For access by a known IP, include `-ip` with that IP so the
   certificate covers it. Do not log the password or put it in command arguments.
   Preserve existing credentials unless the owner requested a change.

   Rerun the deploy command without `-dry-run`, with `umask 022`. If stopping the
   daemon can drop the connection (especially over network ADB), run that command
   in the [detached deployment script](#over-adb) and check its logged exit status
   after reconnecting. Never retry while the previous deployment might still be running.
5. **Verify and hand off.** Reconfirm the speaker identity after reconnecting.
   Check the installed version and health:

   ```sh
   "$data_dir/capsulad" -version
   "$data_dir/capsulad" -health -socket "$data_dir/run/hal.sock"
   ```

   Check the web UI at `https://HOST:8443/` using a reachable name or IP covered by
   the certificate. Use `"$data_dir/capsulad-cli" -data-dir "$data_dir" cert status`
   to check the certificate names and fingerprint. If Wi-Fi setup is needed and the
   owner authorized it, use the installed CLI's `wifi scan`, `wifi connect` and
   `wifi status` commands; send secured-network passwords on stdin and wait for a
   connected state with an IP. Report what actually worked, including the version,
   the web UI address if reachable, and the backup location. Keep recovery files
   on a failed or uncertain deployment; remove temporary staged files after success.

### Manual deployment


`capsulad-cli deploy PATH [-init-script PATH] [-restart auto|always|never] [-dry-run]
[-staging DIR] [-timeout DURATION]` accepts that directory or the tarball. `capsulad-cli`
itself is optional in a device bundle: the running CLI installs a daemon without
installing a copy of itself, and `BUNDLE_CLI=0` assembles such a bundle. Because the CLI is
then not a build prerequisite either, a CLI-free bundle can be assembled from the daemon and
app outputs alone. Flags:

- `-dry-run` stages and validates the bundle and prints the plan; nothing durable changes.
- `-init-script` selects the boot service (stock default `/etc/init.d/S99capsulad.sh`; Alpine uses `/etc/init.d/capsulad`).
- `-restart auto` (default) restarts when the bundle carries a daemon, `lib/`, apps or
  migrations. `always` restarts unconditionally. `never` installs without stopping or restarting
  the daemon and without installing the boot hook; replacing the daemon binary is refused while a
  daemon still answers on the framework socket (stop it first, or use `auto`), and a daemon
  that is already stopped stays stopped until `S99capsulad.sh start` or the next boot. A
  bundle with migrations requires a restart (`never` is refused) because the scripts must run
  with the daemon stopped.
- `-staging DIR` puts staging below `DIR`; the default is the operating system temporary
  directory (`/tmp/capsulad-deploy-*`). Staging inside `<data-dir>` is always rejected.
  Symlinks are resolved before the check, and staging on the data *filesystem* is allowed
  only when it can hold the largest staged tree beside both reserves (128 MiB unpacked +
  26 MiB + 8 MiB). A host or simulator data directory on one big volume therefore keeps
  working; the 78.5 MiB device partition never qualifies, and `/tmp` is a separate tmpfs on
  the Capsula Mini anyway.
- `-migration-from-version` and `-migration-to-version` are exported to
  bundle migrations as `CAPSULAD_FROM_VERSION` and `CAPSULAD_TO_VERSION`;
  `update apply` fills them from the running daemon and the requested release.
  A manual deployment without them gets neither variable.
- `-timeout` bounds the health gate (default 45 s).
  Boot-service stop and restart each have a separate 90 s deadline. A timed-out
  hook may have left children running, so the installer reports an uncertain
  state and retains recovery backups rather than racing them with rollback.
  Inspect the device and its watchdog owner before retrying.

Nothing is staged inside `<data-dir>`. The 78.5 MiB data partition already holds the ~40 MiB
daemon, so a second copy of it does not fit: an archive bundle is unpacked into staging, the
replaced binaries are backed up there compressed, and `<data-dir>` only ever holds one copy
of each binary. An archive preflight requires the unpacked tree (about twice the archive
size) plus a 26 MiB reserve for the compressed backup on the staging filesystem; the
operator's archive itself stays where it was, and a directory bundle is inspected in place
and skips the preflight. A second preflight, run before the daemon is stopped, requires
enough free space on `<data-dir>` for the binary writes that cannot free their own space —
the full staged CLI size when the running executable *is* the installed CLI, and the
difference between the staged and installed daemon — plus an 8 MiB reserve.

The steps, in order:

1. Unpack and validate the whole bundle. Top-level entries other than the six above (and
   macOS `._*` metadata) are reported and ignored; `apps/` accepts only `.tar.gz`/`.tgz`.
   `lib/` must contain regular files only, and `migration/` must contain one or more valid
   POSIX-shell migrations (`*.sh` or `<name>/migrate.sh`, or a legacy single `migrate.sh`),
   each validated with `sh -n`.
2. Check each incoming app's `[native_sdk]` requirement against the runtime the deployment
   would leave installed: the bundle's own `lib/`, otherwise `<data-dir>/lib`.
3. Prove the staged daemon runs here and prints `capsulad …` from `-version`; validate the
   boot hook with `sh -n`. The bundle's own file is probed in place (its mode is raised to
   executable when needed), not copied again.
4. Check the data filesystem can take the binary writes (see above), then, when a restart is
   scheduled, stop the daemon with `<init-script> stop` and verify it: a daemon that still
   answers on the socket, or whose `run/capsulad.pid` still names a live process, fails the
   deployment before anything is installed. Without a restart (`-restart never`) live runs of
   the apps this bundle replaces are stopped instead, and the deployment refuses to continue
   if one stays alive.
5. Install or update packages, replace managed files in `<data-dir>/lib` (each file
   written beside its target and renamed) — with the daemon stopped, so a selected provider
   app is replaced without a stop-for-restart round trip.
6. On stock, preserve the exact existing vendor supervisor, then install the
   canonical service and the pre-listed `S99sysmon.sh` dispatcher with transient
   rollback copies. The Bluetooth hook is not replaced. Overlay files are
   copied in place because renaming a lower-layer file can fail with `EINVAL`.
7. Replace `capsulad-cli` when the bundle carries it, then `capsulad`. A staged file on the
   target filesystem is renamed into place, and the replaced binary is kept as `<name>.prev`.
   A staged file elsewhere (the normal case, since staging is on the temporary filesystem)
   cannot be renamed: the replaced binary is compressed into staging (~25 MiB for the 40 MiB
   daemon), the target is removed to release its space, the staged bytes are written directly
   to the target path and chmodded 0755. No sibling copy of the new binary is ever created on
   `/data`. A staged file inside the staging tree is deleted once it is written; a directory
   bundle is left alone unless it shares the target filesystem, where the rename consumes its
   entry — rebuild the bundle before repeating that path.
   If the bundle carries `migration/`, run each unapplied migration in lexicographical name
   order through `/bin/sh` now, with the data directory as its working directory and
   `CAPSULAD_DATA_DIR`, `CAPSULAD_PLATFORM`, `CAPSULAD_MIGRATION_NAME` and
   `CAPSULAD_MIGRATION_SHA256` in its environment. Already-applied `(name, sha256)` pairs in
   `<data-dir>/migrations.applied` are skipped; each completed step is recorded atomically
   before moving on. The installed stack is in place and the daemon is still stopped. A
   non-zero exit aborts the deployment, restores the replaced files and restarts the previous
   stack; the failed script is not recorded and its own data changes are not reverted, so
   migrations must be idempotent or self-recovering. The timeout is 5 minutes per script.
8. Run `<init-script> restart` with `CAPSULAD_DATA_DIR` exported, then poll
   `capsulad -health -socket <socket>` until it exits 0 (exit 2 falls back to a framework
   API probe).
9. On success, remove the transient backups. On failure, restore the replaced binaries and
   boot hook and restart the previous stack (package installs are not reverted); report the
   original failure and any step that could not be undone. Hook stdout and
   stderr go directly to the installer output; the error also includes new
   boot-log records, not earlier boot history. A first install has
   no previous daemon to health-check; restoring a vendor hook does not by itself prove
   that the vendor assistant is healthy. If a compressed backup cannot be restored, the
   staging tree is kept and the error names the backup: it is the only remaining copy.
   On Fat Capsule, if a first-install hook succeeded but the CLI health gate
   then fails, deployment first asks that hook to stop the daemon, hand the
   watchdog back and restore/start the vendor chain. Only after that succeeds
   does it restore the original boot hook; no disabled marker is created.
   Custom hooks must redirect or detach long-lived children's standard streams;
   otherwise a child can keep the installer's transport open after the hook
   exits. The CLI does not close a child's output pipe to force completion.

With `-rearm-startup-cue`, the deployer saves and clears
`<data-dir>/startup-sound.played` only after its authoritative free-space and
binary-activation gates succeed, and restores the previous marker (or its
absence) on rollback. The installer opts in only when the bundled CLI advertises
the flag, so an older bundle never writes that marker. Because the legacy
`/data/capsdemo` tree is moved before activation, the saved marker is the one
the moved tree carried.

A bundle without `capsulad`, `capsulad-cli`, `lib/`, `apps/` or a boot service
is rejected as having no actionable payload. A stock boot payload requires both
stock boot files; old bundle shapes are refused. On supported stock firmware
with a reviewed legacy `/data/capsdemo` and `S99btctl.sh` layout, the installer passes
`deploy -migrate-capsdemo` to the current device CLI. For manual deployment,
first take an off-device backup and run the new CLI from staging, with
`-data-dir /data/capsulad`, the canonical stock core bundle (no app archives),
and `deploy -platform <matching-stock-platform> -migrate-capsdemo`. The old and new roots
are never merged. See the [installer guide](../installer/README.md#upgrading-datacapsdemo-on-stock-firmware)
for the watchdog handover, rollback and unsupported layouts.

### CLI-free bundles

`make deploy-bundle BUNDLE_CLI=0` writes the same layout without `capsulad-cli`. Build the
daemon and the device CLI (`make daemon GOOS=linux GOARCH=arm64`, or the full cross recipe
above for the native runtime), assemble, then push the CLI to `/tmp`:

```sh
make daemon GOOS=linux GOARCH=arm64
make deploy-bundle BUNDLE_CLI=0 GOOS=linux GOARCH=arm64 \
  NATIVE_TARGET=aarch64-unknown-linux-gnu
adb -s <device> push build/bin/capsulad-cli /tmp/capsulad-cli
adb -s <device> push build/deploy-bundle /tmp/capsulad-bundle
adb -s <device> shell chmod 0755 /tmp/capsulad-cli
adb -s <device> shell /tmp/capsulad-cli -data-dir /data/capsulad \
  deploy /tmp/capsulad-bundle -timeout 60s
```

The example assumes `build/lib` came from the cross recipe above; pass `BUNDLE_NATIVE=0` only
for a deliberately static/script-only bundle.

The pushed CLI is not installed: it lives on the tmpfs, consumes no `/data` blocks, and
disappears on reboot. The deployer only replaces files the bundle carries, so an already
installed `<data-dir>/capsulad-cli` is neither removed nor updated by a CLI-free bundle; it
remains the device's recovery copy but must be refreshed deliberately when the CLI changes.
A board without an installed CLI needs the `/tmp` push again after every reboot before the
next deploy or recovery. Do not run the CLI from `/data` while the same deployment replaces
it; run the pushed `/tmp` copy as above. An interrupted deployment is recovered exactly as
under [Over adb](#over-adb) (`S99capsulad.sh start` and the installed-binary check); a CLI-free
bundle changes where the operator runs the CLI, not the rollback path.

Storage tradeoff: a CLI-free bundle removes the CLI's bytes from the tarball and from the
deployment write path, and removes the CLI-sized pre-deploy free-space requirement. It
reclaims `/data` only when no CLI is installed there (the pushed `/tmp` flow above); a
separately installed recovery CLI keeps consuming its own space and is not deleted. The saving
is the CLI binary's own size in the tarball and the pre-deploy free-space check.

### Over adb

The normal device flow does not need a copy of the CLI in `/data` and does not unpack the
bundle there:

```sh
# Build for the device, then assemble the bundle on the build host.
adb -s <device> push build/linux-arm64/<build>/bundle /tmp/capsulad-bundle
adb shell /tmp/capsulad-bundle/capsulad-cli -data-dir /data/capsulad \
  deploy /tmp/capsulad-bundle -timeout 60s
adb shell /data/capsulad/capsulad -health -socket /data/capsulad/run/hal.sock
```

The bundle may be pushed as a directory or as the `.tar.gz`; a directory avoids a second
unpacked copy in the tmpfs. **Run the deployment detached when the daemon owns the network
interface.** On the Rockchip stock board the daemon owns the Wi-Fi station, so `deploy` stopping
it drops the link, which can kill an attached `adb shell` mid-deployment after the old daemon was
stopped and the binaries swapped but before the restart, leaving the board with no running
daemon. `nohup ... &` is not enough (the shell's process group is killed); use a script and the
init helper:

```sh
# /tmp/deploy.sh
umask 022
/tmp/capsulad-bundle/capsulad-cli -data-dir /data/capsulad deploy /tmp/capsulad-bundle \
  -staging /run -timeout 180s > /tmp/deploy.log 2>&1
echo "exit=$?" >> /tmp/deploy.log
```
```sh
adb shell chmod +x /tmp/deploy.sh
adb shell start-stop-daemon -S -b -x /tmp/deploy.sh
# reconnect when the link returns, then read /tmp/deploy.log and the health gate
```
Keep `umask 022` for the service launch. The stock mount-namespace helper creates
app-visible directory components under the inherited umask; a restart under `077`
can pass daemon health while leaving apps unable to traverse those directories.
Verify the expected app runs reach `APP_READY` after the restart.

If a deployment is cut off between `stopped the daemon` and `restarted`, start the stack with
`/etc/init.d/S99capsulad.sh start` (never by running the daemon by hand) and check the installed
binary's md5 before retrying. Staging defaults to `/tmp/capsulad-deploy-*`; the bundle itself
can live on `/run` when vendor files consume `/tmp`. Run the CLI from the pushed bundle so
the installed `/data/capsulad/capsulad-cli` is not the executable being replaced. Keep a host
rollback copy of `capsulad` and `capsulad-cli` (`adb pull`) until the health gate and the
app/web checks pass; a reset during the direct daemon write can leave a truncated target.

### The watchdog window

`capsulad` owns `/dev/watchdog` while it runs and feeds it **only while the output loop keeps
stepping**. Both the keepalive cadence and the gate are derived from the interval the driver
actually reports (`WDIOC_GETTIMEOUT`): the cadence is a third of it, capped at 2 s, and the stall
window is half of it, capped at 10 s, so both stay strictly inside the timer the hardware runs —
a fixed window would either miss a short timer or reset a long one. A driver that reports nothing
falls back to the profile's declared interval and the state says so. If the output loop stops
completing steps, or a keepalive write fails, the supervisor stops feeding and leaves the armed
timer to reset the board. A live goroutine is not liveness — this is the case the hardware timer
exists for. Opening the device arms the timer, so the supervisor writes a keepalive before it
returns from the open. The loop then ticks at that same derived cadence — for a timer shorter than
the 500 ms probe interval it wakes faster than the probe cadence instead of rounding the keepalive
up to it — so the effective keepalive period is the cadence itself.

On this kernel the timer cannot be disarmed at all: the magic close (`'V'`) is ignored and
`WDIOC_SETOPTIONS(WDIOS_DISABLECARD)` returns `ENOTTY`. That is
`profile.Watchdog.Nowayout: true`, and it means `Close` is not a stop button. A graceful stop
(`SIGTERM`, `S99capsulad.sh stop`) therefore hands the descriptor to a detached BusyBox `sh`
feeder (`run/watchdog.feeder`, `run/watchdog.handback`) instead of closing it.

The release rule is deliberately conservative and does not depend on that field: a close is only
proven to stop the timer on a driver measured to honour the magic close, and `Nowayout` records a
measured fact rather than a guess. Any driver whose disarm semantics are unmeasured — Amlogic
stock, until someone measures it — is handed off as well, so a wrong guess can never reset the
board during a planned restart or deployment. `Close` is used only when the platform exposes no
descriptor to transfer, and the outcome is reported as it is: `closed; the hardware timer is
disarmed`, or `closed, but this driver ignores the magic close; the timer is still armed and the
board will reset`. The same honesty applies to a failed handoff or close: the state goes
`healthy=false` and the detail says the board will reset instead of claiming a release happened.

The feeder writes a keepalive every 2 s for at most `feederWindow` (5 min), then stops feeding
and exits. That bound is deliberate, not a bug: a planned stop does not leave the speaker running
indefinitely — with no daemon back within the window, the armed timer expires and the board
resets, into a fresh boot that the boot service owns. The feeder runs `/bin/sh`, never a capsulad
image, so it pins no inode on `/data`; a feeder left by an older release is a copy of that daemon
and pins its 40 MiB inode.

`S99capsulad.sh start` asks the feeder for the timer back before it launches the daemon, and the
daemon asks again before its first `open`, so the boot service never starts into an `EBUSY`
open. `disable` and the vendor fallback release the feeder before starting the vendor chain,
which then owns the timer again.

The release is ordered, not best-effort. `disarm` is idempotent *and blocking*: the first caller
performs the release and every other caller waits for it, and the daemon's shutdown calls
`disarm` and then waits for the supervisor goroutine, so the process cannot exit between spawning
a feeder and that feeder existing. An open that completes after the supervisor was released is
handed off the same way instead of being stored as an armed timer nobody feeds. Within the daemon
the paths are serialized: a release stops the loop from opening or feeding any further, and it
runs exactly once with every other caller waiting on it, so the device never has two owners inside
this process.

Deployment ordering: `deploy` first compresses the replaced binary into staging while the
feeder is still feeding, then asks it to hand the timer back (a shell feeder pins nothing and
is skipped; a daemon-copy feeder is asked), waits for `run/watchdog.feeder` to disappear — which
is what releases the replaced inode's space — and removes the marker. So the gzip does not
consume the window; only removing the old file, writing the new binary and restarting do, and
whatever owner arms the device next has the remaining armed timeout (~21 s) to do it. If the
feeder is still there after the wait, the deployment aborts before removing the daemon (its
space is pinned, so the write could not succeed), drops the useless backup and restarts the
previous stack. A same-filesystem rename lands instantly; the cross-filesystem write is the
slow part, and a watchdog reset during it leaves a truncated target. Re-run the deployment
after the board reboots rather than assuming the binary is complete.

Operating consequences:

- `S99capsulad.sh stop` alone does not leave the speaker running indefinitely. The feeder covers a
  restart, an upgrade and a short inspection window (5 min); after that the board resets. To
  take the framework out of service, run `disable`, which releases the feeder and gives the
  timer back to the vendor chain.
- Never `kill -9` a feeder: on a nowayout timer the last feeder is the only thing keeping the
  board alive, and killing it is the reset path. `capsulad stop`, `S99capsulad.sh` and the deploy
  tool all use the handback marker instead. `supersedeVendor` skips any process whose argv
  carries `capsulad-watchdog-feeder` (or the older `__capsulad_watchdog_feeder`) and asks it
  to release rather than signalling it.
- `run/watchdog.feeder` is on the persistent partition, so it survives a reboot or a hard kill.
  A file whose pid is gone (or whose pid now belongs to another process) is stale: the daemon,
  the boot script and the deploy tool clear it instead of waiting for a handback that cannot
  arrive.
- `-watchdog off` leaves the timer entirely to the vendor agent; `-watchdog /path` arms a
  different device. Both are diagnostic switches, not a supported deployment mode.

## Device layout and boot hook

```text
/data/capsulad/capsulad
/data/capsulad/capsulad-cli
/data/capsulad/lib/               libcapsulad.so.1.0.0, capsulad-native.json, script hosts, include/
/data/capsulad/apps/<app_id>/
/data/capsulad/assets/
/data/capsulad/run/hal.sock
/data/capsulad/security/
/data/capsulad/capsulad.log       ERROR records with their preceding context (500 KiB cap; older logs rotate to /tmp/capsulad-logs, 2 MiB total)
/etc/init.d/S99capsulad.sh
/etc/init.d/S99sysmon.sh          pre-listed dispatcher
```

The hook prepares state, pins the Bluetooth UART IRQ, retires/restores the vendor assistant
scripts, starts the daemon, gates on `capsulad -health`, and falls back to the vendor chain.
`S99capsulad.sh disable` stops the daemon and starts the preserved vendor
supervisor; `enable` resumes the framework. The dispatcher name is required:
`rcS` expands `/etc/init.d/S??*` before the `/data` overlay pivot.

## Simulator

```sh
make
mkdir -p build/demo
./build/bin/capsulad-cli -data-dir build/demo auth init -hostname localhost -ip 127.0.0.1
./build/bin/capsulad -platform simulator -data-dir build/demo \
  -dev-admin build/demo/run/dev.sock
```

`auth init` creates the certificate and sets an admin password (printed once when
generated); open `https://127.0.0.1:8443/`. Without `-dev-admin`, the
simulator accepts no injected input.

```sh
./build/bin/capsulad-cli -data-dir build/demo status
./build/bin/capsulad-cli -data-dir build/demo dev state
./build/bin/capsulad-cli -data-dir build/demo dev key play_pause true
./build/bin/capsulad-cli -data-dir build/demo dev gesture swipe_left end
./build/bin/capsulad-cli -data-dir build/demo dev wakeword
./build/bin/capsulad-cli -data-dir build/demo media list
./build/bin/capsulad -health -socket build/demo/run/hal.sock
```

Useful `capsulad` flags: `-platform`, `-data-dir`, `-socket`, `-web-addr` (empty
disables the UI), `-native-lib-dir`, `-sandbox auto|namespaces|mountns|uid|none`,
`-single-app <app-id>`, `-dev-admin`, `-mem-limit-mb` (default 80 MiB soft heap), `-output-trace`,
`-wakeword-trace`, `-watchdog`, `-log-file`, `-log-archive-dir`, `-log-errors-to-disk`,
`-log-error-context N` (default 20; 0 writes error lines only).

The daemon keeps every log record (all severities, including app `stdout`/`stderr`) in a
6000-record in-memory ring and writes only `ERROR` records to `<data-dir>/capsulad.log` (or
`-log-file`), so routine records do not wear the flash, each preceded by up to 20 of the in-memory records logged just before it that are not already in the file (original order, timestamps and severity; at most 4 KiB per error, and a 16 KiB budget refilled at 4 KiB per minute, so at most about 5.6 MiB of context per day under a continuous error storm; when the budget is spent the file says `context omitted: budget exhausted` once and error lines continue alone). An error from an app carries
framework records and that app's own records only; a framework error carries everything,
including app output, since an app's activity is often the cause. An error and its context are
one write, so rotation never separates them, and context gives way to the error when the writer
queue is short of room. `-log-error-context=0` writes error lines only. When the hardware
watchdog stops being fed, the reason is recorded on a separate bounded critical path: the writer
writes it after the records accepted before it, then requests one `fsync`, even if the ordinary
queue is full. Context is included when that queue has room. The supervisor never waits for the
disk, so persistence before the hardware reset is not guaranteed. `-log-errors-to-disk=false` opens no
log file or archive at all. File writes happen on one writer goroutine, in record order, outside the
lock every logger takes; at most 256 ordinary records wait for it (plus one critical record on its
own slot), and if the flash stalls beyond that the writer appends a `logbus` WARN line with the
number of records it could not write. An orderly
shutdown drains the queue (bounded at 5 s). Each app run's `stdout` and `stderr` together are
limited to a burst of 200 lines and 20 lines/s, with one `supervisor` WARN summary of the
suppressed lines at most every 10 s, so a print loop cannot cycle the ring in seconds; identical
consecutive records within 10 s are collapsed into `last message repeated N times: …` (the summary
keeps the record's severity, so a collapsed run of `ERROR`s leaves the first record and the count
in the file). Read the full log from the running daemon with
`capsulad-cli -data-dir DIR logs [-app ID] [-n N] [-timeout D]` (the `DiagnosticsService.WatchLogs`
stream, which the Web UI log view also uses); it does not survive a daemon restart.

Build provenance verification always uses the fixed HTTPS origin
`https://capsulad-provenance.vercel.app`; there is no flag, environment variable or data-directory
file that changes or disables it. The daemon and the CLI compile in the same origin. The only
online check is the one made while a package is installed; Web snapshots and
`GetBinaryProvenance` read the persisted receipt.

`-single-app <app-id>` is a launch policy for a dedicated speaker deployment: the daemon
starts that application at boot — even when its manifest does not set `start_on_boot` or
`background` — and starts no other application, including selected providers,
framework-owned compiled-in helpers and other `background` apps. `Launch` of any other app
is refused. The Web UI and MCP surface keep their normal defaults; pass an empty
`-web-addr` to exclude them deliberately. Stop keeps the normal rule — a selected
provider restarts, an unselected app stays stopped — and the app's own
`restart_on_failure` contract still applies. An unknown ID fails startup instead of
serving an empty device.

Platform selection:

| `-platform` | Backend | Notes |
|---|---|---|
| `simulator` (default) | in-memory simulator | neutral `profile.Simulator`: no device paths or watchdog |
| `mini-rockchip-stock` (alias `rockchip`) | RK3308 stock backend | hardware profile; the stock watchdog opener is wired by `cmd/capsulad` |
| `mini-amlogic-stock` | Amlogic A113X stock backend | stock Buildroot, glibc 2.28; the clock panel's vendor ABI is unrecovered and reports `UNVERIFIED` |
| `mini-amlogic-alpine` | Amlogic A113X Alpine backend | Alpine, musl; the panel and ring are probed, not assumed |
| `fat-rockchip-stock` | Fat Capsula stock backend | RK3308 `rockchip,rk3308-evb-dmic-pdm-v13`, jailbroken stock only, glibc 2.33; no Alpine path, segment display or mic GPIO gate; Capsule-14 switch, touch and LED mappings are operator-observed, assumed on hardware-matched Capsule-15 but unverified there |

Any other `-platform` value fails with `unknown platform ... (simulator, mini-rockchip-stock,
mini-amlogic-stock, mini-amlogic-alpine)`. See [Amlogic A113X targets](#amlogic-a113x-targets) for the
cross-build and boot-hook details.

## Tests

```sh
make test              # all production Go modules (including Hardware Test), SDKs, C++ and installer
make test-race         # root Go module with -race
make test-tools        # deploy bundle and touch-evidence collector with fake devices
make test-installer    # the nested installer module (host tool; no device or network)
make test-sdk          # ABI check, Go binding, Rust binding, native crate, C++ header compile
make test-marusia      # the apps/marusia module's tests from the repository root
make test-cadence      # the apps/cadence module: wire goldens, websocket framing, Opus, turn engine, announcements, enrollment, settings
make test-opencapsula  # the nested apps/opencapsula Go module
make test-radio        # the nested apps/radio Go module (stations, media, streaming)
make test-homeassistant # the nested apps/homeassistant Go module
make test-airplay      # the nested apps/airplay Go module (protocol, codecs, session)
```

`make test-cadence` needs no daemon, device or Cadence server: it decodes the upstream
`cadence.v2` golden frames as interoperability vectors, runs an in-process websocket peer and a
fake-codec turn and announcement state machine, exercises the enrollment exchange and its
compare-and-swap token write against fakes, and performs one real libopus encode/decode round
trip. The Opus test skips with a clear message when the host has no libopus; the device loads
`libopus.so.0` at run time, so the app has no link-time codec dependency.

`make test-airplay` needs neither a daemon nor a device: the protocol layers are pure Go and the
one end-to-end session test drives the receiver over in-memory transports. Its ALAC fixtures were
produced by ffmpeg and are checked in with their reference PCM, so the decoder is verified against
a real encoder rather than against itself.

`make test-apps` runs the Node and CPython script-app tests and the interpreter host checks.
Run the app Go modules with `make test` or their individual targets:

```sh
make test-apps         # Simon, Soundboard, PA and interpreter host checks
make test-interpreter  # C host checks and MicroPython prelude under CPython
make test-simon        # node --test apps/simon/test/*.test.mjs
make test-pa           # python3 apps/pa/tests/test_wav.py and test_app.py
make test-hardwaretest # the nested apps/hardwaretest Go module
```

`test-interpreter` needs no built interpreter: it compiles the C path, file and terminal-event
checks and runs the MicroPython prelude under CPython. The prelude checks timer registration,
the 16-callback cap, cancellation during a pass, clock safety, exception isolation, the poll
bound and stop-on-return.

`test-simon` loads the shipped `main.js` into a fake QuickJS host and asserts the app's
observable requests, ring/segment frames, exact packaged per-colour tone PCM, RIFF
boundary/padding regressions, input ordering and terminal cleanup; a packaging test runs
`build.sh` with `PACKAGE=0` and checks the staged `audio/` tree byte-for-byte. `test-pa`
exercises the shipped script's WAV
parser and protobuf helpers under CPython. `test-radio` is the app's own Go suite: station
grammar and selection, settings application, media snapshots, chunk sizing, idle accounting,
session ownership and the stream package's framing, ICY stripping, redirects, playlists and
codec detection. It contacts no network and needs no daemon.

The simulator end-to-end run lives with its app and needs `make capsulad capsulad-cli`,
`make native` and `make interpreter-micropython` first:

```sh
sh apps/pa/tests/e2e.sh        # install, boot, play, rejections and cancellation for the PA service
```

It uses a test-only caller (`apps/pa/tests/caller`) that is never installed on a device.

`make test` does not run the interpreters or device backends. Focused commands:

```sh
go test -ldflags '-linkmode=external' ./internal/routing ./internal/presentations
go test -race -ldflags '-linkmode=external' ./internal/daemon ./internal/audio
go test -run 'TestDumbAssistant|TestSupervisor' ./internal/daemon
(cd sdk/go && CGO_ENABLED=1 go test ./...)
(cd apps/dumbassistant && CGO_ENABLED=1 go test ./...)
(cd apps/marusia && go test ./...)        # no test reaches the network; TLS listeners are loopback
(cd apps/cadence && go test ./...)        # upstream golden frames, in-process peers, fake-codec turn/announcement state machine, enrollment
cargo test --manifest-path sdk/native/Cargo.toml
sdk/go/regenerate-abi.sh --check
```

`sh tools/check-deploy-bundle.sh` needs no Go build: it assembles the default and
`BUNDLE_CLI=0` bundles from stub build outputs with the real recipe, and checks the tarball
contents, the reused-directory behaviour, the absence of the CLI build/copy in the
omitted mode and the up-front rejection of an ambiguous `BUNDLE_CLI` value. The deploy-side
acceptance of a CLI-free bundle is covered by
`go test ./cmd/capsulad-cli -run TestDeployWithoutCLILeavesInstalledCLI`.

The networking surface has its own suites; every listener and peer is loopback and the mDNS
responder is a fake, so none of them needs a device or a network:

```sh
cargo test --manifest-path sdk/native/Cargo.toml --test net   # TCP/TLS, UDP, listener fd, mDNS
go test ./internal/appcontrol ./internal/discovery           # listener policy, normalize/manager
go test -run 'TestDiscovery|TestRemoveRunPublications' ./internal/daemon
go test -run 'TestControlChannel' ./internal/supervisor      # fd 3 + CAPSULAD_CONTROL_FD
cd sdk/go && CGO_ENABLED=1 go test -run 'TestTCP|TestUDP|TestListener|TestMDNS|TestNetwork|TestTLS' ./...
```

Build the host runtime with `make native` before running the host integration suites. To
exercise the Go and Rust binding tests against it, set `CAPSULAD_TEST_LIBRARY` to the absolute
path to `build/lib/libcapsulad.dylib` on macOS or `build/lib/libcapsulad.so` on Linux.
`make test-sdk` also checks the generated C ABI bindings with `make check-sdk-abi`.

Standalone Go test commands against a Darwin target need `-ldflags '-linkmode=external'`; the
Makefile and app build scripts already handle it. Host daemon integration tests need a matching
host native runtime with metadata, normally `build/lib`, or the `CAPSULAD_NATIVE_LIB_DIR`
override; a target-platform library is not a usable host test runtime. Tests that start a daemon
also need the real host runtime and its `capsulad-native.json`.

To replay the test and web jobs without triggering GitHub Actions, use two clean Ubuntu 24.04
checkouts (or disposable containers) with Go 1.22.6, Rust 1.88.0, Node 22, Python 3 and the build
packages listed in [CI](../.github/workflows/ci.yml). The jobs do not share a workspace, so replay
them separately: the test job builds the native runtime and the Rust toolchain, while the web job
must not inherit either. From the repository root of the first checkout:

```sh
make native
CAPSULAD_TEST_LIBRARY="$PWD/build/lib/libcapsulad.so" GOFLAGS=-count=1 make test
make test-apps test-tools
GOFLAGS=-count=1 make test-race
```

In the second clean checkout, with Go 1.22.6, Node 22 and Python 3 (no native build or Rust
toolchain):

```sh
make web
npm --prefix web test
go test ./internal/webui -run '^TestEmbeddedDistMatchesSource$'
git status --porcelain --untracked-files=all -- internal/webui/distgz internal/appui/assets/kit.css
```

The final command should print nothing. `-count=1` disables Go's test-result cache for a repeat
run; it does not force a full rebuild. For the verifier job, use the Node version and local test,
pin, build, archive-comparison and smoke commands in
[provenance CI](../.github/workflows/provenance-ci.yml). Local replay does not validate hosted
runner setup actions, permissions, artifact upload, signing or deployment.

The script-host smoke test covers ready, invocation, unary and routed calls, stream
cancellation, stop/crash cleanup and a daemon-crash disconnect:

```sh
make interpreter
sh interpreter/smoke/run.sh
```

## Interpreters

`make interpreter` builds both hosts and `make interpreter-quickjs` /
`make interpreter-micropython` one. They come from pinned sha256-verified sources
(quickjs-ng 0.18.0, MicroPython `1c6321…`); set `QUICKJS_SRC`/`MICROPYTHON_SRC` for
offline builds and note that they stage beside `libcapsulad`.

### Product apps

The first-party product packages use the same rule as the assistants: compile (when there is
anything to compile) and package on the build host, one `<id>-<version>.tar.gz` beside the
staged directory under `build/apps`. None of them is part of `all`, `release` or `debug`.

| Target | Package | What it is |
|---|---|---|
| `make simon` | `org.capsulad.simon` | Simon Says, a QuickJS colour-and-tone memory game: the LED ring replays a growing four-colour sequence (north red, east yellow, south green, west blue) with one packaged tone per colour, the four side keys repeat it, an optional four-digit segment display keeps the score, and holding the unmarked centre leaves the game. The package is `manifest.toml`, `main.js`, the app guide `README.md` and the pre-rendered `audio/*.wav` cues; the contract test suite stays out of it. It needs a QuickJS host with `Call.tryRecv` and `capsulad.readPackageFile`, so build `make interpreter-quickjs` and ship its `lib/capsulad-quickjs` — an older host makes the app log that it must be rebuilt and stop cleanly. |
| `make soundboard` | `org.capsulad.soundboard` | Soundboard, a QuickJS app: the centre key plays the active shared `/assets` WAV, left/right swipes switch sounds and briefly show the active name, and the ring lights the sound's fixed or random colour. Its package carries `manifest.toml`, `main.js`, `README.md` and `ui/settings.html`; user WAVs are assets, not package files. The host must provide `capsulad.readAssetFile` and `Call.tryRecv`; an older host logs that it must be rebuilt and stops. |
| `make hardwaretest` | `org.capsulad.hardwaretest` | Hardware Test, a native foreground app. On Mini it shows `12:34` with independent colon blinks, runs a clockwise rainbow chase, checks a 20% 440 Hz tone through the microphone, and shows held touch keys on the segment display. On Fat, its visual run cycles logical ring pixels through red, green and blue, then shows touch directions on the ring; the audio check follows the color sequence. It requires an unmuted public state and stops if mute or an unavailable state is detected. Stop it before setting `mute_observe=true` and starting a separate run to observe switch state logs and the normal indicator; restore `false` before restarting the visual test. See the app guide for details and limitations. Its package carries the binary, manifest and app guide; it needs the host native runtime and the rebuilt native SDK that understands `colonTop`/`colonBottom`. |
| `make pa` | `org.capsulad.pa` | PA Speaker, a background MicroPython service: another app routes one `SpeakerService/Play` (a streamed WAV) and the app plays it through the framework speaker, replying after the queued audio drains. |
| `make radio` | `org.capsulad.radio` | Internet Radio, a single native app: it keeps the station list, fetches one HTTP(S) MP3 stream through the shared `libcapsulad` transport, strips ICY metadata, decodes MP3 and writes paced PCM to the framework speaker in the same process, and serves the standard media contract. Its package carries the binary, the manifest, the `ui/settings.html` station picker, the media descriptor and the app guide. It installs as one package. |
| `make homeassistant` | `org.capsulad.homeassistant` | The Home Assistant integration, a native app: an MQTT client that publishes the speaker to Home Assistant through discovery, publishes state topics, and applies the commands it sends back to the ring, the segment display and the Bluetooth source. Its package carries the binary, the manifest, the descriptor and `docs/bridge.md`. |
| `make airplay` | `org.capsulad.airplay` | The AirPlay 2 receiver, a native app: HAP transient pairing, FairPlay handshake replies, an encrypted RTSP control channel, realtime ALAC/AAC-LC/PCM over RTP, the RAOP setup path, and the standard media contract for the live session. It uses daemon-mediated listeners for every inbound port — including the PTP multicast receiver — and the daemon's responder for `_airplay._tcp`/`_raop._tcp`, whose records carry the 32-byte ed25519 HomeKit key as `pk` inside a 63-byte instance label. AAC decoding links FFmpeg's `libavcodec`/`libavutil`: the build needs `pkg-config --exists libavcodec libavutil` on the host, and a device package needs the target libraries (see the app README). Its package carries the binary, the manifest, the media-contract descriptor, `docs/media.md`, the app guide `README.md` and `NOTICE`. |

```sh
make native                                            # the native apps link the shared SDK
# make airplay additionally needs FFmpeg's libavcodec/libavutil development files
make product-apps                                      # all five: simon, pa, radio, homeassistant, airplay
sh apps/radio/build.sh                                 # radio alone; OUT=/PACKAGE=/CAPSULAD_CLI= honored
capsulad-cli app install build/apps/org.capsulad.radio-<version>.tar.gz
```

The Simon package needs a QuickJS host with `Call.tryRecv` and `capsulad.readPackageFile`, so
run `make interpreter-quickjs` before `make deploy-bundle` when Simon ships in the bundle: the
bundle's `lib/` is what reaches the device, and an older host makes the app log that it has no
`readPackageFile` (or no `Call.tryRecv`) and stop rather than play.

`make airplay` additionally requires FFmpeg's `libavcodec`/`libavutil` development files. Its
`PACKAGE` default is `auto`: a Linux target packages, while a Darwin target stages only.
`PACKAGE=1` for a non-Linux target is refused unless `AIRPLAY_ALLOW_HOST_PACKAGE=1`
is set for a local packaging smoke test. For a cross-build, configure
`PKG_CONFIG_LIBDIR` to the target FFmpeg pkg-config directories **before invoking make**:
the build script checks `pkg-config` before it applies `AIRPLAY_FFMPEG_PREFIX`.
Supply the matching target compiler, `TARGET_ABI=linux-gnu` or `linux-musl`, and
`AIRPLAY_FFMPEG_PREFIX` for the target FFmpeg; alternatively use `make airplay-target`
above. The build stamps the ABI and checks the staged Linux executable before packaging.

Each app's own entrypoint is authoritative for its package contents:
`apps/simon/build.sh`, `apps/soundboard/build.sh`, `apps/hardwaretest/build.sh`,
`apps/pa/build.sh`, `apps/radio/build.sh`, `apps/homeassistant/build.sh` and
`apps/airplay/build.sh`. When invoking scripts directly, use their documented
`OUT`, `PACKAGE` and `CAPSULAD_CLI` options. Root Make targets set script
`OUT` from `APPDIR` and, where supplied, `CAPSULAD_CLI` from their selected
packager; passing `OUT` or `CAPSULAD_CLI` to make does not override those recipe
assignments. Native builds need the matching shared runtime.

A native app's build host artifacts are **simulator** binaries; a device package is
the same script with the target toolchain, exactly like the other native apps:

```sh
GOOS=linux GOARCH=arm64 CC=aarch64-linux-gnu-gcc sh apps/radio/build.sh
GOOS=linux GOARCH=arm64 CC=aarch64-linux-gnu-gcc sh apps/homeassistant/build.sh
```

The internet radio is one package: it fetches, decodes and plays in its own supervised run, so
there is no second half to install, no app-to-app audio hop and no cross-app `Tune`
authorization. It refuses AAC/HE-AAC, Ogg/Opus/Vorbis, FLAC, MP4/M4A, WAV and HLS with an
explicit error, so the station list must be MP3 (MPEG-1/MPEG-2 Layer III). Its
`ui/settings.html` is packaged with it and renders the named station picker in the Web UI's app
detail; a selection writes the `station` setting through the sandboxed settings bridge. See
[`apps/radio/README.md`](../apps/radio/README.md) for the station-list format, the controls, the
display states and the streaming limits.

## Administration commands

```sh
capsulad-cli -data-dir build/demo status          # device, resources, runs, audio
capsulad-cli -data-dir build/demo auth init -hostname localhost -ip 127.0.0.1
capsulad-cli -data-dir build/demo auth set-password
capsulad-cli -data-dir build/demo auth verify-password -password-stdin < password.txt
capsulad-cli -data-dir build/demo auth migrate-password -password-stdin < password.txt
capsulad-cli -data-dir build/demo auth verify-password -password-stdin-base64 < password.b64
capsulad-cli -data-dir build/demo auth migrate-password -password-stdin-base64 < password.b64
capsulad-cli -data-dir build/demo auth key create automation
capsulad-cli -data-dir build/demo auth key create agent --scope operator
capsulad-cli -data-dir build/demo auth key list
capsulad-cli -data-dir build/demo auth key revoke automation
capsulad-cli -data-dir build/demo cert status
capsulad-cli -data-dir build/demo cert renew -days 365
capsulad-cli -data-dir build/demo settings show
capsulad-cli -data-dir build/demo settings startup-sound on   # keep the startup jingle on later boots
capsulad-cli -data-dir build/demo settings startup-sound off  # one-shot still plays; later boots are silent
capsulad-cli -data-dir build/demo settings app capsulad.clock blink=true
capsulad-cli -data-dir build/demo settings app capsulad.ring effect=static palette='#FF7828'
capsulad-cli -data-dir build/demo settings app org.example.assistant vk.token@- < token.txt
capsulad-cli -data-dir build/demo logs -app APP_ID -n 100
capsulad-cli -data-dir build/demo media list
capsulad-cli -data-dir build/demo wifi status
capsulad-cli -data-dir build/demo wifi scan
capsulad-cli -data-dir build/demo wifi connect 'Home Wi-Fi' -password-stdin -security wpa2
capsulad-cli -data-dir build/demo wifi forget 'Home Wi-Fi'
capsulad-cli platform inspect -root /path/to/extracted/rootfs
capsulad-cli platform ledtest -ring
```

Global flags precede the command: `-data-dir DIR`, `-socket PATH`, `-security-dir DIR`,
`-native-lib-dir DIR`, `-json`. `settings app APPID key=value` reads values as JSON when
they parse and as strings otherwise. `settings app APPID KEY@-` (or `KEY=-`) reads exactly
one line from stdin, strips the line ending, and stores it as a raw JSON string without
sniffing, so a numeric-looking token stays a string; it must be the only setting in the
invocation. Use this form for session tokens and other secrets so they never appear in the
device CLI's argv or `/proc/<pid>/cmdline`. `cert renew` requires a daemon restart to reload
the listener certificate; `auth` changes apply live because the daemon watches the security
store. A newly issued server certificate is self-signed with CA basic constraints and the
certificate-signing key usage, so it can be imported as the trust anchor the Web UI guidance
describes; the same certificate is still used for TLS. Certificates already on a device gain
this only through `cert renew` or a fresh `auth init`.

`auth init` and `auth set-password` accept `-password PASS` or `-password-stdin`; stdin reads
exactly one line and the two flags are mutually exclusive. With neither flag an interactive
terminal prompts, and a non-terminal `set-password` still generates a password. Use
`-password-stdin` from an installer so the password never appears in `ps` or shell history.
`auth status` prints an additive `password scheme: argon2id|pbkdf2-sha256` line (or `none`).

New passwords use PBKDF2-HMAC-SHA-256 with 600,000 iterations, a 16-byte random salt and a
32-byte key; the record stores the scheme and factors explicitly. An existing record written
with Argon2id still authenticates. `auth verify-password` proves the current password without
writing anything, and `auth migrate-password` explicitly upgrades a legacy record after proving
that same plaintext: it atomically replaces the record with a PBKDF2-only one through the normal
cross-process update, invalidates browser sessions and is idempotent. Both commands accept either
`-password-stdin` or `-password-stdin-base64`, which are mutually exclusive; an interactive
terminal prompts without echo and the secret is never printed or put in argv. `-password-stdin`
reads exactly one line and preserves the bytes between the line endings, matching the Web login.
A line ending is one CRLF pair or one bare LF; any other CR is payload, and a final line without
a newline is still read. A legacy credential may instead contain CR, LF, NUL, tabs or invalid
UTF-8 that a single-line text transport cannot carry; `-password-stdin-base64` is the explicit
encoded mode for those bytes. It reads exactly one line of strict canonical padded standard
base64 (at most 1368 input characters decoding to 1-1024 bytes), rejects malformed, noncanonical,
whitespace-padded or out-of-range input, and hands the exact decoded bytes to verification or
migration. A terminal reads either frame without echo in raw mode with the original settings
restored afterwards, so the canonical line limit cannot truncate it and CR or LF terminates it.
`-password-stdin` content is never implicitly interpreted as base64. Wrong input writes nothing.
A plain Web login never rewrites a legacy record, and a record with an unrecognised scheme is
left untouched. Run the
migration only after the new daemon is deployed and healthy: before that commit the old record
and binary still authenticate, while after it the migration is one-way and a downgrade requires
setting a new password on the older binary. The installer runs the full deployment again on a
retry instead of a migration-only path; the existing credential stays usable until that
succeeds.

The `wifi` commands are the installer's station/provisioning surface. They call the local
HTTPS administration API on `-web-url` (default `https://127.0.0.1:8443`, as bound by the
device boot hooks) and are therefore available before the browser UI is initialised, as soon
as `capsulad-cli auth init` has created the certificate and administrator. Each command mints
a short-lived `cli-wifi-<random>` operator key from the local security store, presents it as
`Authorization: Bearer`, retries a 401 for up to three seconds while the daemon reloads the
store, and revokes the key before exiting. Only the device certificate at
`<security-dir>/server.crt` is trusted; the system roots are not added, so a lookalike
certificate for the same host cannot impersonate the daemon. There is no insecure mode.
A `-web-url` whose host is not covered by the certificate SANs fails with a hostname message,
so use `127.0.0.1` or renew the certificate with the intended name.

```sh
capsulad-cli wifi status [-web-url URL]
capsulad-cli wifi scan [-web-url URL]
capsulad-cli wifi connect SSID [-password PASS | -password-stdin] \
    [-security wpa2|wpa3|open|...] [-web-url URL]
capsulad-cli wifi forget SSID [-web-url URL]
```

`wifi status` never scans; `wifi scan` is the only command that energizes the radio.
`-security` defaults to WPA2, which requires a passphrase; pass `-security open` for an open
network. The installer supplies the mode explicitly rather than inferring it from a scan.
`-password-stdin` reads one passphrase line, and neither the passphrase nor the temporary key
is printed. Without `-json` the human output is a status block (state, SSID, IP, access point
and saved networks), a scan list (SSID, security, signal), or the daemon's connect/forget
message. With `-json` the CLI prints the daemon response object indented, preserving its
fields:

```json
{"wifi": {"available": true, "state": "connected", "interface": "wlan0", "ssid": "Home Wi-Fi",
  "ip_address": "192.168.1.20", "security": "wpa2", "detail": "", "ap_active": false,
  "ap_ssid": "", "ap_address": "", "ap_portal_url": "", "ap_password_hint": "",
  "scan_supported": true, "last_error": "",
  "known_networks": [{"ssid": "Home Wi-Fi", "security": "wpa2", "has_password": true, "connected": true}]}}
```

`wifi scan` adds `{"message": "...", "results": [{"ssid": "...", "security": "wpa2",
"signal_dbm": -52, "frequency_mhz": 2437, "connected": false}], "wifi": {...}}`; connect and
forget return `{"message": "...", "wifi": {...}}`. A non-2xx reply exits non-zero with the
daemon's `error` text. The routes live on the Web UI listener for CLI use; they are
administrative plumbing, not an application-facing API.

## Amlogic A113X targets

The Amlogic A113X board runs two supported userlands, and the same binaries serve both:
`-platform mini-amlogic-stock` (jailbroken stock Buildroot, glibc 2.28) and
`-platform mini-amlogic-alpine` (Alpine 3.24.1, musl 1.2.6, kernel 6.18). The profile carries the boot service, hook name,
audio path, panel naming and free-space floors; the composition root only wires
`profile.AmlogicA113XStock` / `profile.AmlogicA113XAlpine` into `backend/amlogic`.

```sh
# Daemon and CLI for either Amlogic userland (Go only).
make daemon GOOS=linux GOARCH=arm64

# Amlogic stock is glibc 2.28: a bullseye-era build links GLIBC_2.29+ and cannot
# load there. Build the runtime against buster (archived repos) with the helper;
# it verifies the symbol ceiling and writes build/lib + metadata.
sh tools/build-native-glibc228.sh
make deploy-bundle DEPLOY_PLATFORM=mini-amlogic-stock BUNDLE_NATIVE=0   # lib/ already staged

# Native SDK: the Rust target follows the libc the image actually has.
# DEPLOY_PLATFORM also defaults NATIVE_TARGET (gnu for stock, musl for Alpine),
# so the two lines below are what the bundle targets do implicitly.
make native GOOS=linux GOARCH=arm64 NATIVE_TARGET=aarch64-unknown-linux-gnu   # stock
make native GOOS=linux GOARCH=arm64 NATIVE_TARGET=aarch64-unknown-linux-musl  # Alpine

# Bundle with the matching boot hook, then deploy with the matching -platform.
make deploy-bundle DEPLOY_PLATFORM=mini-amlogic-stock
capsulad-cli deploy build/deploy-bundle.tar.gz -platform mini-amlogic-stock

make deploy-bundle DEPLOY_PLATFORM=mini-amlogic-alpine
capsulad-cli deploy build/deploy-bundle.tar.gz -platform mini-amlogic-alpine
```

`-platform` on `deploy` selects the boot service (`/etc/init.d/S99sysmon.sh` on stock,
`/etc/init.d/capsulad` on Alpine), the hook name inside `boot/` and the free-space floors. The
bundle layout, validation, rollback and health gate are unchanged. `make deploy-bundle` without
`DEPLOY_PLATFORM` still assembles the Rockchip hook.

A native SDK shared library is not the only libc-sensitive artifact: a native **app** package
carries its own binary, and a glibc-linked one cannot exec under musl however its manifest reads.
An app's manifest `entrypoint.abi` must therefore agree with the binary. `apps/cadence` builds to
`TARGET_ABI` (`linux-gnu` by default, `linux-musl`/`musl` for Alpine): it defaults the cross
compiler to `aarch64-linux-musl-gcc`, writes `abi = "linux-musl"` into the staged manifest, and
`make check-abi` reads the binary's ELF interpreter and refuses a package whose libc disagrees.

The bundle gate is libc-aware: with `DEPLOY_PLATFORM=mini-amlogic-alpine` (or `mini-amlogic-stock`) it
requires `lib/libcapsulad.so` and runs `tools/check-native-libc.sh`, which reads the ELF dynamic
section (`DT_NEEDED` via `readelf`, or an ELF-capable `objdump`) and rejects a runtime linked against
the other libc, or a static one with no libc dependency. It never guesses from a string inside the
file.

Building the musl runtime works; it needs one target-specific flag, already in the Makefile:

```sh
# arm64 host; the image is pulled into the local Docker store, no privileged change
docker run --rm --platform linux/arm64 -v "$PWD":/src -w /src/sdk/native rust:alpine \
  sh -c 'apk add --no-cache build-base; \
         RUSTFLAGS="-C target-feature=-crt-static" \
         cargo build --locked --release --target aarch64-unknown-linux-musl'
```

Rust musl targets default to `crt-static`, and a static runtime drops the `cdylib` crate type;
`-C target-feature=-crt-static` links the library against the dynamic musl and produces
`libcapsulad.so` (SONAME `libcapsulad.so.1`, `NEEDED libc.musl-aarch64.so.1`, `libgcc_s.so.1`).
`make native` applies that flag **only** for a `*-linux-musl` `NATIVE_TARGET`
(`NATIVE_RUSTFLAGS`), so glibc and Darwin builds are unchanged. The emitted
`capsulad-native.json` is the usual `{abi_major:1, abi_minor:0, library:"libcapsulad.so.1"}`.

Verified in an arm64 Alpine container: `tools/check-native-libc.sh` reports `libc=musl`, `ldd`
shows `/lib/ld-musl-aarch64.so.1`, and a C `dlopen("libcapsulad.so.1")` + `dlsym("capsulad_abi_major")`
smoke loads the runtime and resolves the symbol. Host proof only: no device ran it.

App packages are built per target: `make deploy-bundle DEPLOY_PLATFORM=mini-amlogic-alpine` exports
`TARGET_ABI=linux-musl` (and `linux-gnu` otherwise), each native app build stages that value in its
manifest `abi`, and the bundle refuses an archive with `entrypoint.runtime = "native"` whose `abi`
does not name the target libc. QuickJS and MicroPython archives are libc-independent, so they pass
without an `abi`; an archive declaring an unknown runtime is refused rather than guessed at. The
packager never rewrites the field. `BUNDLE_NATIVE=0` remains available for a deliberately
runtime-free bundle (static Go/script apps), but it is not the Alpine default. The ABI remains
`1.0`.

Boot hooks:

- Stock: `deploy/mini-amlogic-stock/S99sysmon.sh`, installed over the already-expanded vendor
  supervisor script of the same name. `rcS` expands the list before the overlay pivots, so a new
  overlay-only name never runs; replacing an expanded name does. `S99btctl.sh` (btctl) is untouched;
  `disable` restores the stock `S99sysmon.sh` byte-for-byte (embedded copy verified against the
  extracted image) and `enable` restores the wrapper.
- Alpine: `deploy/mini-amlogic-alpine/capsulad` is an OpenRC service. Install it as
  `/etc/init.d/capsulad` and `rc-update add capsulad default`. The deploy CLI's
  `-init-script /etc/init.d/capsulad` uses OpenRC's `start`/`stop`/`restart`.

Data directories: `/data/local/capsulad` on stock (overlay-backed), `/var/lib/capsulad` on Alpine.

Offline inspection identifies the platform from the rootfs (stock init scripts, `alpine-release`/
`openrc-run`, Rockchip overlay/boot markers) and reports it in `capsulad-cli platform inspect`
before applying any board-specific reading; an unrecognised tree reports `platform unknown`
instead of Rockchip statuses.

## Service restart

- `capsulad restart` and `capsulad-cli restart` restart the daemon through the boot service and wait for health.
- Service installation exposes `CAPSULAD_DATA_DIR` through `/etc/profile.d/capsulad.sh` (with runtime `$PATH` preserved) and links `capsulad-cli` into `/usr/bin` only when that path is absent or already a symlink.
- The CLI uses `-data-dir` first, then `CAPSULAD_DATA_DIR`, then the directory of its resolved executable if that directory contains an executable `capsulad` and a `run/` directory. Otherwise it uses `.capsulad` relative to the working directory. An installed CLI invoked as `adb shell capsulad-cli status` therefore does not need to source the shell profile. A staged bundle without `run/` is not treated as an installation.
- Only managed service installs are restartable; eligibility requires the exact managed PID file in the requested data directory whose `/proc/<pid>/environ` contains both `CAPSULAD_DATA_DIR=<dataDir>` and `CAPSULAD_SERVICE_HOOK=<initScript>`, plus a capsulad executable. Marker files, generic live PIDs, and arbitrary init-script overrides do not qualify.
- The web restart endpoint uses the current process platform and rejects simulators and unmanaged targets.
