# OpenCapsula

[OpenCapsula](https://github.com/yawaflua/OpenCapsule) is a first-party
`voice_assistant` client for an OpenCapsule server. A framework activation opens
the ring, captures the request with a shared speech-band endpointer and streams 16 kHz mono
PCM to the server's `/v1/stream` websocket. The reply plays through the framework
playback endpoint; the server can also ask the speaker to read the volume, control
a Bluetooth source or end the conversation.

The app is supervised like any other package. It is not a system app and does
not replace the daemon or its bundled providers.

**Release prerequisite:** Rebuild and install both the capsulad core and its
matching native SDK runtime before offering app version 0.2.0. The core must
provide the `system.ring.assistant.*` presentation presets,
`AssistantService.ControlSpeaker`, quiet captures, and default-assistant
microphone admission. The native runtime must carry the matching quiet-capture
and default-assistant audio capture descriptors, and the appended
`call_start_routed_run` ABI entry used by `apps_call`; an older runtime keeps
ordinary calls working but refuses run-bound calls with `UNSUPPORTED`. The app
does not substitute older ring presets or fall back to unguarded microphone
capture.

## Operator setup

1. Install the matching core and native runtime above, then install and select
   the package as the speaker's voice assistant:
   ```sh
   capsulad-cli app install org.capsulad.opencapsula-0.2.0.tar.gz
   capsulad-cli app start org.capsulad.opencapsula
   ```
   The Web UI's application page and the assistant selection use the same
   `voice_assistant` role.
2. Open the OpenCapsule server's panel and copy the device stream URL and the
   device token. The default server URL assumes the server runs on the speaker
   host at port 8080; a typical LAN deployment is
   `ws://192.168.1.10:8080/v1/stream`. Use `wss://` when the server terminates
   TLS with a certificate the speaker's system trust store accepts, or supply
   additional PEM-encoded trust roots in **Custom TLS CA**.
3. Set **OpenCapsule server URL** and **Device token** in the app settings. Both
   are validated on the next settings snapshot; an invalid URL or a field of the
   wrong JSON type is rejected and the last good value stays in effect. A new URL
   or token immediately reconnects the link; other connection settings do too.
   **Test connection** checks the configured endpoint and device handshake;
   **Connection status** reports connecting, connected, or unauthorized.
4. Optionally set language, location, and IANA time zone, and choose whether to
   enable local follow-up questions. Separately opt in to spoken
   replies to server announcements if desired. Leave **Device ID** empty to use
   the framework's stable device ID.

The package has no assets and no writable data directory. The token is stored by
the framework as a masked setting and is delivered in clear only to this app; it
is sent in the websocket and same-origin media request `Authorization: Bearer`
headers. Both requests use the URL and token snapshot taken for that connection.

## What a turn does

- Any framework activation (`wakeword`, touch or API) begins a conversation.
- The ring presentation is opened before capture, because the framework requires
  a visible indication before it delivers microphone audio. Framework-generated
  listening follows input level; an available Fat stock listening animation
  replaces that level feedback. Thinking is a blue chase, speaking is green and
  level-reactive, errors are red and a lost link is amber.
- The microphone is opened with an explicit 16 kHz mono `PCM_S16LE` preference.
  The app validates the started format and adapts other PCM16 rates or channel
  layouts to 16 kHz mono through the shared streaming resampler. A 16 kHz mono
  capture is passed through unchanged. Non-PCM16 or out-of-range formats end
  the turn.
- The speech-band endpointer keeps up to 1.2 seconds of pre-roll. Confirmed speech sends `turn_start`, then
  the pre-roll, then live PCM. For wakeword and summon turns, sustained silence
  or server `listen_end` sends `turn_end`, unless the server advertises
  `server_vad`, in which case the server ends speech (subject to the safety cap).
  For a hold-to-talk touch, the matched
  release ends input instead; a pause does not. No speech on the initial turn
  shows the error indication; a quiet follow-up simply returns to idle.
  A safety limit bounds long holds.
- Reply audio from `ready` uses LINEAR16. The already-supported 16 kHz and
  24 kHz mono formats play at their exact rate; other valid rates or channel
  layouts are adapted to 16 kHz mono through the shared streaming resampler.
  The writer paces the adapted output at real time, flushes the resampler tail,
  and drains the framework playback tail after `turn_complete` before a follow-up.
- With follow-up enabled, the app listens for another question within
  `follow_up_timeout_ms` without another wake word. No speech, a failed turn, a
  `conversation.end` command or follow-up disabled returns everything to idle.
- A new activation while thinking or speaking aborts playback, sends
  `turn_cancel`, and starts a new conversation.
- The `dismiss` action aborts listening and playback and releases the microphone,
  ring and conversation.
- Server-originated remote turns and announcements are playback-only by default.
  Opt in with `announcement_replies`, independently of `follow_up`. Only the
  selected voice assistant may open a bounded microphone window after an
  announcement requesting a reply has played and a fresh indication is shown.
  The daemon enforces the default-assistant role, visible indication, audible
  cue and mute gates; losing the role or turning off consent cancels listening.
  Only speech after onset goes to the configured server; there is no pre-roll.
  Consent to answer does not grant the server device command authority for that turn.
  The answer's `turn_start` carries `reply_to`; a declined answer sends a
  correlated cancellation. Duplicate or overlapping remote turns close the
  link for reconnect only if subsequent untagged PCM makes attribution ambiguous.

The daemon supplies the listening cue and one standard error cue per failed
activation; cancellation is silent. The app publishes the standard media-player
and managed-alarm-player interfaces. Server alarms are scheduled by
`capsulad.clock`, isolated from manually created alarms, and can use server
music with the clock's offline fallback.

## Announced capabilities

The app announces device actions in `hello.capabilities` and a small built-in
tool bridge in `hello.plugin_tools`. In the inspected OpenCapsule server source,
the server offers valid announced tools to the voice model and returns a call
as a `command` whose action is the tool name. A live v1 probe against server
revision `a17b2e757` advertised `display_show` and sent a synthesized request
to show 1234; the model sent `display_show` with `text: "1234"`. The probe
had no physical display and did not render it. This uses the server's public
plugin extension; no server plugin process, setting or configuration change
is needed. The app does not advertise the `plugins`
message feature or run third-party plugin processes.

Bridge tools are the only way the model can reach actions the server's built-in
catalog does not list:

| Tool | Behavior |
|---|---|
| `display_show`, `display_reset` | Advertised only with a usable segment display; map to the temporary `display.show` / `display.reset` overrides. Display brightness stays framework-owned. |
| `ring_reset` | Advertised only with an RGB ring; releases this app's temporary ring override. |
| `sensors_get` | Maps to the same public sensor snapshot as `sensors.get`. |
| `apps_list` | Installed apps and their declared interfaces, with live availability and the current run id from `AppInterfaceService`. Any local caller may read this. |
| `apps_describe` | Interface documentation, method summaries, semantics and the exact `run_id` from `DescribeInterface`. |
| `apps_call` | Calls one unary method on a declared interface with the `run_id` returned by `apps_describe`. The target must publish a descriptor and declare the method; the call is bound to that exact run so a replaced or stopped app cannot receive a request encoded for an older schema. |
| `framework_services`, `framework_call` | Discover and call the listed unary framework operations, including own-app run listing and explicit Bluetooth source commands, under the daemon's ordinary application permissions. |

`apps_call` returns `{app_id, service, method, run_id, result}`. It accepts only a unary method
listed by `apps_describe`, requires the interface's published descriptor for protobuf JSON, and
binds the call to the exact `run_id` returned by that description. Each call opens a fresh SDK
client for the target descriptor, so one call's schema cannot leak into another. Methods that
stream, are undeclared, or have no descriptor are refused; the target's own call handler and the
daemon's app-bus authorization still apply.

`framework_call` uses protobuf JSON and returns `{service, method, result}`.
`BluetoothMediaService.Command` directly addresses the connected Bluetooth source;
unlike `media.control`, it does not select the active standard provider first.
The daemon still enforces that `ApplicationService.ListRuns` only returns this
app's runs. Results and requests are bounded and a cancelled turn cancels the
in-flight call, but cannot undo an action already committed at the target.

The bridge deliberately does not expose every app-callable RPC:

- `AssistantService.ControlSpeaker` needs the app's live conversation grant;
  use `volume.set`, `volume.adjust` or `volume.mute` instead. The server is
  not given conversation identifiers.
- `ApplicationConfigurationService.Get`, `Update` and `TriggerAction` are
  scoped to this app. They would expose its bearer token or let the remote
  server change its connection/consent settings or dismiss its own turn.
- `RoutingService.ReleaseCapture` could release the app's listening or alarm
  captures rather than a resource created by the tool. `DiscoveryService.Publish`
  and `Unpublish` would create or remove run-owned LAN advertisements without
  a tool-owned lifetime; the app has no server endpoint to advertise.
- Streaming methods are not translated to a unary command: this includes
  watches, input, audio capture/playback, routing captures, presentations,
  conversation lifetime, discovery browsing and the app bus. Their ownership,
  cancellation and data-flow contracts cannot be represented by this bridge.
  `apps_call` provides the separately guarded unary app-interface path.
- Settings, package and process administration, wakeword enrollment/training,
  diagnostics, Bluetooth pairing/discoverability, direct master volume and
  microphone mute are administrator operations (or otherwise unavailable to
  this supervised app). `SystemService.ControlUnit` is unimplemented by the
  daemon. No administrator identity is substituted.

Tool commands require a matching nonempty identifier for a started, active local
turn. Remote playback turns do not authorize bridge actions. At most four
plugin commands may run concurrently per session; excess commands are refused.
Command workers, including refusal-result writers, are bounded at 16; a peer
that exceeds that bound is disconnected. Completion, interruption or replacement
of the wire turn cancels its outstanding commands. An already-committed
target-side action cannot be undone by cancellation.

Only the actions below can be called as device actions. Ring and display
actions are advertised only when the framework reports the corresponding
usable resource at connection time.

| Action | Behavior |
|---|---|
| `volume.get` | Reads the framework master volume as `level` 0..100; zero is output-muted. |
| `volume.set`, `volume.adjust`, `volume.mute` | Use the active authorized conversation's `AssistantService.ControlSpeaker` operation. Mute restores the prior nonzero level on unmute. |
| `media.status` | Reports the session's OpenCapsule stream, a playing or paused standard media provider, or the Bluetooth AVRCP source. |
| `media.control` | Controls the active OpenCapsule stream (`play`, `pause`, `toggle`, `stop`), or a standard provider or Bluetooth source (`play`, `pause`, `toggle`, `next`, `previous`). |
| `media.play_url`, `media.play_search` | Ask the configured server's `/v1/media` endpoint to resolve a URL or search query and stream 48 kHz mono PCM through framework playback. |
| `light.night` | Turns a temporary warm ring light on or removes it. Off leaves unrelated ring scenes alone. |
| `ring.set`, `ring.reset` | Queue or cancel a temporary scene. Brightness scales the scene's local colors, not device gain. Fixed assistant presets do not accept brightness adjustments. |
| `display.show`, `display.reset` | Queue text, clock, blank or an awake/sleepy preset, or release to the configured baseline (`face` or reset). Clock needs the standard clock provider; manual display brightness is not supported. |
| `sensors.get` | Reports available output and ambient sensor support, calibrated lux when available, effective mic mute, turn state and pending/visible app overrides. Does not read touch history or infer sleep. |
| `conversation.end` | Lets the current reply finish, then goes idle instead of following up. |

Speaker volume changes are scoped by the framework to a live authorized assistant
conversation. Bluetooth pairing, connect, disconnect and device listing are not
announced; they remain administrator operations.

Surface requests expire after 10 minutes by default (12 hours maximum).
They are queued until the conversation finishes; replies report `pending`,
not a guarantee of visible output. The framework must support quiet captures:
ordinary captures take priority and microphone admission suppresses quiet ring
output. An initially unselected capture has up to two seconds to become
selected. A preempted override ends rather than reclaiming the resource. Reset,
idle dismissal, expiry and disconnect restore normal routing without changing
the user's durable ring or display preferences.

Commands use bounded workers so a slow operation does not stall the websocket
reader. An admitted command normally receives `command_result`; results for a
cancelled plugin turn are suppressed, and overload closes the link instead of
guaranteeing a result.

## Connection behavior

The app dials through `capsulad.OpenTCP` (verified TLS for `wss`, system roots
plus optional `ca_pem`)
and the shared `capsulad/sdk/websocket` client. The production binary does not
import `net/http`, `crypto/tls` or a gRPC stack. A failed attempt backs off from
1 s to 30 s; a successful `ready` resets the delay. A framework activation wakes
a backoff sleep once, but an immediately failing dial still backs off before the
next attempt, so a broken server cannot busy-loop the speaker. A websocket ping
every 20 s with a 10 s pong deadline drops a half-open link.

## Server alarms and timers

- Each v1 `alarms` push replaces this server's managed schedule in
  `capsulad.clock`, including when the list is empty. Manual clock alarms are
  independent and are not replaced. Clock owns scheduling, display, ring and
  dismissal, including its offline chime.
- A music query is resolved through the configured server's same-origin
  `/v1/media` endpoint while the matching link remains live. Clock falls back
  to its offline chime when server music is unavailable. The requested alarm
  gain does not change master volume or override output mute.

## Known limits

- The OpenCapsule server must speak protocol version 1 on the configured path.
  Remote turns, announcements, pushed alarms and the built-in `plugin_tools`
  bridge are advertised. Third-party server or speaker plugin processes, the
  plugin catalog, server wake word and the `wake_stream` extension are not run
  or installed by this app.
- App interfaces can be discovered, described and called through the
  run-bound `apps_call` bridge: unary methods only, with the target's published
  descriptor and the `run_id` observed by `apps_describe`. A replacement,
  restart or stop is refused (`FAILED_PRECONDITION`) instead of retargeting the
  new run, so a request encoded against an older schema cannot reach it. Methods
  that are streaming, undeclared or lack a descriptor are not reachable here.
  The framework bridge exposes only the catalogued app-safe unary methods,
  not administrator operations such as install, settings updates or pairing.
- The `plugin_tools` bridge is implemented by the app itself. A server-side
  plugin can still call only the actions in `hello.capabilities`; it cannot
  invent app authority or call an administrator method through this app.
- Reply input must be LINEAR16 at 7350 to 192000 Hz and 1 to 32 channels. The
  16 kHz and 24 kHz mono formats play unchanged; every other valid format is
  adapted to 16 kHz mono. A format outside that range is rejected with a clear
  log line and the link reconnects with backoff.
- The microphone must deliver PCM16 (or leave the sample format unspecified at
  capture start) at 7350 to 192000 Hz and 1 to 32 channels. Other formats end
  the turn instead of sending a stream the server would misread. Resampled
  capture stays continuous across chunk boundaries, flushes its tail when the
  utterance ends, and discards buffered samples at a reported gap.
- If the guarded default-assistant microphone cannot open, the app declines
  the announcement answer rather than reopening an ordinary microphone.
  Bluetooth pairing and discoverability remain administrator-controlled.
- URL and search playback depend on the server's media endpoint and decoder;
  redirects are rejected and media is stopped when the device link disconnects.
  Next and previous are unavailable for the session's server media stream.

## Upstream parity inventory

Compared with upstream [a17b2e7575deff1a7bec812d40792ede8fe6517a](https://github.com/yawaflua/OpenCapsule/tree/a17b2e7575deff1a7bec812d40792ede8fe6517a),
especially its [`internal/models/message.go`](https://github.com/yawaflua/OpenCapsule/blob/a17b2e7575deff1a7bec812d40792ede8fe6517a/internal/models/message.go),
[`internal/models/command.go`](https://github.com/yawaflua/OpenCapsule/blob/a17b2e7575deff1a7bec812d40792ede8fe6517a/internal/models/command.go)
and [`internal/agent/session.go`](https://github.com/yawaflua/OpenCapsule/blob/a17b2e7575deff1a7bec812d40792ede8fe6517a/internal/agent/session.go):

| Upstream speaker feature | Capsulad status |
|---|---|
| Device hello, ready, PCM turns, transcripts, command results, cancellation, server VAD, follow-up | Implemented; transcript content is not logged. |
| Volume read/set/adjust/mute | Public conversation-scoped framework control. |
| Media status and transport | Same-origin server URL/search streaming and transport; standard app media contract and Bluetooth fallback. Available operations depend on the selected source. |
| Bluetooth pair/connect/disconnect/list | Administrator-owned pairing and peer controls; no remote peer administration by this app. |
| Remote turn and announcement | Playback by default; `announce.listen` and correlated `reply_to` require opt-in and framework mic gates. Ambiguous overlapping audio causes reconnect. |
| Pushed alarms | Managed Clock scheduling, same-origin alarm music and Clock offline fallback, independent of manual Clock alarms. See [Server alarms and timers](#server-alarms-and-timers). |
| Server wake stream and buffered idle audio | Not advertised: framework wakeword detection owns idle microphone access; this app opens capture only during a turn. |
| Ring, display, night light and sensors commands | Temporary run-owned outputs and public sensor observations; display, ring-reset and sensor tools are also announced through `hello.plugin_tools` so the model can request them. No device brightness writes, persistent night light, raw touch history, or inferred sleep state. |
| `hello.plugin_tools` and `plugin` frames | Built-in bridge only: panel-only device actions, app-interface discovery, run-bound unary app calls with a declared descriptor and catalogued framework calls. Third-party plugin processes and administrator operations are not exposed. |
| Local/catalog plugins and device self-update | Not executed: separately packaged supervised apps and administrator-managed deployment replace arbitrary downloaded plugins and self-overwriting binaries. |
| Host provisioning / root SSH | Administrator uses the framework installer and coordinated deploy CLI, not a command from the server. |

## Attribution

The wire protocol names and message shapes are compatible with
[OpenCapsule](https://github.com/yawaflua/OpenCapsule), licensed under the Apache
License 2.0. This app is an independent implementation; the reference was read
for protocol compatibility, and no source file was copied. See the repository's
`LICENSE` and the upstream `AUTHORS` file for the reference project's notices.
