# Output and input

Apps publish output through **presentations** and receive physical input through **captures**.
Both are runtime objects scoped to one app run: there are no declared output ports, stable
output IDs or per-app sockets. The method index is in [services.md](services.md); this page is
the behavioral contract.

| Resource | Kind | Routing | Who may present |
|---|---|---|---|
| `display.segment.front` | segment display | default app plus captures | any app |
| `light.ring.main` | LED ring | default app plus captures | any app |
| `light.indicator.top` | separate RGB indicator | capture only, no default app | any app |
| `touch.panel.main` | `up/down/left/right/center` functional key contract | captures only | no presentations |
| `role.voice_assistant` | assistant role | captures only | no presentations |

Discover what the device actually offers with `DeviceService.ListResources`. A resource that is
absent has no backend; do not assume a display, ring, indicator or panel exists.

## Presentation stream

`PresentationService.Open` is bidirectional. The first request **must** be `OpenPresentation`;
the daemon answers with `PresentationReady` and then `PresentationVisibility` events. Frames
replace the presentation's content in place; they do not create new resources.

```text
→ PresentationRequest{open:{resource_id}}
← PresentationEvent{ready:{presentation_id, resource_id, has_valid_frame}}
→ PresentationRequest{frame:{…}}           (repeatable)
← PresentationEvent{ready:{…, has_valid_frame:true}}   first valid content
← PresentationEvent{visibility:{visible, reason}}      selection changes
→ PresentationRequest{close:{}}            normal completion
```

| Request / event | Fields | Rules |
|---|---|---|
| `OpenPresentation` | `resource_id` | Required. Only a segment, ring or indicator resource accepts it. |
| `PresentationReady` | `presentation_id`, `resource_id`, `has_valid_frame` | Sent immediately after open, before any content. `presentation_id` is runtime-only. |
| `PresentationFrame` | one of `segment`, `ring`, `ring_effect`, `segment_face`, `indicator`, `blank` | Content must match the resource kind. |
| `ClosePresentation` | — | Releases the presentation and every capture that references it. |
| `PresentationVisibility` | `visible`, `reason` | `reason` is diagnostic: `routing: <cause>`, `closed`, `already selected`. |

### Frame payloads

| Payload | Fields | Validation |
|---|---|---|
| `SegmentFrame` | `cells[{mask, decimal_point}]`, `colon`, `colon_top`, `colon_bottom` | `mask` must fit 16 bits. Each cell is one digit, left to right; bit `i` selects segment `i`, and `0x7f` lights the whole digit. `colon` lights both separator dots; `colon_top` and `colon_bottom` light one dot each, so a frame may blink the dots independently. A dot is lit when its own field or `colon` is true. The Mini has four digits and two colon dots; extra cells are ignored and missing cells are dark. |
| `RingFrame` | `pixels[{red, green, blue}]` | Each channel is clamped to 0–255. Mini and Fat have 12 pixels; extra pixels are dropped and missing pixels stay dark. |
| `RingEffect` | `effect_id`, `arguments[{name, value}]` | The ID must be a built-in ring effect returned by `ListPresets`; arguments are validated against its typed parameters. |
| `SegmentFace` | `face_id`, `arguments` | The ID must be a built-in segment face returned by `ListPresets`. |
| `IndicatorFrame` | `color{red, green, blue}` | Raw 0–255 PWM channels for `light.indicator.top`. The framework applies the ring's routed brightness. An indicator has no presets; `ListPresets` returns an empty list. |
| `BlankPresentation` | — | Explicit blank. It counts as valid content. |

On Capsula Mini (and the host simulator), physical pixel 0 is centered at 12:00 and indices
increase clockwise, so logical pixel 1 is at 1:00 on a 12-pixel ring. On Fat Capsula, physical
pixel 0 is centered at 12:30, exactly 15° clockwise from 12:00, and 12:00 lies between pixels 11
and 0; indices still increase clockwise. `DeviceService.GetInfo.target_platform` reports
`FAT_ROCKCHIP_STOCK` for Fat; other targets use the Mini alignment. An animation's logical top
reference should not be confused with a different physical LED center; these alignments are
observed placement, not electrical or optical measurements.

