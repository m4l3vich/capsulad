# capsulad-installer

`capsulad-installer` is the cross-platform (macOS, Linux, Windows) terminal
installer for a Capsula Mini or the original Fat Capsula. It talks to the device
over ADB on jailbroken stock images and over SSH on Alpine Linux, discovers
firmware rather than trusting a menu choice, backs up the vendor userspace
before changing anything, deploys the release bundle detached, configures Wi-Fi
and the administrator password, and installs the first-party apps you select.

The installer is its own Go module (`capsulad/installer`, Go 1.22). It never
changes the device-side build outputs in the root module.

## Prerequisites

| Need | When |
|---|---|
| `adb` (Android platform-tools) | jailbroken stock images (Rockchip RK3308 or Amlogic A113X) |
| Data-capable USB cable and ADB access from the jailbroken image (no consent prompt) | jailbroken stock over USB |
| SSH reachability, root password or private key | Alpine Linux (Amlogic A113X) |
| Network access to GitHub Releases, or an offline release tree | obtaining artifacts |
| The deployer's 8 MiB data-partition reserve plus any daemon growth | the deployment; the installer reports the exact floor before starting |

Stock ADB can use either the device's network address or a direct USB cable.
The address screen lists every transport already reported by `adb devices -l`
above a **Network (TCP)** row, including USB serials, their ready,
unauthorised or offline state and the vendor `devinfo` `PLATFORM` value. A
connected transport is only selectable when `PLATFORM` identifies a VK Capsula
(for example `Capsule-14`); unrelated Android devices are rejected. The list is
refreshed on entry and by the **Rescan** action; there is no separate USB
switch. Selecting a USB row pins that serial and never calls `adb connect`.
Jailbroken Capsula images expose root ADB without a consent prompt, and the
installer never waits for one. Network ADB and Alpine SSH still require the
computer and device to be reachable on the same network.
For Alpine, the first SSH connection shows a SHA-256 host-key fingerprint and asks you to trust it.

## Build and run

```sh
make installer
./build/installer/darwin-arm64/capsulad-installer   # or the host's os-arch
```

`make installer` cross-builds darwin, linux and windows for amd64 and arm64 into
`build/installer/<os>-<arch>/`. A host-only direct build works too:

```sh
cd installer
go build -o ../build/installer/host/capsulad-installer .
```

