# Speaker behavior

The physical-speaker contract of Capsula Mini: clock/timers/alarms, input, assistant turns, audio,
mute/volume/brightness, ring ownership, Bluetooth feedback, and app start/stop. It binds every layer
from routing to driver submission; acoustics and photons are separate, explicitly marked gates.

## Fat Capsula notes

Fat Capsula has no segment display. Clock provides timers and alarms, with ring and
sound alerts until dismissal, but no stopwatch. It has no `/dev/topleds` and no known software-controlled
microphone GPIO gate. Capsule-14 operator observations establish EV_SW bit 4 = 0 muted
and 1 unmuted, a clockwise G/R/B ring and the
touch transform `x = rawY`, `y = 1 - rawX`. Unknown switch state fails closed, and physical mute
combines with the independent software preference. These mappings are assumed on
hardware-matched Capsule-15, not verified there; its radio/boot behavior is also unverified.
The switch silences the stock `speex` capture path on Capsule-14; see
[verification](VERIFICATION.md#fat-capsula-jailbroken-stock-host-verified-hardware-gates-open).
An electrical cutoff remains unverified. The verification record separates operator testing
from host evidence.
Fat microphone mute is the OR of the physical switch and software preference. Each subsequent
effective-state edge plays the corresponding mute/unmute cue through normal
framework playback, not preference writes that leave the effective state
unchanged. Startup and the first resolution of an initially unknown physical
switch are silent; unknown or disconnected switch state fails closed.
On Fat, touch volume feedback uses a transient framework ring capture when the stock image
retains `/usr/share/voice-agent/led/volume.json` and `volume_mute.json`; the daemon reads them
once at startup and does not distribute them. Their absence or invalid format leaves the normal
segment OSD path in place (Fat has no segment display). The vendor's 360-frame day palette is
selected by integer volume; zero uses its mute animation. To align progress with
Fat's calibrated ring, asset entries 0–11 map clockwise from pixel 0 (12:30)
and the wrap companion entry 12 is omitted. This differs from the stock
channel table, which directs entry 8 to the separate indicator; the framework's
volume overlay does not reproduce that entry.
The separate top indicator is the capture-only resource `light.indicator.top`.
It has no default app; any app may publish a raw RGB frame, and the built-in
Ring app can extend its rendered effect to it by one logical pixel. The
indicator is red while the microphone is effectively muted and follows the
boot ring's blue-teal fade. Its brightness follows the ring. Raw app
presentations, mute and boot captures take priority over the Ring app
extension.
The ring uses the recovered 330 ms fill, 270 ms hold and 730 ms fade defaults; the sole output
loop samples at the assets' 16.6 ms cadence, subject to hardware write latency. A new step
preserves the current frame and retargets from it; a repeated level extends the indication.
That retargeting and fade are framework approximations, not proven stock continuous-adjustment
behavior. Mute follows the stock JSON timestamps. Optical parity has not been verified.
Release restores the selected baseline, including when another capture obscures the indication.

On Mini profiles, a physical volume step shows a ring overlay and, when
available, a concurrent segment percentage. RK3308 Mini stock optionally
reads the installed `volume.json` and `volume_mute.json`; neither is
distributed. The day table has one frame per integer percent. It fills
outward from logical pixel 6 and shifts from blue-teal through green and
amber to red-orange. At zero, the ring plays the stock cyan volume-mute
pulse while the display shows `0`; this is not a microphone-mute cue.
The ring uses a 330 ms fill, 270 ms hold and 730 ms fade, or the mute
table's timestamps. The fill, hold, fade and retargeting are framework
approximations, not verified Mini stock timing. The night table is not used.
Without valid stock assets, Mini uses green clockwise progress from pixel 0 (centered at 12:00)
with a proportional leading pixel and an empty ring at zero. Repeated steps
refresh the segment and fallback ring for 900 ms after the last step.
Cancellation and expiry restore the selected baselines. Ring
progress is below other ring captures, so a captured microphone indication
remains selected. Mini ring progress yields before microphone admission and is
skipped during admission and while audio input is active, to protect a
microphone indication supplied by a baseline; segment feedback remains
available. An unavailable display does not prevent the other from showing
feedback.


## Interaction contract

- **Idle baseline.** The selected clock/ring provider supplies the baseline. Choosing no provider
  means a physically blank output — an explicit all-zero frame, not a frozen last frame — and
  survives restarts; only a genuinely new settings store is auto-seeded. An explicitly selected
  ring effect resumes after an interruption and is never forcibly switched off. A ring app active
  window (`schedule_enabled` with local `HH:MM` bounds) turns the baseline into an explicit blank
  frame outside those hours while volume, mute, alert and application captures keep priority; the
  selected effect returns at the next boundary without reopening the presentation.
- **Mic mute feedback.** The ring fades in over 250 ms on effective mute: Fat lights four red
  pixels (logical indices 4–7) and Mini keeps its three red pixels (5–7). With **Dim the mic mute
  indicator** set to a delay, the bright ring fades out after that delay. Fat releases the ring
  to its selected baseline and keeps the separate top indicator red. Mini lights pixels 11 and 1
  (11:00 and 1:00) at 50% red intensity and pixels 10 and 2 (10:00 and 2:00) at 25%, symmetric
  around pixel 0 at 12:00, subject to the configured ring brightness. **Never** keeps the
  bright pattern; a stored **Immediately** policy starts in the dimmed state. Changing the
  setting while muted applies the new policy and
  restarts its delay. Another capture can obscure ring feedback. Unmuting fades out any remaining
  mute lights and releases their captures, restoring the selected outputs.
- **Idle work.** Blank and static outputs render on changes to content, ownership or brightness;
  animated baselines and overlays keep their normal cadence. The output writer still answers the
  watchdog while idle. The mixer waits when no playback is open; it opens the backend only for PCM
  and releases it after the last playback, allowing already submitted audio to drain. Capture and
  wakeword inference keep their existing timing and privacy gates.
- **Volume save.** The accepted level and its feedback change immediately. Volume-only changes
  share one disk write per 1.5-second window, and an orderly shutdown saves a pending level.
  An abrupt power loss before the write can restore the previous saved level. A volume-only write
  validates only the volume field, so a stale unrelated provider selection cannot block it.
- **Build provenance.** App details show a status badge, detail, subject SHA-256 and, when known,
  the verified caller/source repository, workflow and commit. Verification always uses the fixed
  HTTPS origin `https://capsulad-provenance.vercel.app`, compiled into the daemon and CLI; there is
  no flag, environment variable or data-directory setting that changes or disables it.
  Provenance is checked once while a package is staged for installation, and the verdict is
  persisted with the installed identity. All `TOPIC_APPLICATION` snapshots and watchers, and the
  read-only `GetBinaryProvenance` API, show that stored result; there is no manual verification
  action in the Web UI or CLI. App launch and other lifecycle actions never wait for the verifier.
  The check covers the canonical archive digest for an official first-party package or the
  declared bundle for a third-party native package. A verified attestation shows **Verified**; no
  matching evidence (including an older release without attestation) shows **Not provided**; a
  rejected attestation or malformed declared evidence shows **Verification failed**; an
  unreachable verifier shows **Unverified**. A compiled-in application such as Clock or Ring shows
  the distinct **Built-in** status and makes no online check. Stored verified evidence is
  downgraded if its verifier origin or signing policy changes; reinstalling records a new outcome.
  These statuses never block launch or service access.
  Verified provenance is evidence of build origin and integrity under the configured trust policy,
  not a promise that the software is safe. See [ONLINE_PROVENANCE.md](ONLINE_PROVENANCE.md).
- **Install provenance check and confirmation.** Installing or replacing a package runs one
  bounded check against the exact staged artifact before the atomic swap. The check never modifies the staged tree, the previous installation or app
  settings; a verifier timeout, outage or unauthenticated response yields unverified.
  Cancelling before commit leaves the previous installation untouched. A successful install
  records the outcome durably against the exact installed bytes, outside the package directory.
  The record survives a daemon restart and a device reboot; replacing the app with different
  bytes, including the same ID and version,
  invalidates it, and uninstalling removes it. Installation remains an integrity and format gate;
  evidence itself never decides installation, though a native artifact without readable evidence
  requires explicit consent. No result changes launch, sandboxing, routing or service access.
  A native executable package whose exact staged artifact has no actually readable attached
  `[github_attestation]` bundle and no successful externally verified official evidence requires
  an explicit confirmation in the Web UI and in the CLI; when the verifier is unreachable, no
  external official evidence can be obtained, so such a native package takes this path.
  An in-toto statement with `type` instead of `_type` does not suppress the warning. The warning is
  exactly:

  > This application is a binary executable without GitHub build attestations. Its source code
  > and build process cannot be independently verified, which may pose a risk to your privacy.
  >
  > Are you sure you want to install {application_name}?

  `{application_name}` is the manifest display name. Cancel or **No** is the safe default; a
  dismissed dialog, declined prompt, end of input or non-interactive caller without the explicit
  override installs nothing. A script package never receives this missing-evidence warning, and a
  package with an actually readable attached bundle is evaluated against it instead. The
  acknowledgement is bound to the exact staged digest: a retry with different bytes is rejected and
  needs a new install attempt. The CLI override for a deliberate non-interactive install is
  `capsulad-cli app install PATH -allow-unattested`; an automated release installer that trusts
  its SHA-pinned first-party artifact does not prompt. The wire contract is in
  [ONLINE_PROVENANCE.md](ONLINE_PROVENANCE.md#installation-checks-and-confirmation).
- **Provider stop and recovery.** A killed, crashed or framework-disconnected selected default
  provider (display, ring or assistant) is restarted immediately; later abnormal exits back off
  1/2/4/8 s and the manifest does not need `restart_on_failure`. Backoff resets only after 30 s of
  continuous READY, so a ready-then-crash loop keeps backing off. "Stop" on a selected provider is
  therefore a restart, shown as **Restart** in the Web UI. Deselecting it, choosing **none**,
  uninstalling it or shutting the daemon down is the durable off switch: selected-origin and forced
  recovery relaunches re-check selection before starting, regardless of `restart_on_failure`; a
  never-selected manifest restart keeps its ordinary contract. A manual or wakeword activation after
  recovery routes to the fresh ready run. A stored display, ring or assistant selection whose
  application package is not installed is cleared with a log entry at boot and after an uninstall;
  unrelated settings stay writable even before that reconciliation.
- **App boot preference.** Administrators may persistently override an external non-background
  application's manifest boot default. The change affects the next daemon start, not the current
  run. Selected providers still start independently; background and built-in apps always start.
- **Timer.** The nearest running timer appears on the segment display and takes an orange ring
  capture (RGB 255/96/24). The ring starts full; pixel 0 is the logical top reference, indices
  increase clockwise, and pixels extinguish in the order 0, N−1, N−2, …, 1. Physically, on
  Capsula Mini pixel 0 is centered at 12:00 and pixel 1 at 1:00; on Fat Capsula pixel 0 is
  centered at 12:30 (15° clockwise from 12:00), with 12:00 between pixels 11 and 0. Another
  application's capture may interrupt it; the countdown resumes when that capture ends.
  Cancelling releases the countdown.
- **Timer completion.** 00:00 with a blinking colon, an orange ring pulse, and a jingle that repeats
  until dismissal. Timer and alarm alerts do not silently expire; the clock's blinking digits never
  reset the ring pulse phase.
- **Stopwatch.** A running stopwatch shows elapsed time and holds an orange whole-ring pulse; the
  nearest timer countdown takes precedence. A single circle/play-pause or centre/panel tap pauses it
  and releases the ring to the selected baseline; another tap resumes. The `stopwatch_reset_gesture`
  clock setting (`hold` by default, or `double_tap`) resets and dismisses it. This contract is
  evaluated before media: while the stopwatch owns the button a tap pauses/resumes rather than
  toggling a player, the gesture is consumed by the framework and never summons the assistant, and a
  non-matching hold or double tap does nothing rather than acting as a summon. Reset returns the
  display to the clock baseline.
- **Dismissal.** A primary-panel press, circle/talk-key press, neutral centre, or framework-owned
  tap/hold gesture dismisses sounding alerts, and that same interaction cannot also summon the
  assistant or toggle media. While a turn is in flight the same keys dismiss it through its declared
  `dismiss` action, resolving the selected assistant or the bound app that owns the capture,
  playback or ring resources; the press and its release are consumed, so a second turn cannot
  start on top of the first. Volume and microphone keys keep their safety/control functions. Full
  input capture belongs to the capturing app and no framework dismissal, volume, mute, media or
  summon action runs in that mode.
- **Overlapping alerts.** Handled oldest first rather than played over each other. A recurring alarm
  does not enqueue a duplicate alert for an already-ringing source; disabling or deleting an alarm
  dismisses its sounding alert. A physical dismissal clears sounding alerts; the service can dismiss
  one alert by ID.
- **Assistant.** A framework-owned Mini circle/play-pause (south) hold activates the selected
  assistant after 700 ms, even when hands-free detection is disabled. In hold-to-summon,
  release leaves that turn open; in hold-to-talk it ends that turn's input. On Mini, the unmarked
  centre is neutral and never activates the assistant. A short circle press toggles current media.
  In hold-to-talk mode a short primary-panel tap does not start an unpaired microphone turn either.
  The per-turn rule travels on the touch activation (`hold_to_talk`), so an assistant never reads
  administrator-only device settings, and a release is correlated with the activation and assistant
  that received its press, never a later wakeword activation or a newly selected assistant. A turn
  that ends with no recognised text and no command is reported as a no-answer with the terminal
  error indication, never as a completed turn; a turn whose session the service rejects says so,
  drops the credential and re-resolves it from the app's own settings before the next turn.
  An assistant may execute speaker volume commands only during its framework-granted live
  conversation; mute sets the durable master to zero and unmute restores the preceding nonzero
  level only if no intervening volume write superseded it. At volume zero the normal microphone
  audio admission gate still applies, so a spoken unmute cannot bypass that gate; use a physical
  volume control or the administrator UI to restore sound. The assistant cannot mute or
  unmute the hardware microphone on Mini or Fat.
- Only the assistant handling a local wakeword or touch turn may enable Bluetooth speaker
  mode, open pairing, turn speaker mode off or disconnect the phone. Pairing gives two blue
  pulses and a `bt` indication where available. Its two-minute window outlasts the turn;
  repeating the request restarts it. Speaker mode stays on afterward. An administrator can
  change discoverability independently. Turning speaker mode off closes pairing and drops
  the source without powering down BLE. Disconnect alone retains the bond and preferences.
- On connection and reconnection Marusia refreshes its alarm table and light
  settings. A refresh does not change master volume or the saved daytime clock.
  Night brightness follows the device timezone, including windows across midnight.
  Turning night mode off, ending the window or stopping the assistant restores the
  current daytime setting. A stock animation uses a temporary capture, not a
  saved effect. Dismissal, interruption or completion releases it.
- Clock owns Marusia alarm timing, the ringing indication and dismissal. When an alarm
  rings, Marusia resolves the current ringtone and streams it under a renewable lease.
  If startup or renewal fails, Clock plays its local chime while the alert remains active.
  Dismissal cancels resolution or playback. Marusia alarm volume applies to
  the stream and the chime. At zero the alarm is visual only. Reminders use
  the local chime independently of alarm volume.
  The assistants present named framework ring states through the normal ring
  capture. Listening remains visibly lit at zero level. RK3308 Mini stock
  optionally replays the installed listening intro once, then selects a stock
  palette frame from the reported input level. Fat stock optionally loops the
  installed listening animation instead of following level. Both can load
  stock ready, thinking, speaking and error tables without distributing them.
  Missing or invalid assets use generated feedback, including level-reactive
  teal listening, blue thinking, green reply and red failure. A dark stock
  listening frame is replaced by a dim teal frame. Stock effects use the normal
  output writer; capture loss, dismissal, cancellation and terminal completion
  release the presentation to the chosen baseline. This is software behavior,
  not optical parity evidence.
  OpenCapsula converts supported PCM16 microphone formats to 16 kHz mono.
  Replies at 16 or 24 kHz mono play directly. Other supported LINEAR16 formats
  are downmixed and resampled; cancellation discards buffered samples.
  OpenCapsula keeps a touch hold-to-talk turn open through ordinary pauses and
  ends it on the matching release (or its safety limit); release without speech
  produces the error indication. Its volume commands use the live
  conversation-scoped framework control, not administrator credentials. Its `media.control`
  command addresses a playing or paused standard player before Bluetooth; the explicitly
  targeted `framework_call` Bluetooth media command addresses the Bluetooth source directly.
  OpenCapsula's remote surface commands stage bounded overrides until the
  conversation releases its indication. New captures for listening and alerts
  take priority. The existing dismiss interaction stops an idle override; it
  does not also summon the assistant. Expiry, reset or link loss release the
  capture and restore normal routing without changing the configured baseline.
- **Wakewords and app binding.** A wake word can be bound to a specific app. Saying a bound word
  starts that app's turn and, if the app is not ready, the activation is dropped with an explicit
  reason and a log entry — the device does not reroute the turn to the selected assistant or to
  another word, and saying a different word is the user's recovery path. Unbound words and the talk
  key target the selected assistant; an API activation targets whatever app the named word is bound
  to, exactly like a spoken detection, and an activation whose target app is not ready is dropped
  with an explicit reason rather than rerouted. The microphone-muted switch and the global detection
  switch still gate every word; a word's own switch pauses only that word. The
  circle/play-pause dismissal resolves the app that currently owns the capture, playback or ring
  resources among the selected assistant and the bound apps.
  A newly created wakeword is installed switched off and becomes live only when the operator enables
  it and (optionally) binds an app; retraining an existing word keeps its enabled state and binding.
  Installing, retraining or deleting any word restarts detection for all words, so the device is
  deaf to every wakeword for about two seconds — the setup dialog says so before it closes. At most
  eight wake words can be installed: training a ninth is refused before the fit starts with an
  actionable message, so the operator deletes a word first. Deleting a word never deletes the
  recordings, which are shared training data.
  A recent real detection may be marked false in authenticated Settings: explicit confirmation
  saves its complete bounded processed detector context locally for that word, possibly including
  private speech. Incomplete or expired context is refused; manual activations are never samples.
  The saved take is offered on that word's next explicit retraining, where it can be excluded, and
  can be deleted in Settings. This action starts no capture or training and changes no presentation.
- **Panel keys and gestures.** Microphone mute (north), volume up (east), circle/play-pause (south),
  volume down (west), neutral centre. The panel is one `gpio-keys` node advertising `EV_SYN|EV_KEY`
  only (`EV=3`, no `EV_ABS`), so no coordinate ever exists and every gesture is inferred from
  ordered key edges. A finger swipe over the whole panel emits **exactly one** press + SYN + release
  + SYN: full-panel up reports `volume_down` (0x72), right `mic_toggle` (0xf8), down `mic_toggle` and
  left `volume_up` (0x73), while a swipe anchored at the physical centre can report the centre key
  (0x2c0 or 0x246) instead. A bare volume edge is therefore indistinguishable from a deliberate
  volume tap, so the **centre key is the measured gesture evidence on a single contact**. A
  whole-pad crossing that reports only its two end-stop edges is not distinguishable evidence:
  whatever its order, overlap or press gap, the framework treats it as two deliberate volume
  taps. **Mini single-edge physical limitation:** on real Mini hardware a physical swipe may be
  reported as a single indistinguishable key edge pair. The contract does not claim multi-contact
  swipe recognition from such evidence; only distinguishable ordered key paths produce a swipe, and
  otherwise the event remains its normal key action. No hardware claim is made beyond the observed
  reporting contract. The hardware event shape is in [HARDWARE.md](HARDWARE.md#touch-and-keys).

  **Uncaptured Mini:** each key acts on its own edge without waiting for a possible gesture.
  A centre contact followed by a volume edge or an opposite → centre → direction chain can
  resolve as a swipe. A bare opposite-volume pair stays two ordinary volume steps: its order,
  overlap and press gap cannot separate a deliberate correction from a whole-pad crossing. A
  lone edge remains its ordinary key action. This inference does not make a single reported
  physical key pair distinguishable from a tap.

  **Mini partial capture:** app-owned `center` and `play_pause` edges are buffered for bounded
  gesture resolution. A released centre waits up to 250 ms for a swipe. A winning swipe
  suppresses its buffered constituent edges; otherwise the edges are delivered in order,
  with a tap for a short standalone centre. Volume and microphone remain framework-owned.
  Uncaptured timing is unchanged.
  **Mini full capture** forwards cardinal and centre key edges immediately and adds
  centre-evidenced gestures, suppressing framework panel effects; it never invents coordinates.

  **Fat capture:** partial capture delays a single tap anywhere before delivering `center` edges
  and a tap, while a rapid double tap delivers only `play_pause` edges. Directional swipes are
  exclusive; circular movement controls framework volume rather than delivering a circle.
  A contact held continuously for 700 ms emits `hold/start` at the threshold and `hold/end` on
  its lift instead of a tap; movement that becomes a swipe or circle cancels it. A lift and a
  re-acquisition are rejoined only inside the measured 40 ms / 0.13-unit stitch window; a
  tracking-ID relabel that opens a second slot just before the old one lifts is the same
  physical contact. Any rejoin cancels its hold, so fragments cannot add up to a 700 ms hold. A
  short-gap rejoin resolves at most one tap; a tracking-ID relabel never resolves a bare tap or
  double tap, because the identity change is the signature of a truncated hold. Both recovered
  forms may still resolve an exclusive swipe or circle. Gaps beyond the stitch window stay
  separate contacts and are never stitched into a hold. With no capture, the same hold activates
  the selected assistant during the hold (or drives the stopwatch hold gesture); hold-to-talk
  ends the turn on the matching lift, hold-to-summon leaves it open, and a dismissing press
  consumes its hold and release. A hold that reaches the threshold while muted does not activate
  and is not retried on unmute.
  Full capture forwards normalized raw coordinates and the cardinal or centre key fixed at
  touchdown, with its matching release, and suppresses framework panel effects. The operator
  tested gestures and the centre radius on Capsule-14; the exact touchdown boundaries are not
  a cross-revision hardware contract. See [Fat input evidence](hardware/fat-capsula-input.md).
  **Hardware Test on Fat:** a stationary two-finger chord in full raw capture
  switches to partial gesture logging after both fingers lift; restarting the
  app restores full raw mode. In partial mode its press indication tracks
  physically held contacts through opt-in `WatchInput.observe_contacts`
  snapshots of contact IDs only; default subscribers are unchanged. The
  indication releases to black when no contacts remain. Partial-capture circles
  continue to control framework volume.
- **Cadence URL audio.** A linked server can start a direct audio URL as a standalone
  media session. Now Playing shows buffering, then playing or paused. A replacement
  must produce audio before it takes over. Unsupported content is refused without
  stopping an existing track. A voice turn can duck the session; dismissing that turn
  does not stop it. Stop, link loss and app shutdown cancel the stream. Normal completion
  drains the output and removes the player. Cadence can seek within bounded
  finite media, not live streams. An overlay plays once without replacing
  the session or claiming Now Playing. A new overlay interrupts the old one.
- **Media control.** A short circle tap toggles current media and left/right swipes skip
  previous/next. A standalone stream from an assistant that publishes a media player
  does not count as a voice turn. Its active conversation, microphone or turn capture
  still takes dismissal priority. After alert/turn dismissal and the stopwatch contract,
  the order is a playing or buffering provider, a paused provider, a connected Bluetooth source via the public
  `BluetoothMediaService`, then another standard provider. No Bluetooth provider app is bundled and
  no app id is reserved for one: when no media app is playing or paused — the normal case for a
  connected phone — the circle key and swipes drive the source through that public service, and the
  Web UI "Now playing" panel lists the same source from the same service as a framework-owned
  provider with its PLAY/PAUSE/SKIP buttons mapped onto the same commands. That panel is a
  now-playing projection rather than provider discovery (see **Web UI now playing**): the framework
  source is a row while playback is *observed* — the peer's own status, transport packet receipts or
  transport state, never this daemon's command memory alone — and, as a paused row with Play, while
  it is `observed_paused`: it was observed playing during its current connection, its AVRCP player
  still reports a status other than stopped, and it still carries its track. A Play this daemon sent
  becomes observed playback when a new peer status transition or sink receiving run confirms it.
  Status and packets from before the command do not confirm a resume; a Play the peer ignores
  leaves the row paused. A source that merely connected (even one that still reports the
  previous session's track) or is stopped adds no row and no error card, while the
  physical key and the swipes still drive it, and so does `BluetoothMediaService.GetState`/`Command`
  directly — from a framework client on the socket or from the MCP `media_command` tool, neither of
  which needs a panel row.
  Bluetooth uses
  only public BlueZ interfaces and the advertised device; a source without `MediaPlayer1` is driven
  through its public `MediaControl1`. A toggle's direction comes from the strongest available
  evidence, in this order: a direction this daemon commanded in the last two seconds (the next
  toggle inverts it, because the peer's notification has not arrived yet), then — while this daemon
  owns the acquired A2DP transport and that transport is still present and `active` — the sink's own
  500 ms packet-receipt freshness (a fresh receipt is playing, no receipt while the transport is
  owned is paused) — except that a change of the source's own `MediaPlayer1.Status` is ordered
  against the sink's receiving runs (a run starts when packets resume after more than 500 ms of
  silence, or on a new stream): a pause the source reports during the run still being received
  is paused, although its tail or the silence some phones keep sending still arrives and the
  transport stays `active` for seconds; a `playing` it reports before any audio has arrived since
  is playing; a run that starts after the report outranks it — then `MediaPlayer1.Status`, then
  the A2DP transport `active` state, then receipts again. Explicit Play/Pause/Next/Previous never
  consult that memory. The direction and the evidence (`memory|receipt|status|transport`) are logged
  at Debug; a failed AVRCP call is logged at Warn. That evidence is read-only, per connection, reset
  on stop/error/new source; absent evidence sends Play rather than inventing Pause. A recognised
  swipe reaches the current media through that same standard media contract over the app bus — a
  routed `MediaPlayerService.SkipNext`/`SkipPrevious` for an app provider, otherwise
  `BluetoothMediaService.Command` for the framework-owned source — and there is no private
  daemon→hardware path. Works with no media app installed; commands are serialized; full capture
  suppresses them.
- **Assistant feedback.** The framework plays `info.wav` when it admits capture,
  including guarded follow-ups. Apps do not add another listening beep. A failed
  activation or reply can request the short `error.wav` double tap. Dismissal,
  ordinary end of speech and idle link loss are silent. Switching off a ring or
  clock baseline preserves its provider and does not hide a microphone or alarm.
- **Server alarms.** Clock stores absolute occurrences separately for each app.
  Replacing a schedule does not edit manual alarms or dismiss an alert already
  ringing. OpenCapsula resolves requested music while Clock owns the alert.
  If the app or music stream is unavailable, Clock plays its local chime at
  the requested gain. The normal alert dismissal stops both paths.
- **Listening.** Teal tracks the framework's processed application microphone tap; blue chase covers
  the post-speech delay and reply. Onset and end are measured in sample time against a learned
  room-noise floor. An utterance ends after 700 ms in which the 300–3400 Hz band level has fallen
  clearly below the recent voiced level — a sustained voiced vowel is preserved, not treated as
  silence — and a reply needs 140 ms of modulated speech-band time or 400 ms of steady voiced level
  well above the floor. A cold-start guard keeps first speech out of the floor. No-speech turns
  cancel after the safety window and incomplete/discontinuous speech must not become an immediate
  reply. This is a level endpointer, not a speech classifier: steady loud noise at or above voice
  level beginning mid-turn is bounded by the 10 s cap and cancelled, a steady hiss/tone above 2.5×
  the floor for 400 ms can be answered, and a sustained quiet vowel below that multiple is not
  confirmed. A full-level word under external music is often buried or rejected — an accepted
  music/quiet-speech limitation, not an accuracy benchmark. Loud music or lyrics can open or satisfy
  a turn, quiet speech can be missed, and there is no automatic music cancellation, AEC or speaker
  identification.
- **Audio cues.** A volume step plays the embedded volume cue at the new level; the microphone key
  plays distinct mute and unmute cues; a Bluetooth source that connects while the speaker accepts
  inbound links (speaker mode) plays the embedded connection cue (`question.wav`) once. The startup
  jingle plays once on installation, then only when `startup_sound_enabled` is on (off by default).
  On update, the installer preselects the later-boot checkbox when the running daemon reports it enabled.
  An installer deployment re-arms the one-shot cue only when the bundled deployer supports it.
  A rejected deployment leaves the old cue state alone; activation rollback restores it. If the
  installer cannot save the later-boot preference after a healthy deployment, it shows a warning
  and lets setup continue. See the [installer guide](../installer/README.md#what-the-interface-does).
  Volume-step and microphone feedback, including the capture indication, use their authored
  level without the additional UI-sound trim; they still follow the speaker's master volume and
  mixer limiter. Startup and Bluetooth connection cues retain the UI-sound trim.
  The same installation/`startup_sound_enabled` decision shows the **startup ring introduction**:
  the whole ring lights in the aurora palette midpoint blue-teal, filling clockwise from the top
  pixel behind a soft leading edge, holding fully lit, then fading every pixel out together and
  releasing. It is a temporary framework capture on the ring, like the muted-microphone indication:
  the fill covers every advertised pixel (pixel 0 is the top reference, indices advance clockwise;
  on Mini pixel 0 is centered at 12:00 and on Fat at 12:30; nothing is
  keyed to a board name or a fixed 12-pixel run), a newer system indication or app capture takes
  selection priority, and the selected ring baseline — including an explicit blank for a closed
  active window — is selected again on release instead of a forced black frame. An explicit
  no-ring-provider choice still permits this transient framework indication on the ring (as volume,
  mute and alert indications already do); its release returns the explicit blank frame, so the
  durable choice is a dark baseline, not a ban on framework feedback.
  The timeline is a 0.7 s clockwise fill, a 0.7 s full-ring hold and a 0.5 s smooth fade: about
  1.9 s total, deliberately not the ten-second jingle. Content updates run every 30 ms under the
  output loop's 33 ms writer tick, so the transition is bounded by the physical writer. The writer
  starts before that lifetime begins, so a cold boot with slow boot-app spawning cannot consume the
  fill. The introduction mirrors the cue's own decision rather than a second rule: the installation
  marker is written only after the cue reaches the mixer, so a boot whose audio path cannot open
  does not consume the one-shot cue and retries both the jingle and the introduction on the next
  boot; once the marker exists, a boot with the startup sound off shows neither. Shutdown,
  cancellation and a superseded introduction invalidate the frame generation, so a late frame
  cannot blank or release a newer owner (a newer indication merely wins selection while the
  introduction remains privately owned and is destroyed by its own release).
  Cues are framework playback streams under the master gain: they never block boot or input
  handling, and each toggle or step produces exactly one cue. On Fat, the persisted 0–1 master
  position is rounded to an integer percent and mapped through the stock PulseAudio curve,
  including its percent and PulseAudio-volume quantization and cubic gain. Other platforms use
  an exponential 60 dB taper (linear in dB, so 5% is about -57 dBFS). The resulting gain is the
  ceiling on every app's contribution, the mixer holds its output below full scale with a soft limiter, and
  the PulseAudio **sink** is pinned at unity at startup and on volume changes, so the sink stage
  cannot rescale framework output. That pin covers the sink (device) volume only: `pacat`'s
  per-stream sink-input volume is a separate PulseAudio stage that the pin neither sets nor reads
  back, so a stream volume restored by PulseAudio's stream-restore module could still rescale the
  framework's output, and it is not part of this guarantee.
- **Wi-Fi fallback and captive portal.** When no saved network connects within the bounded startup
  attempt (or none is saved), the daemon raises the setup AP instead of leaving the speaker
  unreachable: SSID from the first 32 UTF-8 bytes (rune-aligned) of the live Bluetooth adapter
  alias, WPA2 password `capsulad`, address `192.168.4.1`. The portal there exposes only Wi-Fi
  status, Scan and Connect — no administrator login, device settings, app control or system
  mutation — accepts requests only from the AP subnet with Host/Origin checks and an HMAC token
  bound to the client address and valid for 15 minutes,
  runs no script, and stops with the AP. The authenticated Web UI never offers the console's own
  network for Forget, has no remote disconnect, and forgets only inactive saved networks after
  explicit confirmation. Scan is capability-driven and may require manual SSID entry in AP mode. A
  successful join tears the AP down; a failed one restores the previous association or raises the AP
  boundedly and shows the error.
- **Web UI sign-in protection.** Login and the authenticated current-password
  check are admitted before any password hash is derived. The daemon caps a
  login body at 8 KiB and a password-change body at 24 KiB, enough for three
  maximum-length (1024-character) fields written with `\u` JSON escapes; a
  larger body is refused before parsing. It permits one derivation at a time
  and refuses a second concurrent attempt immediately with `429` and
  `Retry-After` instead of queueing it. Five failures from one socket-peer
  address pause that address for 30 seconds; a shared budget of 20 failures in
  a rolling minute pauses remote password checks device-wide until the oldest
  failure leaves the window. A successful check clears only its own source,
  and a completed pause grants a fresh per-source budget. Only the TCP peer
  address keys a budget — never `X-Forwarded-For` — so clients behind one NAT
  share a source budget and a distributed attempt spends the shared one,
  briefly delaying other clients; that is the deliberate trade for bounded
  guessing. Per-source state expires after an hour and its table is capped, so
  idle or address-rotating clients cannot pin memory. A verification-service
  failure is reported as unavailable and is not charged to either budget. The
  login page and password-change dialog surface the returned error text; other
  APIs are not rate-limited.
- **Web UI live controls.** Selects, sliders, checkboxes and the microphone gate apply immediately
  after local validation as field-scoped compare-and-swap updates with one in-flight request per
  group and coalesced slider input; the microphone control is positive (ON means enabled, labelled
  “Microphone on/off”). A failed update shows the error and re-reads the snapshot, and external
  changes update controls live. Unsubmitted text edits stay local until Save/Apply and are never
  submitted or overwritten by a neighbouring control or an incoming push. A stored non-default value
  is shown as a labelled current setting; provider dropdowns keep the explicit none choice and never
  rewrite a saved-but-ineligible app. Logs and metrics merge without discarding newer streamed entries, logs are
  capped at 400 entries (200 while paused), and a reconnect starts a new epoch. A request the daemon
  refuses (`PERMISSION_DENIED`, `NOT_FOUND`) is an inline error on that page plus a toast and
  leaves the socket, its live subscriptions and its epoch intact; only a real transport failure
  closes the socket and starts the reconnect. The wakeword area shows guided training and the real
  last 20 engine detections only.
- **Web UI surfaces.** The signed-in console has five destinations — Overview, Settings, Files,
  Access and Diagnostics. Installed app details, including each app's packaged user guide, open as
  a modal on Overview rather than a separate route. The Files page manages the shared asset store
  (size and SHA-256 per entry, upload to a store-relative path, delete). The Access page labels an
  explicit key grant as “status only”, “assistant controls” or “full administration”. The
  Overview Bluetooth speaker card shows a green `connected` chip beside the speaker-mode toggle
  when any `pairedDevices` row reports `connected === true`; its tooltip and `aria-label` read
  `Connected: <names>`, and the chip disappears when no device is connected. That chip is
  snapshot state, not a Bluetooth-policy cache.
- **Web UI core update.** Settings checks the official release channel against
  the managed daemon's board and running version. Installing requires explicit
  confirmation of the offered version. Download and deployment continue across
  the normal disconnect; acceptance is not success. Durable status reports
  downloading, deploying, health-checked success, or failure/interruption so
  the administrator can inspect the update log and any retained recovery files.
  Unsupported or unmanaged installations and boards without an offer report an
  actionable error instead of accepting an update.
- **Web UI appearance and language.** The appearance switch beside **Sign out** offers Light, Dark,
  and System. The choice is saved in the browser, not on the speaker. System is the default and
  follows the OS appearance live; Light and Dark stay fixed. A language switch beside it offers
  English (United Kingdom) and Russian; the choice is saved in the browser and applies to the whole
  console, including locale-sensitive dates and numbers. Custom app settings use the embedded
  daisyUI kit inside their isolated frame. The palette updates without reloading that frame,
  discarding edits, or interrupting a save.
- **Web UI certificate access.** The Access page offers the server certificate
  (`GET /api/cert.pem`) and the same self-signed certificate as a CA file
  (`GET /api/ca.pem`, downloaded as `capsulad-ca.crt`) to import as a client trust anchor. A
  plain-HTTP request to the HTTPS listener receives a guidance page that explains the self-signed
  certificate, shows the HTTPS address and lists the `capsulad-cli cert`/`auth` commands, instead
  of a bare TLS error.
- **Web UI app guide.** An app detail page offers its user guide — the package root `README.md`, or
  an embedded document for a compiled-in app — over the session-authenticated
  `GET /api/apps/{appID}/guide`, independent of the app's run state, so a stopped app can still
  explain its controls, launch and recovery. The response is JSON with the Markdown as text: the
  SPA renders it with interpolated text and no markup, link target, script context or network
  primitive, and no package path is exposed. Reading it changes no setting, launches nothing and
  has no app-visible side effect. A package without a guide is reported as having no guide, and an
  unreadable one (wrong file type, over 64 KiB, invalid UTF-8, empty) is reported separately
  without blocking install, launch or the rest of the page.
- **Web UI now playing.** The Overview media card is a projection of current media, not provider
  discovery. *Rows:* an application player that is `PLAYBACK_PLAYING` or `PLAYBACK_BUFFERING` (a
  started Play still waiting for audio, so a resume does not blank the card); one that is
  `PLAYBACK_PAUSED` and advertises `MEDIA_PLAY`; and the Bluetooth source while
  `observed_playing` or `observed_paused` (above). Each row carries its own `playback_state`. A
  stopped player, a paused one without Play, a phone that only connected, a provider whose players
  cannot be read and an installed app without a ready run add no row and never an error card; a
  provider with no row is omitted. *Feedback:* a playing or buffering row offers Pause (buffering
  also shows a spinner by the time), a paused row offers Play and shows the position it paused at —
  the overview is rebuilt only on visible changes, never on position ticks, so a paused bar does not
  advance (the browser does not extrapolate the position; each rebuild shows the source's reported
  position). A pause or resume made on the source itself is such a change: for a Bluetooth phone the
  row turns paused on its `MediaPlayer1.Status` change, not when its transport goes idle seconds
  later (see the evidence order under **Media control**). Audio restarting on the same transport
  can also update the card without a new AVRCP status. *Ownership and interruption:* Play/Pause
  are the provider's `MediaPlayerService` command or `BluetoothMediaService.Command`; the card
  is never optimistic. A rejected Play reports the provider's error immediately. After an
  accepted Play on a paused row its control shows a spinner until the row is playing or
  buffering, leaves the card, is paused again, or the user leaves Overview. Only an accepted
  Play still pending after 10 s shows a timeout warning.
  *Dismissal:* a paused row goes away when its source stops, disconnects, exits (for an app,
  when its run ends — the radio's one-minute pause hold), or loses its track. There is no separate
  timeout, so a phone that stays connected and paused keeps its card. *Which row is current:* by default the card shows the first visible
  provider: an app with a playing player, an app with a resumable paused player, Bluetooth,
  then an app that is only buffering. The provider badge switches rows. The card does not
  change the circle key's target: the key can still act on a connected Bluetooth source even
  when it has no card row. The Overview app list still shows a stopped or paused app with
  its launch control and its declared actions; a READY but idle provider is still reported and
  addressable through `capsulad-cli media list`, `AppInterfaceService` and
  `ListPlayers`/`WatchPlayers`; and the Bluetooth source stays readable and commandable through
  `BluetoothMediaService.GetState`/`Command`, which need no panel row. With nothing playing or
  paused the card says "Nothing is playing." The card converges without polling or reload: the
  daemon follows each READY media provider's `WatchPlayers` stream and
  `BluetoothMediaService.WatchState`, renewing a feed below the app bus's own call bound and
  rebuilding the whole authoritative overview on an observed change (a row appearing, changing
  between playing, buffering and paused, its metadata, or leaving). Feeds exist only for READY
  providers, and a failed listing keeps the existing feeds rather than tearing down a working
  projection; position ticks and a hidden player's metadata change are not overview changes, so no
  timer polls a stopped app.
- **Brightness.** Global brightness affects static frames too. Automatic mode retains the visible 5 %
  floor and discards stale cache entries when its mode changes; manual zero is explicit off. Ring
  frame deduplication keys on pixels **and** brightness, so a brightness-only change is still written.
- **Bluetooth.** Connect shows three blue ring pulses, a two-second `bt` display and one play of the
  embedded connection cue (`question.wav`); a boot-restored source and a coalesced resync do not
  replay the cue. A disconnect shows exactly one blue pulse, no glyph and no cue, and the selected
  display baseline is never covered by a disconnect notice. The native A2DP sink is verified armed
  for the current adapter generation before the adapter can be made connectable or discoverable; a
  lost registration is repaired before the next connect and a failed one is reported as not ready.
  A connection is also verified to have an A2DP transport. The source that connected sets up its
  own profiles first: the native sink asks it for none while it does, because an outgoing request
  at that moment competes with the source's setup for BlueZ's single per-device profile connect.
  Once the sink is ready and BlueZ identifies an audio source, that source has about two
  seconds to configure an A2DP transport. If none appears, status reports "audio link is not
  A2DP" and the daemon asks that source for its A2DP source profile (`Device1.ConnectProfile`,
  UUID `0000110a`) once on that connection. A busy reply or local D-Bus deadline is not a
  failure verdict: the daemon observes the outcome for a bounded time without asking again.
  An idle configured A2DP transport counts; audio need not be playing.
  Native AVRCP recovery follows the A2DP transport. The source gets its own chance to set up
  AVRCP, including time for an in-flight setup to finish or fail, before the daemon makes its
  one request (`0000110e`). A refusal leaves the link and audio alone. It never disconnects the
  source to renegotiate. Each connection owns its pending work and request budget: another
  source or a watcher resync does not consume or renew it, and that source's disconnect ends
  it. A source's pause and resume follow its A2DP transport: when the source
  suspends (or removes) the transport, the native stream ends — decoded audio already queued drains,
  the transport handle is released once and its descriptor closed — and the source stays paused;
  when it starts again, on the same transport object or on a new one it configured, that transport
  is acquired and playback resumes, and the Web UI card returns as soon as playback is observed.
  An installed stream whose transport was replaced is swapped for the new one even when the
  suspend itself was not observed. Incoming connections
  or discoverability are refused while the audio profile is not advertised. **Incoming connections**
  off denies new inbound BR/EDR links, including from paired devices, with the adapter and BLE radio
  still powered and existing links left alone; **Discoverable** on implies incoming connections, and
  incoming off forces discoverable off. The advertised device name is an administrator-only Web UI
  setting (Settings → Bluetooth, pencil button): it is validated as 1..248 UTF-8 bytes with no
  control characters, persisted by BlueZ as the adapter alias and advertised without a power cycle.
  The provisioning AP SSID is derived from this name only when the AP is (re)started, and uses its
  first 32 UTF-8 bytes on a rune boundary (a Wi-Fi SSID cannot carry more), so a rename while the
  AP is up takes effect on the next raise. Apps cannot rename the adapter. Only the local
  assistant grant described above allows an app to change Bluetooth exposure.
  A source PulseAudio is actively streaming is not torn down
  to switch owners; the switch completes after it disconnects, while an idle PulseAudio module set is
  retired as soon as the native sink is armed even if a source is merely connected or paused. A
  paired source may already hold an ACL from the pre-daemon autopower window; the connect handler
  repairs the sink registration and requests the profiles over that link, and a peer that already
  abandoned A2DP is device-dependent. A connected audio source stays present without a player
  object, disconnecting another device never stops the active source, slow consumers resynchronize
  against current state rather than retaining a lost disconnect, and one active native source is the
  supported model. Pairing, restarting and replacing a Bluetooth transport keep the speaker's
  stored master; the source's first reported level is not a slider move. The speaker mirrors its
  master when absolute volume becomes available. Subsequent source slider changes update the master,
  and speaker-side changes are written back to the source. That write is a mirror, never a second
  gain stage: the framework mixer's canonical taper stays the only attenuation on the native sink,
  and the PulseAudio fallback applies that same taper locally because it bypasses the mixer. A
  report within one AVRCP step of a level written in the last 900 ms is therefore treated as an echo
  and does not move the master.
- **Built-in startup.** At boot only a needed compiled-in app starts. The clock is framework-owned
  and starts whenever the segment display capability exists, preserving timers, alarms and the
  segment baseline even when another display provider is selected. The ring built-in is a provider
  and starts only when the persisted settings select it for its resource; deselecting it stops its
  run without disturbing clock timers. The manifest's `start_on_boot`/`background` flags do not
  override this rule for a built-in, and a framework-owned helper starts without a user selection.
  Selecting a built-in starts it immediately, while the explicit none choice leaves its output blank
  and survives restart. `Launch` on a stopped built-in starts exactly one run under its stable
  `builtin:<app_id>` ID, and stopping an unselected built-in leaves it stopped.
- **Single-app launch mode.** `capsulad -single-app <app_id>` starts only that application and no
  other: selected providers, framework-owned compiled-in helpers, and other `start_on_boot` or
  `background` apps stay stopped, and a launch request for any other app is refused. The requested
  app starts even when its manifest does not ask for boot. An unknown ID fails startup rather than
  serving a quiet device. The Web UI and MCP listener keep their normal defaults; only an empty
  `-web-addr` excludes them. With no clock helper running the display baseline is the explicit
  blank frame that the no-selected-presentation rule already requires. Stop follows the existing
  rule — a selected provider restarts, an unselected app stays stopped — and a crash follows the
  manifest `restart_on_failure` contract.
- **Panel game (`org.capsulad.simon`).** A launch reads the device's advertised capabilities
  (`DeviceService.ListResources`, `AudioService.ListEndpoints`) and then owns exactly four things
  for the life of the run: an LED ring presentation on `light.ring.main`, an *optional* score
  presentation on `display.segment.front`, a full-panel capture on `touch.panel.main` and one
  speaker playback stream. The game is a colour-and-tone memory game, not a segment-display game:
  the ring is read as a clock face (pixel 0 at the top, indices advancing clockwise) and each side
  of the panel owns the 90° arc centred on its own direction, so the four colours are stable
  cardinals — north `mic_toggle` red, east `volume_up` yellow, south `play_pause` green, west
  `volume_down` blue — with one distinct tone per colour (392/523/659/784 Hz, a rising pentatonic
  figure) and a deliberately lower falling buzz (220→130 Hz) reserved for a wrong answer. The arc
  geometry derives from the advertised pixel count and needs at least four pixels and RGB support;
  nothing is keyed to a board name or a hard-coded ring size. A round replays the whole growing
  sequence in colour and tone at 320 ms on / 140 ms off; a correct press re-lights that arc, plays
  a short version of the same tone and raises the score; a completed round lights every arc for
  260 ms while side input is ignored; a wrong side key flashes the whole ring white, plays the
  error buzz and shows four dashes, then the final score with the colon off, and any side key
  starts a retry from zero. While the game runs *every* panel action belongs to it: side keys are
  game input and the framework's volume, mute, media and assistant handling is suppressed, and side
  input during a replay, a round break or the error display is ignored rather than queued.
  The score display is optional and never gates the game: with no `display.segment.front`, one with
  fewer than four digits, or one whose capture is refused, the ring, the tones and one log line per
  accepted press are the progress indicator, and the colon/decimal points are used only when the
  display advertises them. Holding the unmarked centre for at least 800 ms, measured from the input
  event's monotonic timestamp so the exit never waits for an animation, is the documented exit; the
  press immediately shows the hold hint (four dashes, colon on) and dims the ring to white, and a
  release before the threshold restores the current phase — including resuming a paused replay —
  while a release at or past it exits. A routing preemption of the ring or the panel, an ended
  capture stream or a speaker notice is a terminal interruption, not a degraded game: the run ends
  through the same release path instead of continuing with invisible output or a dead panel.
  On every terminal path the app cancels the speaker stream (discarding a queued tone), cancels its
  input subscription, releases the panel, display and ring captures through
  `RoutingService.ReleaseCapture`, closes both presentations and awaits the stream ends, so the
  configured clock/ring baseline returns for *both* resources and the framework's panel semantics
  come back. A timed read is a
  fatal error in that host, so the game needs one with
  `Call.tryRecv`/`tryRecvBytes`: ship the matching `lib/capsulad-quickjs` from
  `make interpreter-quickjs`, otherwise the app logs `unavailable: this QuickJS host has no
  Call.tryRecv; rebuild the interpreter host` and stops cleanly instead of playing. The host closes
  the app bus just before the process exits; the daemon's lost-connection handler
  (`onAppDisconnect` → `StopCrashed`) then marks the run stopping and sends SIGTERM. Depending on
  which wins, the run is recorded as 143 "stopped" (signal landed) or 0 "stopped" (process exited
  first). Cleanup has already completed either way; the crashed path sets `restartAfterStop`, but
  Simon declares `restart_on_failure=false` and is not a selected provider, so nothing relaunches
  it. The ring/tone build's device run — including the ring's emitted colours and the tones'
  acoustic output — remains a gate: frame and PCM submission is not physical output.
- **PA announcement (`org.capsulad.pa`).** A background service that is already running; the
  trigger is a routed `Play` call carrying one streamed RIFF/WAVE file. The daemon's
  authenticated `POST /api/apps/org.capsulad.pa/play` route is a relay to that same call: an
  operator-scoped API key or an administrator session streams the raw WAV body, the route opens
  no playback stream of its own, and closing the request cancels its call. The route admits one
  request at a time and honors the app's frame credits, so a second request waits for the active
  clip without filling the script host's queue; a direct app-bus caller uses the same credits.
  Feedback is one `PlayResult` per accepted clip — its `detail` names the WAV's own format (`played 3200 frames at
  16000 Hz/1 ch`) — plus one `pa:` log line per call (`played`/`rejected`/`stalled`/`cancelled`,
  carrying both the WAV and mixer formats) and the daemon's own playback open/close records; there
  is no presentation, no microphone and no permission to change the speaker's master volume.
  The app holds one playback stream per call at the current master gain, opens it without an
  internal deadline so a slow but conforming caller is not cut off, and releases it on every
  terminal path; the 15 s wait for the next request frame, the bounded drain and caller
  cancellation are the only terminators, and a closed framework stream is reported as
  `UNAVAILABLE`. A frame that carries no WAV bytes at all (an empty message, an empty `data`
  field, or only other fields) is not progress: it ends the call with `INVALID_ARGUMENT` and
  `request frame N carries no WAV bytes`, so one caller cannot hold the app — and a queued second
  caller — for its whole routed deadline by sending no-ops; a one-byte frame is still progress.
  A call is held for at most the caller's own routed deadline (30 s by default, 5 minutes at
  most, enforced by the daemon as a cancel), so a second caller waits for the current clip plus
  at most the owner's remaining deadline. The `max_seconds` bound (1–60, default 30) follows the
  stored setting — a raised or lowered value applies to the next clip — and a clip over it is
  refused before it starts, while an unknown-length stream is stopped at the bound. One call is
  served at a time: a second caller waits, and only the caller that owns the call can end it, by
  cancelling. At most 1 MiB of RIFF
  chunks may precede the `data` chunk; beyond that the call ends `INVALID_ARGUMENT` with a detail
  naming the limit.
- **Internet radio (`org.capsulad.radio`).** One native app owns the station list, the display,
  the network stream, the decoder and the standard media contract: it fetches one HTTP(S) MP3
  stream through the shared `libcapsulad` transport, strips ICY metadata, decodes it and writes
  paced PCM to the framework speaker in its own process. There is no companion app, no app-to-app
  audio hop and therefore no cross-app push authorization. The app is
  not a resident service: it is `background = false`, `start_on_boot = false` and
  `restart_on_failure = false`, so it is not started at boot and a clean self-exit
  is not relaunched; one run at most is alive. Play or a retune shows the station
  number with a dark colon, whether buffering or playing. Paused replaces the
  number with a pause sign — two full-height bars in the middle two cells, dark
  colon — and holds that state and the run for one minute; Play inside the
  minute cancels the stale expiry and re-dials, while the deadline passing
  reports the terminal state and exits. The **Always display station number**
  setting defaults off: after 10 s a playing radio releases its
  `display.segment.front` capture and presentation, restoring the selected
  baseline without affecting playback or the ring. A retune replaces that
  deadline. Enabling the setting while playing shows the number again;
  disabling it uses the current tuning deadline, not a new one. It never
  extends the pause hold: a paused radio always ends after its minute.
  Failure shows four dashes only while the app owns the display; with
  `always_display` off the dashes use the tuning window, and with it on they
  last until Stop/Dismiss, Next/Previous or at most one idle minute. A late
  failure after the display was released exits without bringing back the
  overlay. Stop, dismissal or a terminal expiry releases the display capture and
  presentation immediately, so the selected baseline returns, and ends the run.
  A device that advertises no segment display plays without one and retries on
  the next state change.
  A bare launch starts a run that only proves readiness and never starts audio,
  but it waits one idle minute for Play rather than staying resident; a second
  bare invocation while the run is alive refreshes that minute, and a station
  step while idle does too. `autoplay` is off by default and plays the selected
  station once, at the first settings snapshot after a launch, never restarting
  a radio the user stopped and never starting playback when the setting is
  changed later. A short circle tap follows the normal media contract (the app
  is a standard provider while its run is alive, so the Web UI "Now playing"
  panel and the swipes drive it), and the circle key's dismissal runs the app's
  `dismiss` action. Pause is not a parked buffer: the station stream is closed
  and the queued tail discarded, `PLAYBACK_PAUSED` is reported and the pause
  sign held for one minute, and resuming re-dials the station.
  Next/previous wrap the list and persist the new `station` number with a
  compare-and-swap update; a live, paused or errored radio switches station
  immediately, while an idle radio only selects and refreshes its idle minute —
  changing the stored `station` never implicitly starts audio. The packaged
  settings document renders the parsed station list as a named picker and writes
  `station` through the sandboxed `capsulad.settings-ui/1` bridge; an
  out-of-range stored selection is reported and does not start audio, and the
  app never silently rewrites a deliberate selection. A station switch while
  active replaces the owned playback: the previous session is cancelled and its
  late open, read or failure cannot clear the newer stream or selection, and a
  stale own-write echo cannot revert it.
  Streaming is bounded on every path: a read that goes idle for 10 s fails the stream, up to three
  reconnects with 1/2/4 s backoff run inside the same session, and a terminal failure reports
  `PLAYBACK_STOPPED` in the contract with the reason logged, then ends the run when the error's
  display window closes. A stream
  that never starts or goes silent cannot leave a stale `PLAYING` even with no user activity: an
  autonomous watchdog (500 ms ticks) bounds "no audio reached the speaker" at **60 s** while
  buffering or playing — ending as `radio did not start (no audio for 1m0s)` or `radio stalled (no
  queued audio for 1m0s)` — which covers the three-reconnect budget plus the first-chunk idle, so a
  legitimate retry window is never pre-empted. A finite file that ends is not a live station: its
  tail chunk is written, EOF triggers the same bounded reconnects and the app then ends in the
  error state, while a live stream stays playing. The media contract keeps exactly one player, id
  `radio`, for as long as the run is alive: `ListPlayers`/`GetStatus` expose the paused entry
  during its hold, so the selected station stays discoverable and `Play` can resume it (the Web UI
  Now Playing card shows the paused entry with Play and hides a stopped one — a consumer policy,
  not a different contract), `GetStatus`/command calls require a non-empty `playerId` (`INVALID_ARGUMENT` when it
  is missing, `NOT_FOUND` for an unknown player), and `WatchPlayers` sends a full snapshot first
  and then converges on each change without a slow watcher blocking playback. After the idle exit
  there is no ready provider to discover or command, and a new launch is the recovery.
  `Close`/`SIGTERM` cancels the stream, aborts playback, closes the presentation and waits for its
  loops; a self-exit uses the same release path, and a killed process is covered by the framework,
  which releases the run's presentation, capture and audio stream.
- **AirPlay 2 receiver (`org.capsulad.airplay`).** The trigger is a sender on the local link: it
  finds the receiver through the two mDNS records the daemon publishes and connects to the
  daemon-allocated control port. Opening a TCP connection, querying receiver information, or
  completing HomeKit pair-setup/pair-verify does not take ownership: pairing protects and keys
  that connection but is not a media session. A successful media-start request is required
  before a new connection can replace the active sender: an `ANNOUNCE` or a `SETUP` that stages
  a real audio stream; event-only and control-only `SETUP` forms configure channels but do not
  take the player. Failed pairing or stream setup leaves
  the active sender, its audio, and its group unchanged. RAOP and AirPlay 2 setup replies report
  the bound ports of the corresponding daemon-allocated audio listeners. Realtime `/info` format
  capabilities include mono PCM and supported 44.1 and 48 kHz ALAC formats, but not stereo PCM
  whose wire layout is unvalidated against the interleaved sink. The sender selects the stream
  format; a 48 kHz stream avoids framework rate conversion on the Fat Capsula's 48 kHz output.
  ALAC above 16 bits is reduced to S16LE before the framework sink; neither the selected sender
  format nor an acoustic quality improvement is guaranteed. Advertisement is what
  makes the speaker
  appear in a sender's output list, so it follows the DNS-SD limits the responder enforces rather
  than the saved setting verbatim: both `_airplay._tcp` and `_raop._tcp` carry the same 32-byte
  ed25519 HomeKit long-term public key as `pk` (64 lowercase hex characters), and the instance
  labels are a rune-safe projection of the saved receiver name into the 63-byte DNS-SD limit — the `_raop`
  instance keeps its `<DEVICEID>@` prefix and shortens only the display part. The saved name and
  `/info` keep the full value; the legacy 2048-bit RSA key is never advertised (its base64 form is
  about 360 bytes and a single TXT item over 255 bytes is refused by the responder) and is used
  only to decrypt an `ANNOUNCE` that carries `rsaaeskey`, so a sender that takes its key from the
  TXT record uses the unencrypted path. The advertised authentication surface is HomeKit pairing
  plus the `/fp-setup` handshake: feature bit 14 (Authentication4) is set by default, but it does
  not enable FairPlay-protected playback or claim MFi. Republishing is serialized: one publish
  withdraws and replaces both records atomically, and a close waits for an in-flight publish, so
  a session start/end, a group-id change, a settings change or a replaced sender cannot make two
  callers register the same instance and be told the name collides. Feedback is the standard media
  contract (buffering, then playing, with the sender's metadata) plus the ring: the cover-art
  palette with the audio envelope, or a dim neutral breath with no cover art, never an invented
  image. Modern AirPlay 2 now-playing arrives as the sender's `POST /command`
  `updateMRNowPlayingInfo` plist (the event channel remains the receiver-to-sender notification
  path): the receiver reads the `npi-text` record under `params.params` — title, artist, album,
  duration, elapsed time and `kMRMediaRemoteNowPlayingInfoArtworkData` — treats `replace` as a
  full record that clears omitted fields and artwork and `update` as a merge, and takes
  playing/paused/stopped from a separate `updateMRPlaybackState` command; a nested record
  without the exact `npi-text` marker is ignored instead of clearing the live record, and
  promotion replays a timeline-only record's duration and position. Type-103 playback stays
  buffering until decoded PCM reaches the sink, and an explicit paused/stopped report outranks
  PCM-derived playing without moving the transport. A pause, immediate flush or reconnected
  data channel retires the current PCM generation: an explicit playing report after that
  boundary stays buffering until fresh PCM arrives, and a late write completion from the
  retired generation cannot repaint the player. Evidence is per type-103 stream, and an
  immediate `FLUSHBUFFERED` retires every affected generation before publishing the pause,
  so consumers never observe PAUSED followed by a stale PLAYING. The record's informational
  playback rate never moves the audio transport either. The legacy DMAP text, image and
  `progress:` path remains for RAOP and senders that negotiate it. A pause (`rate 0`) flushes
  queued audio and reports `PLAYBACK_PAUSED`; the ring
  presentation, the routing capture that selects it and the playback stream are owned by the
  session and released on teardown, connection loss, takeover, idle timeout, app stop or a
  settings change; releasing the capture restores the selected ring baseline, and the playback
  stream is aborted rather than drained so a stopped session makes no late sound. An authenticated
  type-103 buffered stream is staged by `SETUP` but remains silent until a valid
  `SETRATEANCHORTI` or `SETRATEANCHORTIME` anchor and audio arrive; the reference literal and
  the field client's full spelling name the same plist-bodied anchor. Its timeline is matched to
  that sender's PTP source, and an absent or undisciplined match uses local arrival timing rather
  than another source's clock. Only decoded PCM reaching the sink changes the player to
  `PLAYBACK_PLAYING`. Immediate `FLUSHBUFFERED` stops and discards sequences below its endpoint,
  deferred ranges discard only `[from, until)`, and a fresh anchor is required to resume.
  Invalid or unauthenticated buffered setup, malformed flush or anchor requests, and a short
  `shk` are refused before changing listeners or the live sender.
  Panel gestures and the Web UI reach the sender through its event channel — the same standard
  media contract — and never through a private daemon→sender path. Volume has one control:
  the persisted speaker master. Connecting reports the existing level without resetting it.
  The authenticated sender that owns the media session can change it, including while paused;
  probes, event-only connections, unauthenticated senders and a retired owner cannot. Speaker-side
  changes are mirrored to the sender without a second PCM gain stage. Disconnect and takeover
  do not reset the master; the framework mixer and limiter still apply. See
  [VERIFICATION.md](VERIFICATION.md) for host and device evidence and the
  [AirPlay 2 receiver app guide](../apps/airplay/README.md) for protocol details.
- **Home Assistant integration (`org.capsulad.homeassistant`).** The app is installed, started and
  configured with an MQTT broker (named, or discovered with mDNS when `broker_discover` is on);
  a launch while it runs is an invocation that forces a discovery/state republish. Feedback is a
  retained `online`/`offline` availability topic with a broker last will for the crash path, a
  diagnostic "Bridge status" sensor, and one state topic per published entity; every applied
  command republishes the state it changed, and a refused command is logged and reflected in the
  status sensor instead of changing anything. The bridge owns the ring and the segment display
  only while it is driving them: switching the light off or the display overlay off releases the
  capture so the configured default resumes, and the `release_hardware` action (or its MQTT
  button) hands both back immediately. A settings change stops the runtime, releases every
  presentation and capture, and starts again with the new configuration. A deliberate stop
  publishes the retained `offline` marker, then sends `DISCONNECT` (which also discards the
  broker's last will), releases every presentation and capture, and exits 0 with the device back
  on its baseline; an unexpected framework-connection loss is the failure path and exits 1, so
  `restart_on_failure` is honest. A broker that stops answering fails the session instead of
  leaving a half-online bridge: the bridge publishes `offline`, sends `DISCONNECT` and retries
  with a paced backoff (1 s, 2 s, 4 s … capped at 1 min, reset only after a usable session held
  30 s, so it does not flap), and its watchers run only for entities it has actually published, so
  a disabled exposure goes quiet rather than staying silently stale. The Bluetooth source is
  enumerated as an `enum` state sensor
  plus a title sensor with four transport buttons on the same public command path, not as a
  media-player entity. The optional touch capture is partial, so the framework's volume and
  microphone gestures keep working.
- **Lifecycle invariants.** Every terminal path — completion, cancel, error, crash, disconnect,
  dismissal, mute, watchdog expiry, daemon shutdown — releases its presentations, captures,
  microphone and conversation ownership, and the next output is a successful backend write (for a
  released ring with no baseline, an all-zero frame), never a stale routing message. A successful
  playback drains its tail; a cancellation discards it. Timers, callbacks and events carry the
  generation that created them: an older completion, OSD, mute or route load never modifies a newer
  owner. Geometry and gesture acceptance come from backend capabilities, never from a hard-coded
  panel. Duplicate or stray key events cannot change a held control's owner.

## Privacy and microphone interaction

The daemon has one local gRPC listener on the Unix socket, not a network gRPC listener.
The browser and MCP adapter are local administrator clients of that socket, but their
remote credentials do not inherit that identity. A `status` key reads status and the
certificate. An explicitly issued `assistant` key adds limited MCP state reads, volume,
display brightness/mode, startup sound, timezone, media transport, the built-in clock, and
explicit launch (installed app ID only) or stop of an installed app's run. It does not
grant presence at the speaker, wake-word or talk-button authority, a browser session,
app configuration/actions, access to logs or credentials, or the PA raw-WAV relay.
An `operator` key has the full MCP tool set and the PA relay. No API key can change
the administrator password or invoke a generic AppBus, capture or audio proxy.

- **Delegated speaker controls.** The owner explicitly issues and shares an assistant key.
  Each accepted request gets the normal control result; a forbidden request fails before it
  reaches the speaker. Launching requires an explicit app ID, with no arguments or new
  settings; the app still runs its normal startup behavior with its existing configuration.
  Stop goes through the existing run ownership, cleanup and provider recovery path.
  Revocation refuses new requests and closes the key's MCP sessions; it does
  not undo completed operations. Browser-session and operator controls remain unchanged.

- **Microphone indication, visible and audible.** A supervised app receives microphone audio only
  while both halves hold: a selected, visible, non-blank ring/segment presentation for that app at
  non-zero effective brightness, and the framework microphone-live cue that the mixer actually
  consumed and drained to the output sink. The cue is the exclusive mixer source while it runs, so an
  app cannot mask it; other playbacks freeze, not stop, and resume afterwards. Zero master volume,
  global mute, a missing output device, an unselected/blank presentation, or a cue the mixer cannot
  open or drain denies capture instead of recording silently. Manual zero brightness is off, not
  hidden recording.
- **Continuous delivery.** Both halves are re-evaluated for every audio chunk, not just at open:
  losing the visible indication or the master volume stops frame delivery immediately. Chunks withheld
  during the watchdog grace count as dropped and the next delivered chunk carries the discontinuity;
  the grace only bounds how long the capture stays alive before the `WATCHDOG_EXPIRED` notice
  terminates it. An invisible blank presentation never qualifies.
- **Pre-roll belongs to the activation.** The one-second pre-roll is attached only when the supplied
  activation ID is one the framework issued to that same app, still inside its delivery window,
  and has not been used. An arbitrary activation ID yields live, indicated capture only and cannot
  replay audio around another app's turn. Capture is per-app and released on stream end, dismissal,
  crash, mute, watchdog expiry or daemon shutdown.
- **Enrollment feedback.** Wakeword takes are a local-administrator UI operation, never app-facing.
  Every take (word, phrase, room/background) opens the red ring recording pulse and plays the audible
  start cue before capture begins; if the ring cannot be selected/rendered or the cue cannot be
  delivered, recording fails instead of proceeding silently. The browser receives samples and status
  only, never PCM or stored takes.
- **Local administrator RPCs.** Device settings, device-wide diagnostics and log history,
  forced capture release, wakeword enrollment/training, Bluetooth incoming/discoverable
  policy, advertised-name change and unpair, application launch/stop and foreign-app
  configuration remain administrator RPCs. The Web UI/MCP adapter enforces the narrower
  remote grants before calling those RPCs. An app that omits its run ID still identifies as
  an app through its sandbox UID or supervised PID; silence never grants administrator identity.
  A compiled-in app is instead an explicit identity: its virtual run shares the daemon's PID with the Web UI and
  every other in-process client, so a PID alone never selects `capsulad.clock` or `capsulad.ring`
  — only that run's stable ID plus the per-boot internal token does, and the Web UI's own reads
  stay administrator reads. Per-app configuration, actions and run listings are scoped to the
  calling app; the administrator run table lists each built-in once under its own app ID with
  its real state, so a running clock shows as running and not as a Launch candidate.
  The AirPlay 2 receiver has a narrowly scoped exception for the master-volume setter only; its
  authenticated READY run can follow the active AirPlay sender without gaining access to device
  settings or microphone controls.
- **Foreign data stays foreign.** Apps do not read another app's runs, settings or logs; the
  Bluetooth media view redacts the connected peer address/name for app callers while keeping the
  transport/now-playing fields a media provider needs; the shared asset store exposes only normalized
  `/assets/...` paths for regular, non-symlink files inside the asset root. The built-in clock and
  ring apps publish ordinary discoverable contracts through `AppInterfaceService`; a supervised app
  may call them through the app bus like any declared interface, but cannot claim an in-process
  system-app run, spoof another caller or reach an administrator operation.
- **Bluetooth scanning.** There is no BLE scan RPC. Apps cannot change the persisted
  incoming-connection or discoverable policy, so a consumer cannot both override the user's exposure
  choice and initiate scanning; adapter exposure stays an administrator action under the
  audio-profile-readiness invariant.
- **The portal is not a second admin surface.** The unauthenticated portal has only Wi-Fi status,
  Scan and Connect. It is bound to the AP address/subnet, rejects a foreign Host/Origin, requires an
  HMAC token bound to the client address and valid for 15 minutes for POST, runs no script and sets a
  no-store/no-referrer policy. It cannot read the admin session, cookies, WebSocket, app settings,
  logs, credentials or system controls, and it stops when the AP is torn down. Wi-Fi passphrases
  derive the PSK and are never returned; the derived key lives in a 0600 daemon store.

Honest limits: the audible cue proves the mixer consumed a cue at the selected master gain and wrote
it to the configured sink; it does not measure perceived loudness. The ceiling, per-app clamp,
limiter and sink pin are **digital-output** guarantees about PCM submitted through the framework
mixer — each app contributes at most the tapered master gain, an app cannot exceed that gain with
hot samples or extra streams, and the limiter keeps the bus below full scale. They say nothing about
acoustic level, speaker efficiency or room response. Audio already buffered in the hardware/PA sink
or written by a non-framework path can still overlap the mixer's output — mixer-level exclusivity
and the sink pin cannot reach into the sink's own queue, a sink whose volume cannot be read back
cannot be proven at unity, and a non-unity per-stream sink-input volume (a separate stage the pin
neither sets nor reads back) is outside the pinned guarantee. Visible brightness is a digital/backend
statement; photons, gamma and panel failure are not measured. A root or physical compromise, or a
`-sandbox none` development run, is outside this cooperative model. Zero brightness and zero volume
are treated as denial, not as an opportunity to record quietly.

## Future-change gate

Use this gate for behavior changes and for polish/review work, not only for reported bugs. State the
intended interaction in task notes or tests before editing; update this document when the contract
changes. A user's examples are starting evidence, not an exhaustive list of affected transitions,
and a documentation-only change needs only the relevant rows.

| Transition | Questions to resolve | Proof to collect |
|---|---|---|
| Idle → start | What input starts it? Is there a hold threshold? What immediate feedback tells the user it worked? | Exercise the real handler/API path and observe the first selected/rendered output. |
| Active/progress | What does each light, glyph and sound mean? Is progress direction/geometry correct? Are volume/brightness and safety controls respected? | Inspect frames/PCM and time-based progress, including static content with changed settings. |
| Touch panel gesture/input | What hardware evidence exists (discrete key edges vs coordinates)? Is the recognized path distinguishable from a physical limitation? Does level 1 act on its own edge? Does level 2 require complete distinguishable evidence? Can the gesture be claimed without fabricating missing contacts? | Unit tests for edge ordering/windows/mode ownership; device pass only for physical feel and hardware-reporting confirmation. |
| Active → interrupted | What happens when another capture, activation, settings change or device event arrives? | Prove preemption and correct resumption; an older completion must not modify a newer owner. |
| Complete → dismiss | Does an alert repeat until its documented stop condition? Which physical action dismisses it? Is the matching release consumed? | Observe repetition, drive dismissal through input, verify it does not also activate another action. |
| Finish/cancel/error → baseline | Which streams, captures, presentations, timers and conversations must end? What replaces them? | Check resource cleanup plus the next successful backend output; test normal audio drain separately from abort. |
| Stop/crash/disconnect → recover | Can an old callback or lost event leave a phantom owner or stale route? Can the feature be used again? | Exercise an abnormal exit and a fresh interaction; verify terminal events and convergence to current state. |
| Save → restart/upgrade | Which user choices and in-flight state must persist? Are all affected package/settings versions compatible? | Restart through the supported service; re-read choices and exercise the installed package, not merely its API health. |
| Volume/mixer change → output | Which gain stage changed? Does every source still pass the per-app ceiling, the tapered master, the limiter and the sink pin? Can an app exceed the configured gain with hot samples, extra streams or a second app? | Drive full-scale S16, hot F32 and overlapping apps through the public playback API; measure the sink PCM (≤ tapered master gain, ≤ limiter threshold), confirm hot F32 is clamped, and confirm the fifth stream is `RESOURCE_EXHAUSTED`. |

For each relevant path, name the expected terminal owner/output and the allowed time to reach it.
Distinguish deliberate product limits from missing behavior. Do not silently introduce a timeout,
change a gesture, or reset user preferences merely to make a scenario terminate. When reviewing in
parallel, partition implementation ownership and share this contract first; cross-component
integration belongs to one coordinator, and agent reports are leads until their evidence and
observable outcomes are checked.

## Text-observable behavior

Normal logs include routing identity changes and **successful backend writes**, including
presentation/capture IDs, global brightness, segment masks/colon and ring RGB pixels. Failed driver
writes are logged as failures, not successful output. Clock logs include countdown pixel counts and
alert/audio lifecycle; input logs identify handled, consumed and cancelled controls.

Panel recognition logs at Info so a user's swipe can be measured in the field. A resolved gesture
logs `panel gesture <id> resolved tier=<tier> press_gap=<ms> window=<bound>ms from <trace>`, where the
tier is one of exactly four names: `chain` (opposite → centre → direction), `centre` (the centre
gate), `overlap` (two contacts inside one touch without centre evidence) or `keys` (individual key
effects); a full-capture resolution logs the same fields with `in full capture` inserted after
`resolved`, which is also the
only mode that can resolve a circle. `press_gap` is the measured centre→edge or previous→newest
press distance, `window` is the bound that applied — 250 ms for a released centre in partial
capture, 700 ms otherwise, and 250 ms for the chain.
`-` means unknown (an out-of-order read).
A bare opposite-volume pair is two key steps and logs
`panel opposite volume pair stayed key steps press_gap=<ms>; both edges act on their own press`
with no gesture. A centre that misses
its bound logs `panel centre -> <key> p+<ms> decision=keys tier=centre reason=contact gap
press_gap=<ms> window=<bound>ms from <trace>`, and any other abandoned shadow logs `panel gesture
rejected tier=<tier> decision=keys reason=<reason> press_gap=<ms> window=<ms>: <trace>` with its
measured `press_gap` and the applied window. Delivery and framework action are logged separately
(`panel gesture swipe_right delivered to capture cap-1 (mode=full_raw)`, `panel gesture swipe_right:
next media`, `panel gesture swipe_left: previous media`). `<trace>` renders each contact as `key
p+<ms> r+<ms>` (or `key p+<ms> down` while the contact is still held) with offsets from the first
press, `gap <ms>` for the signed release-to-press distance between contacts, and an `overlap`
marker; it is bounded to five contacts and carries no PCM or presentation metadata.

Animated trace on the Rockchip service:

```sh
CAPSULAD_OUTPUT_TRACE=1 /etc/init.d/S99btctl.sh restart
capsulad-cli -data-dir /data/capsdemo logs -n 100000 -timeout 10m
/etc/init.d/S99btctl.sh restart   # end high-rate tracing
```

A direct daemon launch uses `-output-trace`. Animation samples are limited to four successful writes
per second per resource; ownership/brightness transitions are recorded separately. Trace records
stay in the daemon's in-memory log, which `capsulad-cli logs` follows; the on-disk
`capsulad.log` keeps only `ERROR` records and the bounded context logged just before each.
Traces contain output/control metadata, not microphone PCM.

A released ring with no baseline must be followed by a successful all-zero ring write. A countdown
must have a contiguous orange arc whose extinguished prefix follows the counterclockwise order.
Audio open/close records must agree with diagnostic active streams. These checks assess software
decisions and driver submission; they do **not** measure emitted photons, perceived loudness,
microphone acoustics or firmware behavior outside the framework.

## Verification

Proof levels, the device-observed speaker scenarios and the host-only evidence are recorded in
[VERIFICATION.md](VERIFICATION.md#speaker-output-and-interaction); the current device,
acoustic and optical gates are under [Open gates](VERIFICATION.md#open-gates). This page states
the behavior; it does not duplicate the evidence record.

## Packaged apps

### Simon

- A run waits `1000 ms` in the ready state (`0000`, ring off) before the first sequence plays, and
  every later round waits `1000 ms` after the round-complete display before replaying the sequence.
  Side keys are ignored during those pauses; only the centre remains meaningful.
- A normal in-app exit shows `good` on the segment display for `500 ms`, then `bye` for `500 ms`,
  before releasing the speaker, input subscription, captures and presentations back to baseline.
  Audio stops at the start of that announcement; preemption cancels the wait.

### Settings restart

- Restart is an admin-confirmed action on a selected provider. It performs no settings mutation if
  cancelled, distinguishes accepted from healthy, applies only to the managed service, and ordinary
  reconnect behaviour otherwise applies. Physical restart behaviour is not yet device-tested.

### Soundboard

- The centre edge triggers a warmed bounded cache through the native binary QuickJS PCM path before
  visual setup.
- The latest press replaces any prior running sound.
- Drain is clean on normal completion; abort or ownership loss stops promptly.
- No acoustic zero-delay guarantee is claimed.