`PresetValue` is a oneof of `text`, `integer`, `number`, `boolean` or `color`. Unknown effects,
faces or parameters are `INVALID_ARGUMENT` and end the stream.

The reusable `system.ring.assistant.ready`, `.listening`, `.thinking`,
`.speaking` and `.error` effects are available through `ListPresets`. Listening
and speaking accept a normalized `level` number (0–1, default 0). On RK3308
Mini stock, the framework optionally loads the installed 12-color tables in
logical ring order. Ready, thinking, speaking and error loop `ready.json`,
`thinking_loop.json`, `speaking.json` and `speaking_error.json`, respectively.
Listening plays `listening_start.json` once on entry when available, then
selects a frame from `listening.json` by `level`. That zero-duration table is
used as a level palette, not a timed animation. Stock speaking ignores `level`.

On Fat stock, the same five effects optionally loop `ready.json`,
`listening.json`, `thinking_loop.json`, `speaking.json` and
`speaking_error.json`, respectively. Both listening and speaking ignore `level`
when replaying those timed tables. Fat frames contain 13 colors with either
absolute `seconds` or per-frame `duration`; entry 8 is omitted (the separate
indicator) and entries 0–7 and 9–12 map to logical pixels 1–8 and 10, 11, 0, 9.
The last entry's red/green channels are swapped to match the recovered table.
For `seconds` tables the framework extrapolates the final interval.

Stock assets are not distributed. A fully dark stock listening frame is
replaced by a dim teal safety frame; other stock states retain dark frames.
Missing, malformed, or incompatible assets fall back independently to
framework-generated effects: level-reactive teal listening, a blue thinking
chase, green speaking, and a red error pulse. Other profiles always use those
generated effects. Stock playback and optical parity are not established.
Animations adapt to the advertised pixel count; stock replay requires 12.
Updating arguments on the same effect preserves animation phase; changing the
effect starts its phase anew. Publish the effect before taking the normal ring
capture, and close it on completion or cancellation so the selected baseline
returns. These presets do not bypass microphone visibility or routing checks.

### Readiness and lifetime

- A presentation becomes **eligible** for routing when it receives its first valid content,
  including an explicit blank. Before that it exists but is never selected.
- `has_valid_frame` is `false` in the first `ready` event and `true` after the first content.
- Content changes inside one presentation keep the same `presentation_id` and the same captures.
- An app should keep one baseline presentation per resource. Extra eligible presentations from
  the same app are not selected separately and are reported as a contract warning.
- Closing the stream, sending `ClosePresentation`, or the process exiting destroys the
  presentation, releases its captures and removes it from routing.
- Open one stream per presentation. A second `open` on an established stream is
  `INVALID_ARGUMENT`.

### Complete stream example

Four digits showing `12:34` on a configured default display app:

```json
→ {"open":{"resourceId":"display.segment.front"}}
← {"ready":{"presentationId":"prs_9f2c1a7d4b5e6f708192a3b4c5","resourceId":"display.segment.front","hasValidFrame":false}}
→ {"frame":{"segment":{"cells":[{"mask":6,"decimalPoint":false},{"mask":91,"decimalPoint":false},{"mask":79,"decimalPoint":false},{"mask":102,"decimalPoint":false}],"colon":true}}}
→ {"frame":{"segment":{"cells":[{"mask":6},{"mask":91},{"mask":79},{"mask":102}],"colonTop":true}}}
← {"ready":{"presentationId":"prs_9f2c1a7d4b5e6f708192a3b4c5","resourceId":"display.segment.front","hasValidFrame":true}}
← {"visibility":{"visible":true,"reason":"routing: default changed"}}
→ {"frame":{"blank":{}}}
→ {"close":{}}
```

A ring frame and a built-in effect on the same presentation lifetime:

```json
→ {"frame":{"ring":{"pixels":[{"red":255,"green":0,"blue":0},{"red":0,"green":128,"blue":255}]}}}
→ {"frame":{"ringEffect":{"effectId":"system.ring.spinner","arguments":[{"name":"color","value":{"color":{"red":0,"green":255,"blue":128}}},{"name":"speed","value":{"number":1.5}}]}}}
```

A raw frame on the separate top indicator:

