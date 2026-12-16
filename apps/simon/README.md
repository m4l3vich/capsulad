# Simon Says (`org.capsulad.simon`)

A physical Simon Says game for the Capsula Mini. The speaker's LED ring shows a
growing colour sequence and plays one packaged tone per colour; the player
repeats it with the four keys around the panel. The four-digit segment display
keeps the score. The game owns the ring, the score display, the speaker
playback stream and a full-panel touch capture only while a run is active, and
releases all four on every exit so the configured clock/ring baseline and the
normal panel controls return.

| | |
|---|---|
| App ID | `org.capsulad.simon` |
| Runtime | `quickjs` (foreground, no settings or actions) |
| Needs | an RGB LED ring with at least 4 pixels, a full-panel touch capture, a speaker; an optional four-digit segment display |
| Package | `manifest.toml`, `main.js`, this `README.md`, the pre-rendered `audio/*.wav` cues |

## Build and install

```sh
make capsulad-cli                 # host packager
make simon                        # -> build/apps/org.capsulad.simon-1.2.0.tar.gz

# with the daemon running, the CLI applies the package live:
capsulad-cli app install build/apps/org.capsulad.simon-1.2.0.tar.gz
capsulad-cli app start org.capsulad.simon
```

`sh apps/simon/build.sh` stages the package directly; `OUT=...` changes the
output directory and `PACKAGE=0` skips the archive. The test suite stays out of
the installed artifact.

The target needs the QuickJS script host (`make interpreter-quickjs`, installed
as `lib/capsulad-quickjs`). The host must provide `Call.tryRecv` and
`capsulad.readPackageFile`; a host without either is rejected with a clear log
line, so rebuild and ship the interpreter host rather than running without the
packaged cues.

## Tones

The nine cues are pre-rendered package files, not generated at runtime:

| Files | Use | Length |
|---|---|---|
| `audio/red-long.wav`, `audio/yellow-long.wav`, `audio/green-long.wav`, `audio/blue-long.wav` | replay cue for the colour | 320 ms |
| `audio/red-short.wav`, `audio/yellow-short.wav`, `audio/green-short.wav`, `audio/blue-short.wav` | accepted-press confirmation | 180 ms |
| `audio/error.wav` | wrong-answer cue (falling sweep) | 600 ms |

Every file is mono 16-bit PCM (`PCM_S16LE`) at 24 kHz in a RIFF/WAVE container.
The app reads each one once at startup through `capsulad.readPackageFile`,
validates the container and the format (including the declared RIFF length and
chunk padding), and sends the data chunk unchanged to the playback stream. It
does not synthesize samples or resample the cues.

A missing, unreadable or malformed cue is an unsupported package: the app logs
the offending path and stops before opening any presentation, capture or
playback stream. On a host without `readPackageFile` it logs that the
interpreter host must be rebuilt and stops the same way. The installed app
package must therefore include the entire `audio/` directory.

## How to play

The ring is read as a clock face: pixel 0 is the top, and indices advance
clockwise. Each side of the panel owns a 90-degree arc centred on its
direction (a boundary pixel goes to the next side clockwise), so the ring is
divided into four coloured arcs centred on the physical keys:

| Panel side | Key | Colour | Tone |
|---|---|---|---|
| North | `up` | Red | 392 Hz |
| East | `right` | Yellow | 523 Hz |
| South | `down` (marked circle) | Green | 659 Hz |
| West | `left` | Blue | 784 Hz |

1. The game waits 1 second in the ready state (`0000`, ring off) before the
   first sequence plays.
2. The game flashes the first colour on its ring arc and plays its tone.
3. Repeat it by pressing the matching side key. A correct press keeps that arc
   lit, plays the same tone briefly and increments the score.
4. Every completed round adds one random colour and, after a full 1 second
   pause with side keys ignored, replays the whole growing sequence before
   accepting input again. Side keys are ignored during a replay, while a
   round-complete display is shown, and during the error display; only the
   centre is meaningful then.
5. A wrong side key ends the round: the whole ring flashes white, a low falling
   tone plays, the display shows four dashes, and then the final score. Press
   any side key to retry from score zero, or hold the centre to leave.
6. Hold the unmarked centre for about 0.8 s to exit at any time. A shorter
   centre tap shows the hold hint and pauses a replay; releasing it resumes the
   replay where it stopped. The hold time is measured from the press, so the
   exit does not wait for the animation.
7. On a normal exit the display shows `good` for 500 ms and then `bye` for
   500 ms before the owned outputs return to baseline.

### Score and progress

The segment display shows the score zero-padded to four digits. **Score counts
accepted symbols**, so it rises with every correct press and always equals the
number of correct responses in the run. The colon is on while it is your turn,
off during playback and at the final score. All four decimal points light
briefly when a round is complete. The initial `0000` is the ready state.

If the device has no segment display, or the display cannot be captured, the
game runs without one: the growing ring sequence, its tones and the run length
are the progress indicator, and the score is written to the app log at every
accepted press and at the end. The panel controls and exit are unchanged. A
display with fewer than four digits is not used, because it cannot show the
whole score.

## Controls and ownership

While the game runs it holds a `TOUCH_FULL_RAW` capture of `touch.panel.main`,
so the four side keys and the centre are game input and the framework's volume,
mute, media and assistant actions pause. All four panel keys are the game's
symbols. The centre remains the documented way out.

On a normal exit the display shows `good` for 500 ms and then `bye` for 500 ms
before the owned outputs are released; on exit, failure or preemption the app:

- cancels the speaker playback stream, discarding any queued tone;
- cancels the touch input subscription;
- releases the panel, display and ring captures through
  `RoutingService.ReleaseCapture`;
- closes the ring and segment presentations.

That restores the configured baseline presentation for both resources and the
framework's normal panel semantics. A routing preemption (another owner taking
the ring or panel) is treated as a terminal interruption rather than continuing
with invisible output or a dead panel.

## Device requirements

The app reads capabilities instead of assuming a board:

- `DeviceService.ListResources` must advertise `light.ring.main` with
  `pixel_count >= 4` and `supports_rgb`, and `touch.panel.main` with
  `full_panel_available`;
- `AudioService.ListEndpoints` must advertise `audio.output.speaker`;
- `display.segment.front` is used only when it is available and advertises at
  least four digits. Colon and decimal points are used only when advertised.

Ring brightness follows the device's ring presentation brightness, and output
volume follows the master volume; the app never writes hardware or changes
either setting.

## Verification

```sh
node --test apps/simon/test/*.test.mjs
```

The contract suite loads the shipped `main.js` into a fake QuickJS host and
checks ring geometry at several advertised pixel counts, the colour/tone pair
for each side, the exact packaged WAV payload sent for replay and accepted
presses, RIFF boundary and chunk-padding regressions, the growing sequence and
score, input ordering (including
playback-period input being ignored), wrong-answer/retry, centre hold and tap,
no-display degradation, preemption, setup failures and the full release order.
A packaging test runs `build.sh` with `PACKAGE=0` and checks that the staged
tree contains every tone byte-for-byte and no test files. The suite is host
evidence for requests, frames and PCM, not a physical LED or acoustic
measurement; see `docs/VERIFICATION.md` for the device proof levels.