To update a speaker from your checkout rather than GitHub Releases, run
`make installer-artifacts PLATFORM=rockchip-stock` from the repository root
(substitute your [platform](../docs/DEVELOPMENT.md#local-builds-for-the-installer)).
Then run the printed installer command. The target builds and stages the core
and all ten optional apps locally; it does not connect to the speaker. Select
the apps you want to update on the installer's Apps screen.
The build log and launch command are printed to stderr for interactive use;
do not capture this target's output as an artifact path.

### Flags

| Flag | Meaning |
|---|---|
| `-artifacts DIR` | offline release tree, either with `release.json` or discoverable |
| `-release-url URL` | override the core release download base |
| `-release-tag TAG` | use `/releases/download/TAG/` on GitHub for the core |
| `-apps-url URL` | override the app-channel download base |
| `-apps-tag TAG` | use `/releases/download/TAG/` on GitHub for the app channel |
| `-adb PATH` | adb binary (default: resolves `adb`) |
| `-ssh-key PATH` | prefills the Alpine private-key field |
| `-config-dir DIR` | state root (default `<user config>/capsulad-installer`) |
| `-cache-dir DIR` | download cache (default `<user cache>/capsulad-installer`) |
| `-version` | print the installer version |

`-release-url` and `-release-tag` are mutually exclusive; the same applies to
`-apps-url` and `-apps-tag`. Online mode uses GitHub **Releases**, never GitHub
**Packages**: arbitrary files cannot be downloaded from Packages, so the
manifests and artifacts live on releases.

The core and apps are independent channels. The core default is the repository's
latest `v*` release; the app default is the rolling `apps` release, which is
marked prerelease so it never becomes the repository's GitHub "latest". If the
app channel is absent, the installer falls back to any app list embedded in the
core `release.json` for compatibility with older combined releases.

## What the interface does

1. **Language and device** — the first screen has two keyboard-focusable
   selects: language and product. Enter or space checks the focused row;
   moving the cursor alone does not change the checked selection, and neither
   key submits the screen. The **Next** button advances. Up/down moves
   within a select and crosses to the next control at its edge. Entering the
   lower device list always starts at its first row. Left/right jumps between
   the language select, the product select and **Next**, so Tab is not required.
   It offers Capsula Mini and the original Fat Capsula. Fat
   Capsula is supported only on jailbroken stock firmware. The latest published
   core release has no Fat Capsula bundle, so a matching bundle must currently
   be supplied in an offline release tree; the
   installer does not invent or substitute firmware packages.
2. **Firmware** — Capsula Mini can use *Jailbroken stock (capsula-jb)* over ADB,
   or *Alpine Linux* over SSH. Enter or space checks the focused software;
   **Continue** advances. Fat Capsula has no firmware subpage: it is
   jailbroken stock over ADB only, so **Next** goes straight to the address
   screen. The
   board is discovered, not chosen, and is checked against the selected product
   before identity reads or any backup/deployment operation. The device operator
   tested the installer on a real Capsule-14 over both USB ADB and network ADB
   on jailbroken stock firmware. See the [verification record](../docs/VERIFICATION.md#fat-capsula-jailbroken-stock-host-verified-hardware-gates-open).
3. **Address and transport** — stock ADB lists the devices reported by
   `adb devices -l` above a **Network (TCP)** row: USB serials and network
   peers, each with its transport, `devinfo` `PLATFORM` and connection state.
   Only connected rows whose platform identifies a VK Capsula are selectable.
   Enter or space checks the focused row; **Connect** performs the connection.
   Checking a USB row pins that serial and never calls `adb connect`; a network
   row reuses the
   address adb reports. The TCP row opens the address field. Down leaves that
   field for the action bar; **Connect** then submits a populated address (and
   reopens the field only when it is empty). **Rescan** refreshes the list.
   SSH defaults to `root` and accepts a hidden password, a private key, or both.
4. **Identity** — the installer reads `/proc/device-tree/serial-number`, then
   `getprop ro.serialno`, then `devinfo`, plus the hostname, and shows the result
   on the installation summary. After the deployment's reconnect it reads the
   identity again and aborts before sending Wi-Fi, app or token credentials if a
   serial that was present has changed. With no stable serial the options form
   carries a warning and requires an explicit acknowledgement (move to the row
   and press Enter or Space); ADB itself cannot authenticate the peer.
5. **Discovery and backup** — after connecting, the installer reads
   `/etc/os-release`, `/proc/device-tree/compatible` and `uname -m`, maps them to
   `rockchip-stock`, `amlogic-stock`, `amlogic-alpine` or `fat-capsula-stock`, and refuses a
   contradiction with the selected firmware or product before backup. Fat Capsula requires
   the exact compatible `rockchip,rk3308-evb-dmic-pdm-v13` before the generic
   `rockchip,rk3308`; it is jailbroken stock firmware only (no Alpine path).
   * Stock: the vendor userspace is streamed to the host as tar before any
     change and gzipped on the host, so the stored backup is `.tar.gz`. The
     archive holds `/data` (excluding `/data/lost+found` and the active
     `/data/capsulad` directory, but including legacy roots) plus `/etc/init.d/S97voice-agent.sh`,
     `/etc/init.d/S99sysmon.sh`, `/etc/init.d/S99btctl.sh`,
     `/etc/wpa_supplicant.conf` and `/etc/network` when present. It is written to
     `<config-dir>/backups/<host>-<UTC timestamp>.tar.gz`, validated, hashed and
     described by a `.manifest.json` beside it. The remote command emits a
     success marker on stderr only after `tar` exits; the installer requires that
     marker as well as gzip/tar validation.
     Stock ADB may merge stderr into the binary stream. The backup command keeps
     tar diagnostics out of the archive, including BusyBox warnings for live Unix
     sockets, which tar cannot back up. A failed tar does not emit the success marker.
   * Alpine: no vendor backup exists. The installer checks `df -Pk` on the data
     filesystem against the bundle, the apps the release carries and a 64 MiB
     reserve.
   * Stock free-space preflight: the installer reports the deployer's own floor
     (8 MiB + any positive staged-minus-installed daemon growth) with the
     available bytes. When short it names installed apps that are not running,
     but never stops or moves them. The deploy tool remains authoritative.
6. **Installation options** — an arrow-navigated form. The administrator
   password is a checkbox select: generated with `crypto/rand`, 24 characters,
   your own, or the existing one when `auth status` says it is set.
   **Keep startup jingle** is a checkbox for whether later boots keep playing
   it. It starts checked if the running speaker reports the jingle is enabled;
   otherwise it starts unchecked. The installation one-shot
   always plays once. Up/Down moves, Enter or Space changes the selected row;
   there are no letter shortcuts. **Continue** is the action-bar button under
   the form — Down from the last row focuses it, and Esc returns to step 3.
7. **Installation summary** (step 5 in the interface) — the detected platform,
   identity, backup path and free-space check, with the **Install capsulad**
   action. Esc returns to the options; Enter starts deployment, including when
   keeping an existing password. Nothing is deployed before confirmation.
8. **Deployment** — the bundle and the device CLI are pushed to
   `/tmp/capsulad-installer/`. The bundle must carry `capsulad-cli`; a
   `BUNDLE_CLI=0` bundle is refused before the device is touched. The
   administrator password and certificate are then created or changed **before**
   the launch, because a fresh daemon only opens its HTTPS listener when
   credentials exist at process start. On a v1.0.0 upgrade the existing
   certificate and credential are preserved through the deployment instead; a
   replacement password and the credential migration run only after the health
   gate, when a rollback is no longer possible. Each attempt gets an unguessable
   id and its own `deploy-<id>.sh`, `capsulad-cli-<id>`, `bundle-<id>.tar.gz`
   and `deploy-<id>.log`, so a retry cannot read or overwrite an earlier
   attempt's result. Before pushing anything the installer atomically claims the
   device-wide `/tmp/capsulad-installer/deploy.lock` directory with `mkdir` and
   records its attempt token; a competitor gets exit 75. The lock is never
   auto-reclaimed from a PID, because a wrapper can die while its CLI child is
   still deploying. The detached script verifies the token, runs
   `capsulad-cli -data-dir <dir> deploy <bundle> -platform <platform> -staging /run -timeout 180s`
   through `start-stop-daemon -S -b -x` (falling back to an explicitly
   backgrounded `setsid` with stdin/stdout/stderr detached) because the stock
   daemon owns Wi-Fi, publishes exactly one `exit=N` only after its child
   has stopped, and then keeps the lock until the host writes the attempt's
   release marker. The host releases only after that terminal result and any
   HTTPS/credential finalization. A single-use worker claim inside the attempt
   makes duplicate wrappers exit without writing the shared result. Cleanup
   invalidates this attempt's token before removing that claim and keeps the
   exclusive lock directory until all artifacts are gone; a late wrapper never
   writes the accepted log. A signal while the deployer is still running, or a
   child wait status of 128 or higher, writes only an "outcome unconfirmed"
   diagnostic and releases nothing, because boot-service descendants can
   outlive the CLI. After a terminal result, signals leave cleanup to the host
   release marker. An uncatchable host or worker crash likewise leaves the
   lock and inputs in place for inspection. Reboot clears `/tmp` and kills the
   detached worker, so an attempt that is gone cannot publish a result. The
   installer reconnects to
   the original network address or selected USB serial with bounded retries and
   reads only that attempt's line. When the device answers but both the attempt
   log and the device-wide lock are gone, it stops waiting and reports the
   cleared staging instead of treating the prompt reply as silence until the
   timeout. The stock boot hook keeps a handed-off watchdog feeder running
   until the new daemon's watchdog supervisor reclaims the timer, so a cold
   daemon start during a deployment restart does not outlive the hardware
   timeout and reset the board. For USB health it creates a temporary
   port forward only for that serial, verifies HTTPS against the pinned device
   certificate and its hostname SAN, then removes the forward on success,
   failure or cancellation. A USB serial is never treated as a LAN IP. The
   installer enables the deployer's transactional `-rearm-startup-cue` mode
   only when the bundled CLI advertises it. Under that mode the deployer clears
   `<data-dir>/startup-sound.played` after its authoritative free-space check
   and binary activation succeed, and restores the previous marker (including
   its absence) on a rollback. A prelaunch rejection or an older bundle without
   the capability therefore leaves the previous marker untouched. After the
   HTTPS health gate, the installer stores `startup_sound_enabled` according to
   **Keep startup jingle**; that setting only controls later boots. If that
   preference write fails (for example an older bundle lacks the command), the
   deployment and password are still reported complete with a visible
   warning, and the preference can be set later with
   `capsulad-cli settings startup-sound on|off`.
9. **Administrator password** — shown after deployment, with OSC 52 copy, a
   "change now" key that runs `auth set-password` through stdin, and a required
   "stored" confirmation. Copy it before continuing. Recovery is
   `capsulad-cli auth set-password` in the device shell. On a v1.0.0 upgrade
   that keeps the password, the masked existing-password prompt appears before
   the deployment; the hash is re-created only after the health gate, as
   described under [Upgrading from v1.0.0](#upgrading-from-v100).
10. **Wi-Fi** — `-json wifi status`; a connected link is skipped. Otherwise the
    scan is deduplicated by SSID (strongest advertisement wins, the connected one
    is never hidden). Every connect passes an explicit `-security` value: `open`
    for an open network, otherwise the scanned mode; a manual secured entry with
    no chosen mode relies on the backend's WPA2 default. A passphrase travels on
    stdin only for a secured network, and the installer waits for
    `state=connected` with an IP. Scan-less firmware gets a manual SSID entry.
    Setup-AP details are surfaced when active.
11. **Apps** — exactly ten first-party apps are offered: AirPlay 2, Cadence,
    Dumb Assistant, Home Assistant, Marusia, OpenCapsula, PA Speaker, Internet
    Radio, Simon Says, Soundboard. Hardware Test is deliberately absent. Each
    selected archive is pushed and installed in order, and its ID is verified in
    `app list`. A missing artifact is reported as a failed app, never silently
    omitted. The logs and summary show the device's reason when an install
    fails, including on stock ADB. An app that is already running must be
    stopped before it can be replaced. If it is the selected assistant, deselect
    it first so it does not restart automatically.
12. **Marusia** — on stock, an existing `/data/voice-agent/session.json` with
    `session` and `secret` is migrated into app settings; the vendor file is
    left in place. Otherwise (and on all Alpine installs) a hidden, optional VK
    access token is stored through stdin.
13. **Summary** — network installs show the entered network address. After a
    USB install with Wi-Fi, the URL uses a non-loopback SAN from the pinned
    certificate verified by the health check; a DNS name must resolve to the
    speaker on the local network. The Wi-Fi IP may not appear in the certificate and must not be
    assumed to work in a browser, even after importing the CA. To include an IP,
    explicitly run `capsulad-cli cert renew -hostname <name> -ip <ip>` in the
    device shell, restart capsulad and re-import the new certificate. This
    rotates the certificate and is never performed automatically. Without Wi-Fi
    or a usable certificate name the installer explains the limitation; the
    temporary USB tunnel is already closed. The summary also includes the
    fingerprint, Wi-Fi state, app results, backup and rollback command.

On deployment failure, the error screen shows the deployer's first error line
and the exact attempt log (`/tmp/capsulad-installer/deploy-<attempt>.log`).
The older shared `deploy.log` can describe a previous installation. If the
device rebooted, the attempt log was cleared with `/tmp`; the error then says
that the attempt's staging was gone and asks you to check the installed
release before retrying, rather than claiming only that the device timed out.
When supported by the bundled CLI, the installer discards its temporary device
archive after extraction to free RAM before probing the new daemon. The host
copy is retained for retries; manually supplied CLI archives are kept by default.

### Recovering a USB install with an epoch-dated certificate

After the device and identity are checked and you confirm Install, the stock
USB installer compares the device's UTC clock with the host. If the difference
exceeds 60 seconds it sets the device clock from the host and reads it back;
failure stops the install before credentials or the daemon are changed. Ensure
the host clock is correct. Network ADB and SSH clocks are not changed. This
sets the running clock, not the timezone or persistent time service; an offline
device without a working RTC can need correction again after a reboot.
The installer binds the selected `adb devices -l` transport ID before reading
the board or identity or making the backup, and keeps that binding through the
review and pre-launch writes. If the transport disappears, rediscover the
device and prepare a new review; a replacement with the same serial is not
used for the previous review. If adb cannot report a transport ID, install
current Android platform-tools and rediscover. After detached launch the
installer uses the serial again for the existing reconnect and identity checks.

An earlier failed attempt can already have deployed and started the daemon
with a certificate generated in 1970. `auth init` keeps an existing certificate,
so retrying health or reinstalling alone cannot repair it. The installer refuses
an existing expired or not-yet-valid USB certificate without replacing it or
changing the password. Certificate renewal changes its fingerprint: previously
trusted browsers and clients must remove the old trust and import the new
certificate. Review the existing certificate names and supply any additional
network IP SANs required by your clients; renewal does not preserve custom SANs
unless supplied again.

For a Rockchip/Fat Capsula already deployed through USB, connect the same
device, confirm its serial and board, and run the following **on the host**
after checking the host's UTC date. Replace `<serial>` and `<hostname>` with
the selected device's values. Do not run the renewal for a valid certificate
whose existing trust you want to retain:

```sh
adb devices -l
date -u
adb -s <serial> shell date -u
adb -s <serial> shell date -u -s @"$(date -u +%s)"
adb -s <serial> shell date -u
adb -s <serial> shell /data/capsulad/capsulad-cli -data-dir /data/capsulad cert status
adb -s <serial> shell /data/capsulad/capsulad-cli -data-dir /data/capsulad cert renew -hostname <hostname>
adb -s <serial> shell /etc/init.d/S99capsulad.sh restart
```

These commands apply to current Rockchip, Fat and Amlogic stock installations,
not Alpine or installations still using a legacy data directory.

If the installed CLI is absent but the failed install's staging directory still
exists, use `/tmp/capsulad-installer/capsulad-cli` with the same `-data-dir`
instead. If neither exists, extract the root `capsulad-cli` from the matching
device's release bundle on the host, push it to a temporary device path with
`adb -s <serial> push`, and make it executable with `chmod 755`; use that path
for `cert status` and `cert renew`. Do not execute the device binary on the host.
The renewal changes only the certificate/key, not the admin password; the
service restart is required to load the new certificate. Check the printed
fingerprint and reimport the new certificate before reconnecting. For an
installation not yet deployed, renew using the staged CLI and then retry the
installer; there is no installed service to restart yet.

The interface is bilingual: English (UK) and Russian are chosen on the first
screen. It uses a centred frame capped at 80 columns, a fixed header, a
terminal-sized body and a footer of clickable action buttons and their keys.
Every button is keyboard-focusable with Tab and the arrow keys; Enter activates
it. Selections use Bubbles list components with a pointer and checkbox column;
enter or space checks the focused row, including in the ADB and TCP chooser,
matching the options form and app picker. The focused row is highlighted. List
keys never submit an operation; use the visible action button for that. **Back**
on Wi-Fi returns to the password screen and on Apps returns to Wi-Fi, by
keyboard or mouse; Fat Capsula's address Back returns to the device selection
because it has no firmware subpage. Pressing
down at the last list row, or an arrow on a page without a list, enters the
button bar; left/right then moves between buttons. Arrow up/down from a focused
text field leaves it: stacked fields move between fields, and a single-field
screen moves to the action bar. The installation-stopped screen presents its
recovery actions as buttons that run on Enter/Space; it, the SSH host-key
prompt and the stop dialog have no bottom button bar. When a screen's only
action is **Quit the installer**, that button is permanently focused.
Installation progress is a stepper
showing the completed, current and upcoming steps. The raw log is hidden by
default: use the **Show log** button or press `l` on the progress screen; it
replaces the body with the percentage bar and log viewport. Operations that
change the device keep back/retry available where returning is safe. The
options form is driven by Up/Down plus Enter/Space. Ctrl-C (or Esc while a step
is running) opens a stop dialog; stopping cancels the step and exits. Ctrl-C
again on that dialog stops immediately. Stopping a detached deployment still
leaves the device-side script running, as described above.

## Cleanup is retire-only

Standard stock deployments leave the vendor Bluetooth hook unchanged. The pre-listed
`S99sysmon.sh` dispatches to `/etc/init.d/S99capsulad.sh`; the exact original
supervisor is saved under `/data/capsulad/vendor-init/`. Run
`/etc/init.d/S99capsulad.sh disable` to hand control back, or use `enable` to
resume. Alpine instead uses its OpenRC service.

### Upgrading `/data/capsdemo` on stock firmware

Use a current installer and the matching stock core bundle for your device.
The installer backs up the old data tree and boot files off-device before showing
the review. Confirm **Install capsulad** to move the existing tree to
`/data/capsulad`, restore the exact stock `S99btctl.sh` from `/rom`, and install
`S99sysmon.sh` and `S99capsulad.sh`. Existing applications, settings, credentials
and assets move with the tree; selecting a new password still changes it.
ADB may disconnect during the detached operation. Wait for the result; do not
reboot the speaker or start another deploy while it runs.

If the new service fails, the deployer stops it and restores the old root,
binaries, runtime and boot hooks before starting the old service. If stopping
or restoring the service cannot be confirmed, the deployer reports the uncertain
state and keeps its recovery staging. Keep the off-device backup even after
success. This is not a power-loss recovery mechanism.

Migration is based on the detected layout, not the board model. It requires the
recognized legacy `S99btctl.sh` and original scripts under `/rom/etc/init.d`.
It refuses conflicting roots, disabled legacy installs, unknown hooks, and
installs under `/data/local/capsulad`. For those, back up `/data` and
the original init scripts off-device, use the legacy service's `disable`
command, and restore the exact original `S99btctl.sh` and `S99sysmon.sh` from a
trusted backup or the lower image. Verify the stock assistant is running and
the legacy feeder has exited before moving the backed-up legacy tree off the
device. Never substitute a guessed vendor script.

### Upgrading from v1.0.0

Releases after v1.0.0 hash the administrator password with
PBKDF2-HMAC-SHA-256 instead of v1.0.0's Argon2id. The installer identifies the
installed release with the public `capsulad-cli version` output and the target
with the release manifest's `version`; it does not inspect the credential file.

- **Strict SemVer precedence.** A migration requires the target to be strictly
  newer than `1.0.0` by full SemVer precedence (prerelease and build metadata
  included). A `1.0.0` target, a `1.0.0` prerelease, an equal-precedence build
  with metadata, an older release, and an unknown local/debug marker all keep
  the stored credential.
- **Keeping the password on a v1.0.0 upgrade** asks for the existing password
  on a masked screen. Ordinary printable-ASCII passwords use the released
  1024-byte one-line range and travel with `-password-stdin` to the pushed
  staged CLI (`auth verify-password`) against the reviewed data root before
  anything is written. Press **ctrl+e** for an explicit encoded mode: the field
  accepts canonical padded standard Base64 of the exact password bytes
  (including CR, LF, NUL, tabs and invalid UTF-8), decodes it once, and sends
  it with the explicit `-password-stdin-base64` flag. Ordinary input is never
  decoded. If the CLI does not advertise that flag, an exceptional password
  fails before any credential command runs instead of being sent lossily.
  Then the deployment runs with no credential change. Only after the deployer
  exits 0 and the Web UI health check passes does the installer run the
  installed CLI's `auth migrate-password` with the same framing. The plaintext
  travels on stdin and is never placed in argv, the log, or a rendered screen.
  The preflight callback is scoped to that deployment, so it does not keep the
  plaintext attached to the installer afterwards.
- **Encoded password prompt.** The Base64 mode is explicit (`ctrl+e`), uses a
  masked field, requires canonical padding and rejects spaces or alternate
  spellings. It is never inferred from ordinary one-line input. The CLI bounds
  the encoded frame at 1368 characters and the decoded value at the released
  1024-byte ceiling; transport CRLF or a missing final newline is normalised
  without touching payload bytes.
- **No migration-only fast path remains.** Every attempt runs the supported
  deployment. The installer never infers acceptance from the
  `capsulad-cli version` output, the additive `password scheme: argon2id` line,
  or `/healthz`: the deployer installs the target CLI and starts its listener
  before it accepts the deployment and drops rollback state. A retry after any
  error redeploys; it does not guess from installed state. The device-wide lock
  rejects that retry while an earlier detached deployer is still running, and
  an interrupted attempt whose outcome is unknown is left locked for manual
  recovery.
- **Recovery is health-gated and lock-bounded.** After the worker publishes a
  terminal `exit=0`, the installer verifies the pinned HTTPS `/healthz`, then
  performs any deferred password write or legacy-hash migration, and only then
  releases the lock. If health or credential finalization fails, it releases
  the lock at that known terminal boundary and the next retry runs a full
  deployment again. `password scheme: pbkdf2-sha256` means nothing remains.
- **Replacing the password defers on every configured device.** Any newly
  chosen password waits until after the health gate, even when the installed
  and target release labels match. An old certificate and credential stay in
  place during the deployment so a rollback still authenticates; the installed
  target CLI then writes the new password with its own KDF. Nothing
  incompatible is written while a rollback is still possible.
- **Post-deploy commands use the installed CLI.** After a deployment, Wi-Fi,
  app, certificate and credential commands use `<data-dir>/capsulad-cli`, not
  the attempt-specific staging copy, which is cleaned after release.
- **A target release without the two credential commands** is not migrated.
  The installer logs that the existing v1.0.0 credential is preserved; the new
  daemon keeps verifying it, and the installer never resets the password.
- **Stock root relocation**: verification uses the reviewed root
  (`/data/capsdemo` or the canonical path); the post-health migration uses the
  installed, relocated CLI and canonical `-data-dir`.

The migration writes through the device CLI only; credential JSON and daemon
private APIs are never read or edited. A wrong existing password stops before
the detached launch. The legacy hash remains on the device until a successful
migration, so the old binary can authenticate if a deployment rolls back.

## Release channels

The core and the apps are separate release channels.

### Core release

A `vX.Y.Z` GitHub release carries one `release.json` and one deployment bundle
per platform. It carries no app archives. GitHub release assets are flat, so
asset names use a platform prefix rather than a directory:

```text
release.json
rockchip-stock__deploy-bundle.tar.gz
amlogic-stock__deploy-bundle.tar.gz
amlogic-alpine__deploy-bundle.tar.gz
```

`release.json` schema 1:

```json
{
  "schema": 1,
  "version": "0.5.0",
  "firmwares": {
    "rockchip-stock": {
      "label": "Jailbroken stock (Rockchip RK3308)",
      "bundle": {
        "path": "rockchip-stock__deploy-bundle.tar.gz",
        "size": 40123456,
        "sha256": "<64 lowercase hex characters>"
      },
      "apps": []
    }
  }
}
```

### App channel

The rolling `apps` release is a prerelease, so `releases/latest/download/` keeps
pointing at the latest core release. It carries `apps.json`, a dated snapshot,
and app archives named by libc. Both gnu stock platforms share the gnu assets:

```text
apps.json
apps-<version>.json
apps-meta.json
gnu__org.capsulad.simon-1.1.0.tar.gz
musl__org.capsulad.simon-1.1.0.tar.gz
```

`apps.json` schema 1:

```json
{
  "schema": 1,
  "version": "2026.11.23.1",
  "core": "0.5.0",
  "firmwares": {
    "rockchip-stock": {
      "label": "Jailbroken stock (Rockchip RK3308)",
      "apps": [
        {
          "id": "org.capsulad.simon",
          "version": "1.1.0",
          "path": "gnu__org.capsulad.simon-1.1.0.tar.gz",
          "size": 123456,
          "sha256": "<64 lowercase hex characters>"
        }
      ]
    }
  }
}
```

Every `path` is relative to its channel root, uses forward slashes and may not
escape it. `firmwares` may carry any subset of the four known platform keys.
Both manifests reject an unknown schema, an empty version, duplicate app IDs,
malformed hashes and unsafe paths before fetching anything. The app archive is
downloaded only after the core bundle; a missing app channel falls back to the
core manifest's app list for compatibility.

`apps-meta.json` is an optional sidecar beside `apps.json`. Staging extracts
the `name` and `description` from each package's root `manifest.toml` into it,
so the installer and the daemon-built Web UI catalog display package text
instead of a hardcoded catalogue. It is kept out of `apps.json` because shipped
installers reject unknown fields there; an installer or daemon that predates
the sidecar never requests it.

```json
{
  "schema": 1,
  "apps": {
    "org.capsulad.simon": {
      "name": "Simon Says",
      "description": "Colour-and-tone memory game on the Capsula Mini: repeat the growing LED-ring sequence with the four side keys."
    }
  }
}
```

The sidecar is advisory: a missing or invalid file leaves the installer's
built-in labels in place, and the Russian catalogue remains a translation
overlay because package manifests carry only one language.

### Offline trees

With `-artifacts DIR`, a `release.json` at the root is used and every artifact is
re-hashed before use. If `apps.json` is present beside it, that app channel is
used; otherwise the core manifest's apps are used. `apps-meta.json` beside it
supplies package labels when present. If `release.json` is absent
the installer discovers the nested tree: each known platform directory must
hold `deploy-bundle.tar.gz` (or exactly one other tarball) and may hold
`apps/<id>-<version>.tar.gz`. Sizes and SHA-256 digests are computed locally;
the resulting manifest is the same shape.

### Staging releases

`cmd/stage-release` and `cmd/stage-apps` are build-host tools. They copy and
hash artifacts and merge one platform into the channel manifest without
dropping other platforms. `-flat` writes GitHub-release asset names:

```sh
cd installer
go run ./cmd/stage-release -flat \
  -out ../dist -version 0.5.0 -platform rockchip-stock \
  -bundle ../build/gnu/release/deploy-bundle.tar.gz

go run ./cmd/stage-apps -flat \
  -out ../dist -version 2026.11.23.1 -core 0.5.0 \
  -platform rockchip-stock -libc gnu \
  -apps ../build/gnu/release/apps/org.capsulad.simon-1.1.0.tar.gz,...
```

Build the core bundle with the device CLI included when staging a release the
installer can deploy. The bundled CLI must support the secret-safe
`settings app APPID KEY@-` form, `-password-stdin`, and (for exact legacy
credentials) `-password-stdin-base64`; build the bundle from the matching CLI
revision. `stage-release`
copies files; it never compiles or packages an app. `-apps` may be omitted for a
bundle-only platform; the manifest then carries an empty app list.

Both staging tools read each app archive's root `manifest.toml` and merge its
`name` and `description` into `OUT/apps-meta.json`. An archive without a root
manifest, with an ID that disagrees with its filename, or with a blank name
fails staging instead of publishing an unlabelled app. A bundle-only staging
run leaves the sidecar untouched.

## Security model

- **TLS with normal verification.** Manifest and artifact downloads use HTTPS and
  the host's trust store. Loopback HTTP is accepted only for a local test server.
  A custom `-release-url` must be HTTPS unless it is loopback.
- **Integrity, not provenance.** SHA-256 digests come from the same release
  channel as the files. They detect corruption, truncation and a swapped cache
  file; they do not make a compromised upstream trustworthy. Releases are not
  signed yet.
- **Size caps and atomic writes.** Bundle 512 MiB, each app 256 MiB. Downloads
  are streamed to a temporary file, hashed, checked against the declared size,
  fsynced and renamed. Cached files are re-hashed before reuse.
- **Downloaded host files are never executed.** Bundles are read with Go's tar
  and gzip readers. The device CLI is extracted as data and pushed; only the
  device runs it.
- **Hardened staging.** `/tmp/capsulad-installer` is created or verified as a
  real directory owned by the current (root) user, mode 0700, with symlinks and
  foreign owners refused before the bundle, CLI, script or log is written.
- **SSH trust on first use.** The first key is shown as a SHA-256 fingerprint and
  pinned in `<config-dir>/known_hosts.json` (mode 0600). Any later mismatch
  fails the connection; the pin is never overwritten.
- **Secrets stay off host argv and logs.** Admin passwords and Wi-Fi
  passphrases use `-password-stdin`; Marusia session values and VK tokens use
  `settings app APPID KEY@-`. The device CLI reads the value on stdin, so only
  the key name is in argv. The host argv, installer logs and error messages never
  contain the value. The generated password is shown on this screen; copy it
  before continuing. A v1.0.0 password kept across an upgrade is read on a
  masked screen that accepts the released 1024-byte range. Printable one-line
  values use `-password-stdin`; exceptional bytes use the explicit `ctrl+e`
  encoded mode and `-password-stdin-base64`. The value is verified with
  `auth verify-password` and migrated with `auth migrate-password`. It is never
  rendered, copied or logged, and the installer never reads the credential
  JSON.
- **Web UI trust anchor.** After `auth init`, `/healthz` is polled with the
  device's `<data-dir>/security/server.crt` as the only root and normal hostname
  verification. `InsecureSkipVerify` is never set.
- **ADB peer identity is best-effort.** ADB has no cryptographic device
  authentication. The installer records the serial (device-tree, `ro.serialno`,
  `devinfo`) plus hostname before deploying, shows it, and re-reads it after the
  restart; a changed serial aborts before further secrets are sent. With no
  serial it warns and requires an explicit acknowledgement. A LAN impostor that
  answers at the same address can still be accepted when no serial exists or
  before the first check; use SSH or a trusted network for that guarantee.

## Device tool assumptions

The installer runs POSIX shell on the device and reads files; it does not assume a full
userland. Notably, the root check needs no `id`/`whoami`: the uid comes from `id -u` when
present, otherwise `/proc/self/status`, otherwise the `/` owner probe.

| Dependency | Used for | If absent |
|---|---|---|
| `sh`, `[`/`test` | every step; both vendor boot hooks are POSIX shell | unsupported image |
| `cat` | firmware, identity, certificate and deploy-log reads | detection fails before anything is changed |
| `tar` | stock pre-change backup | the backup fails before the deployment starts |
| `df -Pk` | free-space preflight | the preflight fails; the deployment is not started |
| `stat -c %s` | installed daemon size | `wc -c` fallback |
| `mkdir`, `chmod`, `rm` | staging, script mode, log cleanup, one-shot startup marker | the step fails with the device's own error |
| `start-stop-daemon` | detached deployment | `setsid sh` fallback (Alpine gets it from OpenRC) |
| `id -u` | root check | `/proc/self/status`, then the `/` owner probe |
| `getprop`, `devinfo`, `uname`, `hostname` | identity and architecture | optional; only the identity continuity check weakens |
| `stty` | raw pty backup fallback | `adb exec-out` when adbd supports it |

Checked against the Buildroot 2022.11.1 default BusyBox config and an Alpine 3.24 BusyBox
1.37 container with `openrc`. The read-only run against the unit already streamed and
validated the vendor backup, so `cat`, `tar` and `df` are device-proven there; the unit's
trimmed BusyBox is known not to ship `id`, which the staging check now handles.

## Rollback

| Platform | Command |
|---|---|
| Rockchip stock, Fat Capsula stock, Amlogic stock | `/etc/init.d/S99capsulad.sh disable` |
| Amlogic Alpine | `rc-service capsulad stop && rc-update del capsulad` |

On stock, `disable` stops the daemon and starts the preserved vendor supervisor;
the dispatcher remains installed and delegates back while disabled. The
pre-change host backup is essential for recovery if the preserved script or
boot files are damaged; the installer does not delete the data directory.

For USB rollback, reconnect the same cable and use the exact serial chosen by
the installer, for example `adb -s <serial> shell /etc/init.d/S99capsulad.sh disable`.
Do not use an unqualified `adb shell` when multiple devices are attached.

## Known limits

- The original **Capsula is disabled**: no maintained firmware image exists for
  this installer.
- Stock installation requires **ADB**; there is no stock SSH path.
- A deployment interruption is recovered by reconnecting and reading the
  attempt-specific `/tmp/capsulad-installer/deploy-<id>.log`. A live
  `/tmp/capsulad-installer/deploy.lock` makes a new attempt refuse rather than
  overlap; the detached worker may still be running after the interface is
  gone. If the host or worker crashed, the lock is deliberately not reclaimed
  automatically: verify with `ps` that no `capsulad-cli deploy` is running,
  inspect `deploy.lock/owner` and the attempt log, then remove the lock
  directory by hand (or reboot, which clears `/tmp`). Start the stack with the
  platform's init script, not by running the daemon by hand.
- `app list` is plain text with the app ID as the first column; the installer
  parses that column rather than expecting JSON.
- `auth status` is parsed from the real `admin password set: true|false` line
  and, when present, the additive `password scheme: argon2id|pbkdf2-sha256`
  line; unrecognised output is treated as no existing password, so a fresh
  `auth init` runs. A v1.0.0 CLI has no scheme line, so only its reported
  release version identifies it as legacy.
- Keeping an existing password keeps its existing server certificate. If the
  device address changed since that certificate was created, the pinned health
  check can fail until the certificate is regenerated with `auth init`.
- Wi-Fi scan support is firmware-dependent; the manual SSID path is used when
  the device reports `scan_supported: false`.
- Encrypted SSH private keys are not supported; decrypt one for the installer or
  use the password path.
- The stock backup uses `adb exec-out` when the device adbd supports it. Some
  Rockchip stock images reject both `exec-out` and non-pty shells, so the
  installer falls back to a raw pty (`stty raw -echo`) and requires the remote
  success marker plus gzip/tar validation. A dropped link is never accepted as a
  complete backup.
- The stock preflight uses the bundle's declared daemon size and the installed
  daemon size. The deployer re-checks at deploy time and remains authoritative.
- Nothing is moved or deleted to make space; when the check fails, the user
  decides whether to abort.

## Troubleshooting

| Symptom | Action |
|---|---|
| `adb` not found | install Android platform-tools or pass `-adb` |
| `prepare ... exited 1` with a `capsulad-installer:` reason | act on the named check: run the shell as root (the reported uid is non-zero), remove a symlinked or foreign-owned `/tmp/capsulad-installer`, or free `/tmp` so the staging directory can be created |
| `prepare ... exited 1` with no reason at all | a legacy adbd merges stderr into stdout; the installer now shows that merged output, so re-run and report the missing line together with the device firmware |
| `unauthorized` | the jailbroken image must expose authorised ADB; the installer does not wait for a consent prompt. Re-apply the jailbreak ADB overlay or check the host adb keys |
| SSH host key mismatch | re-flash or remove only that host's pin from `known_hosts.json`; never accept a changed key blindly |
| Device disappears after deploy starts | normal; wait, then re-enter the same IP, or join the setup AP (portal `http://192.168.4.1`) |
| Deploy refused for free space | the deploy log in the error screen shows the deployer's numbers; nothing was deleted |
| `BUNDLE_CLI=1` error | rebuild the bundle with the device CLI included |
| Web UI TLS error | download `/api/cert.pem` and install it as trusted, or verify it with `capsulad-cli cert status` |

## Tests

```sh
cd installer
go test ./...
go test -run TestFakeFlow ./internal/install
go vet ./...
```

`TestFakeFlow*` covers the full stock happy path (detection, backup, detached
deploy, auth, pinned health check, Wi-Fi, ordered app install, Marusia
migration) and the failure paths (deploy exit ≠ 0, auth failure, missing
artifact, unconfirmed deploy, token handling). `TestLegacyUpgrade*`,
`TestRecoverPlan*`, `TestEvaluateCredentialMigration`,
`TestSetPasswordInstalledUsesCanonicalDataDir`,
`TestLegacyStockUpgradeMigratesCanonicalCredential`,
`TestAdoptInstalledCLIAfterStagingIsGone`,
`TestRetainedPassword*`, `TestBase64RetainedPassword*`,
`TestOlderBundleWithoutRearm*`, `TestRecoveryRequiresHealthBeforeCredentialWrite` and
`TestRecoveryMigratesOnlyAfterHealth` cover SemVer precedence, staged
verification, health-gated recovery, post-health migration, installed-CLI
adoption, the 1024-byte retained password and stock relocation. Tests use fake devices and in-process TLS
servers; no real device or external network is needed.

On macOS the test suite needs cgo enabled (the default). Go 1.22's internal
linker omits `LC_UUID` from the test binary on current macOS, so
`internal/linkext` imports a cgo package and forces the external linker.