```json
→ {"open":{"resourceId":"light.indicator.top"}}
→ {"frame":{"indicator":{"color":{"red":0,"green":0,"blue":255}}}}
```

## Captures and routing priority

A capture is a **temporary routing selection**, not a permission. `RoutingService.Capture` is a
server stream whose first message is the request; the daemon then streams events until the
stream is cancelled, the capture is released, or its presentation/run disappears.

| Request field | Meaning |
|---|---|
| `resource_id` | Required. Segment, ring, indicator, touch or assistant role. |
| `presentation_id` | Required for segment/ring/indicator and must be owned by the caller's run. Must be empty for touch and assistant role. |
| `touch_mode` | Required and non-`TOUCH_CAPTURE_MODE_UNSPECIFIED` for touch; must be `TOUCH_CAPTURE_MODE_UNSPECIFIED` (or absent) for every other resource. |

```json
→ {"resourceId":"display.segment.front","presentationId":"prs_9f2c1a7d4b5e6f708192a3b4c5"}
← {"granted":{"capture":{"captureId":"cap_4c1d…","resourceId":"display.segment.front","appId":"org.example.weather","runId":"run_…","presentationId":"prs_9f2c1a7d4b5e6f708192a3b4c5","acquiredMonotonicNs":"18432000000","selected":true,"ready":true}}}
← {"changed":{"selected":true,"reason":"granted"}}
← {"changed":{"selected":false,"reason":"capture released"}}
```

`CaptureInfo` fields: `capture_id`, `resource_id`, `app_id`, `run_id`, `presentation_id`,
`acquired_monotonic_ns`, `selected`, `ready`, `touch_mode`. `ready` is true only when the
referenced presentation has valid content.

Selection rules for display, ring and indicator, in priority order:

1. The **newest acquired eligible live capture** wins. A capture whose presentation has no valid
   content is skipped; an older ready capture stays selected.
2. With no eligible capture, the configured default app's baseline presentation wins. Only the
   default app's earliest eligible presentation is used as its baseline. The indicator has no
   default app, so this tier does not apply to it.
3. With no default, a ready framework fallback presentation owned by `capsulad.system` wins (for
   example a volume overlay).
4. Otherwise nothing is selected (`selected_app_id` empty) and the resource is dark.

The top indicator additionally falls back to the built-in Ring app's effect
extension when it has no selected presentation of its own: the rendered ring
effect is evaluated with one extra logical pixel and that pixel is shown on the
indicator. Mute and boot cues are ordinary system captures and therefore win
over the extension. Its brightness follows the ring resource; it has no
independent brightness setting.

For touch and the assistant role the **newest capture** wins; with no capture, the framework
keeps the panel (`selected_capture_id` empty).

Quiet captures are a lower-priority class for display/ring resources: ordinary captures
always win, then quiet captures, then framework background overlays. A quiet capture may
be granted unselected when a higher-priority capture is selected; callers should exit in
that case. Quiet captures are rejected while a microphone capture or admission is active,
and are released before microphone indication validation so they never cover the selected
ring or display baseline. Touch and assistant-role captures cannot be quiet.

On RK3308 Mini stock, physical volume changes may show a stock-table ring
overlay below ordinary and quiet captures. The overlay yields before
microphone admission and does not replace the segment percentage. Closing
it restores the selected ring baseline; apps do not supply the stock files.

`RoutingState` reports `resource_id`, `configured_default_app_id`, `selected_presentation_id`,
`selected_app_id`, `captures` in acquisition order and a `revision`. It has no reason field;
`CaptureSelectionChanged.reason` is the transition cause and is diagnostic only. Observed
reasons include `granted`, `capture acquired`, `capture released`, `presentation closed`,
`app run ended` and `default changed`.

Release rules:

- `ReleaseCapture{capture_id}` releases only a capture owned by the caller. `released=false`
  means it was not yours or was already gone.
- Release order is not necessarily LIFO. Releasing a newer capture lets the previous eligible
  capture resume, and the daemon recomputes selection.
- Closing a presentation, ending its stream, a crashed run or an app stop releases dependent
  captures automatically.
- `ForceRelease` is administrator-only.
- A capture stream ending does **not** by itself mean the app is unselected forever; watch
  `changed` events or query `GetRouting`.

## Touch capture modes

`touch.panel.main` exposes backend- and mode-dependent functional key names. Full capture
uses `up`, `down`, `left`, `right`, `center`; partial capture also uses `play_pause`.
These are wire strings, not promises about physical position or glyph.

Request a capture mode explicitly. For touch, the framework rejects
`TOUCH_CAPTURE_MODE_UNSPECIFIED`.

| Mode | Device | App receives while active | Framework panel handling while active |
|---|---|---|---|
| `TOUCH_PARTIAL_GESTURES` | Mini | Buffered `center` and `play_pause` edges, a short standalone centre tap, or an exclusive inferred directional swipe | Framework retains volume/mic handling. Buffered app-owned edges are suppressed when a swipe wins; otherwise they are delivered in order. |
| `TOUCH_PARTIAL_GESTURES` | Fat | A delayed single tap anywhere delivers `center` press/release and a tap; a rapid double tap delivers only `play_pause` press/release. Directional swipes are exclusive gestures. | Circular volume remains framework-only. |
| `TOUCH_FULL_RAW` | Mini | Cardinal and `center` key edges and inferred gestures. No coordinates. | All framework panel handling is suppressed for the captured panel while active. |
| `TOUCH_FULL_RAW` | Fat | Raw normalized coordinates and cardinal or `center` key edges, classified at touchdown with a matching release. | All framework panel handling is suppressed for the captured panel while active. |

**Uncaptured behavior is unchanged.** When no app capture is active, the framework applies
its normal panel behavior for the device. In particular, uncaptured Mini keys act on their
own edges; the bounded app-edge buffering above applies only to Mini partial capture.

**Fat hold in partial capture.** A contact held continuously for 700 ms emits a `hold` gesture
with phase `start` at the threshold and phase `end` on its own lift; it does not also emit a
tap. A shorter contact remains on the tap/double-tap path. The hold belongs to one continuous
contact: a lift followed by a re-acquisition is rejoined only when the gap is at most 40 ms and
the touchdown lands within 0.13 panel units of the lift, which is the measured split-contact
window on this controller. A longer gap is missing evidence and is two contacts, never a hold.
Any rejoined contact cancels its hold, so fragments cannot add up to one. A short-gap rejoin
keeps a plausible single tap; a tracking-ID relabel across overlapping slots never resolves a
bare `center` tap or `play_pause` double tap, because the identity change is the signature of a
truncated hold. Both recovered forms may still resolve an exclusive swipe or circle. Movement
that becomes a swipe, or movement recognised as a circle, cancels the pending hold. Fat full
capture emits no `hold`; it forwards raw reports and the touchdown key edges without stitching.

**Fat uncaptured hold.** With no app capture, the same continuous 700 ms hold activates the
selected assistant during the hold. In hold-to-talk the matching lift ends the turn;
in hold-to-summon it leaves the turn
open. A press that dismisses a sounding alert or an assistant turn is consumed with its hold
and release and never activates. A short contact remains a media tap. None of this changes the
Mini contract above.

On both panels, publish `MediaPlayerService` for standalone music. When there is no
active voice conversation, microphone stream or turn capture, playing that music does
not consume the media key as assistant dismissal. Associate reply audio with its
conversation, not with the standalone player.

For `touch.panel.main`, capability advertisement and delivered evidence are backend-specific.
Mini advertises partial gestures without raw coordinates; it does not emit raw coordinate
contacts and never invents them. Fat may advertise raw coordinates, but fixed touchdown key
and centre-size classification remain pending calibration until measured on-device.

`InputService.WatchInput` accepts `observe_contacts=true` as an opt-in for
coordinate-panel partial captures. In addition to the usual resolved keys and
gestures, it emits `raw` events containing a complete snapshot of currently
held contact IDs (`touching=true`), without coordinates or backend samples;
an empty list means all contacts are released. An initial snapshot is sent
when subscribing. These snapshots are observations only: framework volume and
gesture ownership is unchanged. A slow observer is disconnected rather than
left with stale held state. Requesting this option for a full-raw capture or
a non-coordinate panel fails with `FAILED_PRECONDITION`; normal subscriptions
are unchanged. The Go SDK exposes this as `WatchInputContacts`.

## Gestures

Gestures are semantic direction events derived from backend touch evidence. The framework
owns backend-specific inference and normalizes the result into the same gesture contract.

| Gesture | Recognition |
|---|---|
| `swipe_left` / `swipe_right` / `swipe_up` / `swipe_down` | Exclusive directional gestures derived from touch evidence. Mini uses distinguishable ordered key paths; a lone edge is a normal key action, not a swipe. Fat partial capture derives swipes from coordinates. |
| `circle_cw` / `circle_ccw` | Circular semantic gestures depend on backend and mode. Fat partial capture uses circular movement for framework volume rather than delivering a circle to the app. |

**Centre radius / touchdown mapping:** the operator tested the Fat centre radius on Capsule-14.
The exact radius and touchdown boundaries are not a stable cross-revision app contract.

**Mini single-edge physical limitation:** on real Mini hardware a finger crossing the pad is
reported as one key at a time, so a centre contact and an edge can never overlap in the same
evdev evidence. A single edge without centre evidence is ambiguous and remains a normal key
action; recognition must not fabricate missing overlap/coordinate evidence.

## Key events and release rules

Both capture modes receive key events as `KeyInput{key, pressed}`. Full capture uses
the functional wire strings `up/down/left/right/center`; partial capture also uses `play_pause`.

- Delivered keys depend on device and capture mode. Mini partial capture buffers app-owned
  `center` and `play_pause` edges while resolving gestures. A released centre waits up to
  250 ms for a swipe; a winning swipe suppresses its buffered constituent edges, otherwise
  they are replayed in order. A short standalone centre also emits a tap. Framework
  volume/mic handling is retained. In Fat
  partial capture, a delayed single tap anywhere delivers `center` and a tap; a rapid double tap
  delivers only `play_pause` edges. The framework retains circular volume.
- In full capture, both Mini and Fat deliver cardinal and `center` key names. Mini infers
  swipes from centre evidence without coordinates; a bare opposite-volume pair stays two key
  steps. Fat delivers raw normalized coordinates; fixed touchdown key and
  centre size are pending calibration.
- On Fat full capture, backend contact loss emits a `cancelled` gesture first, followed by
  available raw ends and matching key releases. Clear held state on `cancelled` without
  completing release-driven actions. This is a software contract, not a device verification.
- A circle gesture is made of ordinary key edges. When a backend resolves a circle after those
  edges were delivered, do not expect the gesture to retract a key you already got unless the
  contract explicitly states a revert for that backend/mode.
- A press the framework consumed before your capture is selected never reaches you, and its
  release is swallowed; do not wait for a matching pair.
- If your UI changes what the panel means, provide an explicit way to dismiss or exit, and
  release the capture when you no longer need it. A capture is not an indefinite lock: the user's
  controls return when you release, close the presentation, or your run ends.
- Never synthesize or replay input events, and never assume raw coordinates exist.

## Limits

| Limit | Current behavior |
|---|---|
| Several presentations per app | Allowed, but only the earliest eligible one is a baseline; the daemon logs a contract warning. |
| Unready capture | Acquired, listed with `ready=false`, never selected until content arrives. |
| Capture of a foreign presentation | `INVALID_ARGUMENT`; presentations and captures are run-scoped. |
| Touch capture without a mode | `INVALID_ARGUMENT`. |
| Full capture on a key-only backend | Supported for delivered keys and inferred gestures; raw coordinates are absent and never invented. |
| Raw coordinates on the Mini | Not available and never invented. |
| Mini single-edge physical swipe | A physical swipe over the full panel may be reported as a single indistinguishable key edge pair. The framework does not claim multi-contact swipe recognition from such evidence; only distinguishable ordered key paths produce a swipe. Otherwise the event remains its normal key action. A bare opposite-volume pair is not such evidence and stays two key steps. |
| Input bypass | Not available; `WatchInput` requires the selected capture. |
| Force release | Administrator only. |
| Retroactive gesture | A capture that becomes selected mid-sequence cancels the pending sequence; no retroactive gesture is delivered for it. Keys/edges already resolved or consumed under the previously active contract remain governed by that contract. |