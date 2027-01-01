package speech

import (
	"encoding/binary"
	"math"
	"sort"
	"time"
)

// The framework's processed application tap already removes sub-80 Hz rumble,
// but a real room still carries most of its energy below 300 Hz: a fan, an air
// conditioner or traffic is a loud, slowly wandering low-frequency roar. A
// full-band energy or zero-crossing test cannot tell that room from a voice,
// and a "stationary" test that requires a flat broadband background never fires
// on it. One unannotated 10 s ambient capture from the device microphone (not a
// speech-absence guarantee) measured 76% of its energy below 300 Hz, with a
// 300-3400 Hz band level that swung by tens of percent and a zero-crossing rate
// far below any broadband threshold, which is exactly why the old escape never
// engaged.
//
// The assistant therefore measures only the speech band, 300-3400 Hz, and
// decides by modulation: speech alternates voiced syllables and consonants, so
// the band level moves by tens of percent within a few hundred milliseconds,
// while fans, hums, hisses and tones hold their band level steady however loud
// they are. On that ambient capture the band level's 160 ms relative deviation
// was 0.11 median and 0.19 at the 90th percentile; realistic speech mixed over
// the same capture measured 0.33-0.59.
//
// One band-pass, one learned floor and one modulation window drive onset, and
// the same recent-voice level decides the end: a voice that keeps its level
// (a sustained vowel) is preserved, while a room that returns is far below it.
// Everything is integrated in sample time over fixed 20 ms analysis frames
// assembled from the stream, never from transport chunk boundaries.
const (
	speechOnHold = 60 * time.Millisecond
	endSilence   = 700 * time.Millisecond
	minSpeech    = 140 * time.Millisecond
	// Capture evidence boundaries. speechBandFloorMin is the digital-silence
	// floor, so quiet speech is still detected with no measurable background.
	// speechBandOnset is how far the band must rise above the learned room:
	// the ambient capture peaked at 2.2x its own 20th percentile, while a voice
	// near the device exceeded 2.7x.
	speechBandHighHz   = 300.0
	speechBandLowHz    = 3400.0
	speechBandFloorMin = 0.0012
	speechBandFloorMax = 0.6
	// Two gates. An onset only needs a modulated rise above the room
	// (speechBandOnset); utterance evidence needs a clearly voiced level
	// (speechBandVoice). Keeping them separate lets a quiet word open a
	// hypothesis without making the room's own fluctuation count as voiced
	// time, which is what would confirm a transient.
	speechBandOnset = 1.25
	speechBandVoice = 1.6

	// Floor adaptation is deliberately symmetric and slow. A fast downward
	// rate once ratcheted the floor toward the room's quietest frames until the
	// room's own level sat above the onset gate; a measured room then confirmed
	// itself on a transient and answered it. The floor follows the room, it
	// does not chase its minima.
	speechBandFloorDown = 0.08
	speechBandFloorUp   = 0.08
	speechBandCold      = 160 * time.Millisecond
	speechBandColdRate  = 0.4

	// Speech evidence: 160 ms of sample time, and the relative mean absolute
	// deviation of the band level that separates a speaking voice from the
	// loudest ambient capture we have.
	modulationWindow    = 8
	modulationDeviation = 0.30

	// End of speech: the band level must fall well below the recent voiced
	// level (7 dB) and hold there. Syllable dips inside a word are shallower
	// than that, so they cannot end a word; a room that returns after an
	// utterance is far below it. speechReferenceRate follows the voiced level
	// so a voice that rises or falls slowly does not look like an offset.
	tailDrop            = 0.72
	speechReferenceRate = 0.2

	// Two independent kinds of utterance evidence. Articulated speech supplies
	// minSpeech of modulated band time. A continuously voiced vowel supplies no
	// modulation but a steady level clearly above the room for a longer hold:
	// a short unmodulated room event is a bump, while a vowel is sustained by
	// definition.
	steadyVoiceFloor     = 2.5
	steadyVoiceDeviation = 0.10
	steadyVoiceHold      = 400 * time.Millisecond

	// A short voiced event only counts as a word when it was articulated: at
	// least this much of its voiced time moved the band level. A flat room bump
	// carries none, while a quiet word still carries syllable structure.
	speechModulationHold = 40 * time.Millisecond

	// speechAnalysisMS is the fixed analysis frame. The processed tap delivers
	// 20 ms chunks; assembling frames of the same duration makes onset and end
	// independent of how many chunks one transport read returned.
	speechAnalysisMS = 20
)

// biquad is one Direct Form I second-order section. Two sections per edge give
// a 4th-order Butterworth band edge, which removes the room roar before the
// modulation test sees it.
type biquad struct {
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64
}

func (b *biquad) process(x float64) float64 {
	y := b.b0*x + b.b1*b.x1 + b.b2*b.x2 - b.a1*b.y1 - b.a2*b.y2
	b.x2, b.x1 = b.x1, x
	b.y2, b.y1 = b.y1, y
	return y
}

func highPassSection(rate, freq, q float64) biquad {
	w0 := 2 * math.Pi * freq / rate
	alpha := math.Sin(w0) / (2 * q)
	cos := math.Cos(w0)
	a0 := 1 + alpha
	return biquad{
		b0: (1 + cos) / 2 / a0, b1: -(1 + cos) / a0, b2: (1 + cos) / 2 / a0,
		a1: -2 * cos / a0, a2: (1 - alpha) / a0,
	}
}

func lowPassSection(rate, freq, q float64) biquad {
	w0 := 2 * math.Pi * freq / rate
	alpha := math.Sin(w0) / (2 * q)
	cos := math.Cos(w0)
	a0 := 1 + alpha
	return biquad{
		b0: (1 - cos) / 2 / a0, b1: (1 - cos) / a0, b2: (1 - cos) / 2 / a0,
		a1: -2 * cos / a0, a2: (1 - alpha) / a0,
	}
}

// Feed says what to do with captured samples. Pre-activation audio still
// runs through the band filter so the filter state is continuous, but it may
// only calibrate the floor (the oldest part of the window) or be discarded (the
// wakeword tail).
type Feed uint8

const (
	FeedLive Feed = iota
	FeedCalibrate
	FeedWarm
)

// Events reports the decisions produced while consuming one chunk. A
// chunk can complete several analysis frames, but a single frame starts or
// finishes at most one hypothesis.
type Events struct {
	Started  bool
	Ended    bool
	Rejected bool
}

// Endpointer classifies the processed microphone stream in the speech band.
type Endpointer struct {
	rate  int
	frame int // samples per analysis frame
	fill  int
	sum   float64 // band energy accumulated in the current frame

	hp1, hp2, lp1, lp2 biquad

	// floor is the learned band level of the room.
	floor float64
	cold  time.Duration
	armed bool

	// Rolling band-level window for the modulation test.
	window     [modulationWindow]float64
	windowN    int
	windowNext int

	// ref is the recent articulated speech level; tailLevel is the level the
	// rejected tail settled at, folded into the floor on a noise rejection.
	ref       float64
	tailLevel float64

	// coldOnset permits a level-only onset when no pre-roll was ever seen: the
	// first sound of a turn must not be swallowed by its own cold floor.
	coldOnset bool

	onRun     time.Duration
	speaking  bool
	speech    time.Duration // voiced band time above the room
	speechMod time.Duration // modulated portion of it
	steady    time.Duration // steady voiced band time, for vowels
	tail      time.Duration
	confirmed bool

	// Pre-roll calibration ring: bounded and deliberately a low percentile so
	// a late word cannot dominate it.
	calValues [64]float64
	calCount  int
	calNext   int
}

// Observe consumes captured PCM. It returns the decisions for every analysis
// frame the chunk completed. Sample rate changes (or a fresh tracker) rebuild
// the filters and forget the floor; a stream keeps a fixed format for a turn.
func (t *Endpointer) Observe(pcm []byte, rate int, feed Feed) (ev Events) {
	if rate <= 0 {
		rate = 16000
	}
	if rate != t.rate || t.frame == 0 {
		t.configure(rate)
	}
	for offset := 0; offset+1 < len(pcm); offset += 2 {
		sample := float64(int16(binary.LittleEndian.Uint16(pcm[offset:offset+2]))) / 32768
		band := t.lp2.process(t.lp1.process(t.hp2.process(t.hp1.process(sample))))
		t.sum += band * band
		t.fill++
		if t.fill < t.frame {
			continue
		}
		level := math.Sqrt(t.sum / float64(t.frame))
		t.sum, t.fill = 0, 0
		// The modulation window is sample-time state, so pre-activation audio
		// warms it: the first live frame is judged against the room, not
		// against an empty window.
		t.pushWindow(level)
		switch feed {
		case FeedCalibrate:
			t.calibrate(level)
		case FeedWarm:
		default:
			t.finishCalibration()
			t.step(level, &ev)
		}
	}
	return ev
}

func (t *Endpointer) configure(rate int) {
	*t = Endpointer{rate: rate}
	t.frame = rate * speechAnalysisMS / 1000
	if t.frame < 1 {
		t.frame = 1
	}
	// Butterworth 4th order as two cascaded sections per edge.
	t.hp1 = highPassSection(float64(rate), speechBandHighHz, 0.5412)
	t.hp2 = highPassSection(float64(rate), speechBandHighHz, 1.3066)
	t.lp1 = lowPassSection(float64(rate), speechBandLowHz, 0.5412)
	t.lp2 = lowPassSection(float64(rate), speechBandLowHz, 1.3066)
}

// calibrate records a pre-activation band level. finishCalibration turns the
// ring into a floor; no live frame is ever calibrated.
func (t *Endpointer) calibrate(level float64) {
	if math.IsNaN(level) || math.IsInf(level, 0) || level < 0 {
		return
	}
	t.calValues[t.calNext] = level
	t.calNext = (t.calNext + 1) % len(t.calValues)
	if t.calCount < len(t.calValues) {
		t.calCount++
	}
}

// finishCalibration freezes the pre-roll floor. The 30th percentile keeps the
// wakeword tail or a door slam from dominating the window; the factor restores
// roughly the mean of the room's band level.
func (t *Endpointer) finishCalibration() {
	if t.armed || t.calCount == 0 {
		return
	}
	sort.Float64s(t.calValues[:t.calCount])
	idx := t.calCount * 3 / 10
	t.floor = clampBandFloor(t.calValues[idx] * 1.1)
	t.armed = true
	t.cold = speechBandCold
	t.coldOnset = false
	t.calCount = 0
}

func clampBandFloor(level float64) float64 {
	if level < 0.0002 {
		return 0.0002
	}
	if level > speechBandFloorMax {
		return speechBandFloorMax
	}
	return level
}

func (t *Endpointer) Active() bool { return t.speaking }

// confirmedSpeech reports whether enough modulated speech has been seen in this
// hypothesis to answer. Only confirmed speech keeps the turn's no-speech window
// from expiring: a rejected noise hypothesis must not extend a turn.
func (t *Endpointer) ConfirmedSpeech() bool { return t.confirmed }

// reset forgets the stream and any hypothesis but keeps the learned floor and
// an in-progress pre-roll calibration: a capture gap is not evidence that the
// room changed, and relearning the floor from the first 160 ms after a gap
// could absorb a voice already in progress. The filters are rebuilt at the
// same rate (a zero rate would make the next chunk cold-start and discard the
// pre-roll calibration) and the modulation window is cleared, so no audio is
// spliced across the gap.
func (t *Endpointer) Reset() {
	rate := t.rate
	floor, armed, cold, coldOnset := t.floor, t.armed, t.cold, t.coldOnset
	calValues, calCount, calNext := t.calValues, t.calCount, t.calNext
	if rate > 0 {
		t.configure(rate)
	} else {
		*t = Endpointer{}
	}
	t.floor, t.armed, t.cold, t.coldOnset = floor, armed, cold, coldOnset
	t.calValues, t.calCount, t.calNext = calValues, calCount, calNext
}

// gap forgets the sample continuity of the stream without forgetting an
// utterance already confirmed. A dropped chunk is not evidence that speech
// ended, so the hypothesis and the recent voice level survive and the silence
// that follows can still end the turn. The filters, modulation window and
// frame accumulators restart, so no audio is spliced across the gap and the
// gap itself is never credited as end-of-speech silence.
func (t *Endpointer) Gap() {
	rate := t.rate
	floor, armed, cold, coldOnset := t.floor, t.armed, t.cold, t.coldOnset
	calValues, calCount, calNext := t.calValues, t.calCount, t.calNext
	speaking, confirmed := t.speaking, t.confirmed
	ref, tailLevel := t.ref, t.tailLevel
	if rate > 0 {
		t.configure(rate)
	} else {
		*t = Endpointer{}
	}
	t.floor, t.armed, t.cold, t.coldOnset = floor, armed, cold, coldOnset
	t.calValues, t.calCount, t.calNext = calValues, calCount, calNext
	t.speaking, t.confirmed = speaking, confirmed
	t.ref, t.tailLevel = ref, tailLevel
}

// resetDetection ends the current hypothesis but keeps the learned floor and the
// recent spectral window for the rest of the turn.
func (t *Endpointer) resetDetection() {
	t.speaking = false
	t.onRun = 0
	t.speech = 0
	t.speechMod = 0
	t.steady = 0
	t.tail = 0
	t.confirmed = false
	t.ref = 0
	t.tailLevel = 0
}

// adaptFloor follows the room's band level. Upward tracking only runs on
// unmodulated audio, so a word is never learned as background.
func (t *Endpointer) adaptFloor(level float64) {
	rate := speechBandFloorUp
	switch {
	case t.floor <= 0:
		rate = 1
	case t.cold < speechBandCold:
		rate = speechBandColdRate
	case level < t.floor:
		rate = speechBandFloorDown
	}
	if t.floor <= 0 {
		t.floor = level
	} else {
		t.floor += (level - t.floor) * rate
	}
	t.floor = clampBandFloor(t.floor)
}

// pushWindow appends one analysis frame's band level to the modulation window.
func (t *Endpointer) pushWindow(level float64) {
	t.window[t.windowNext] = level
	t.windowNext = (t.windowNext + 1) % modulationWindow
	if t.windowN < modulationWindow {
		t.windowN++
	}
}

// step classifies one analysis frame of sample time.
func (t *Endpointer) step(level float64, ev *Events) {
	frame := time.Duration(t.frame) * time.Second / time.Duration(t.rate)

	// Mean band level and its relative mean absolute deviation over the window.
	// Level and slow drift cancel out, so what remains is modulation.
	mean := 0.0
	for i := range t.windowN {
		mean += t.window[i]
	}
	mean /= float64(t.windowN)
	deviation := 0.0
	if mean > 0 {
		for i := range t.windowN {
			deviation += math.Abs(t.window[i] - mean)
		}
		deviation /= float64(t.windowN) * mean
	}

	if !t.armed {
		// No usable pre-roll: the first speechBandCold of audio establishes the
		// background from its quietest frame. A loud turn start is therefore not
		// learned, and the classifier never runs without a floor.
		t.cold = min(t.cold+frame, speechBandCold)
		// Do not arm a floor from a loud first 160 ms: a turn can open on a
		// voice already in progress, and a floor of 1.1x that voice would hide
		// it. The cold floor stays at the digital-silence value and a level-only
		// onset is allowed once it arms.
		t.floor = speechBandFloorMin
		t.coldOnset = true
		if t.cold >= speechBandCold {
			t.armed = true
			t.cold = 0
		}
		return
	}

	onsetGate := math.Max(speechBandFloorMin, t.floor*speechBandOnset)
	voiceGate := math.Max(speechBandFloorMin, t.floor*speechBandVoice)
	voiced := level > voiceGate
	modulated := level > onsetGate && t.windowN >= modulationWindow && deviation >= modulationDeviation

	// While listening, unmodulated audio is the room, even when it is loud: a
	// fan or an air conditioner must be learned so the onset gate can rise
	// above it. Articulated speech is never learned because its band level is
	// modulated, and during a hypothesis only the tail region is learned, so a
	// sustained vowel cannot be absorbed as background.
	// While listening, unmodulated audio is the room. A cold level onset is the
	// exception: do not learn the level that is about to become the utterance.
	if !t.speaking && !modulated && !(t.coldOnset && voiced) {
		t.adaptFloor(level)
		t.cold = min(t.cold+frame, speechBandCold)
	}

	if t.speaking {
		// Voiced band time above the learned room is the utterance evidence.
		// A quiet word over a loud room spends part of each syllable below the
		// onset gate; counting only modulated frames made its confirmation
		// budget too small, so any voiced frame counts.
		if voiced {
			t.speech += frame
			if modulated {
				t.speechMod += frame
			}
			// The reference is the recent voiced level, so a word that arrives
			// after a room hypothesis raised neither the tail nor an early end.
			// A one-frame room event (a door, a gust) is not the voice: a jump
			// above 1.6x the reference must not drag it up and turn the rest of
			// a word into a "drop".
			if level < t.ref*1.6 || t.ref <= 0 {
				t.ref += (level - t.ref) * speechReferenceRate
			}
		} else if t.speech -= frame / 2; t.speech < 0 {
			t.speech = 0
		}
		if !modulated {
			if t.speechMod -= frame / 2; t.speechMod < 0 {
				t.speechMod = 0
			}
		}
		// A room that starts mid-turn rises above the stale floor and can look
		// like a vowel, but its level keeps moving: one clear drop below the
		// recent voiced level restarts the steady hold, so the room can never
		// accumulate it. A genuinely steady vowel never drops.
		// A rise back to the recent voice level means the utterance resumed: a
		// dip accumulated by the room before a word arrived must not complete
		// inside that word. A jump far above the voice is a room event, not a
		// resumption, and must not restart the tail (a periodic room event would
		// otherwise postpone the end indefinitely).
		if t.ref > 0 && level > t.ref*1.05 && level < t.ref*1.6 {
			t.tail = 0
		}
		dropped := level < t.ref*tailDrop
		if voiced && !dropped && level > t.floor*steadyVoiceFloor && deviation < steadyVoiceDeviation {
			t.steady += frame
		} else {
			t.steady = 0
		}
		if (t.speech >= minSpeech && t.speechMod >= speechModulationHold) || t.steady >= steadyVoiceHold {
			t.confirmed = true
		}
		// End of speech is a sustained drop away from the recent voiced level,
		// not the absence of modulation: a returning fan/AC room is far below
		// the voice, while a sustained vowel keeps its level and is preserved.
		if dropped {
			t.tail += frame
			if t.tailLevel <= 0 {
				t.tailLevel = level
			} else {
				t.tailLevel += (level - t.tailLevel) * 0.2
			}
		} else if t.tail -= 2 * frame; t.tail < 0 {
			t.tail = 0
		}
		if t.tail < endSilence {
			return
		}
		confirmed := t.confirmed
		if confirmed {
			ev.Ended = true
		} else {
			// Positive noise evidence. Fold the level the tail settled at into
			// the floor so the same room does not immediately pass the onset
			// gate again.
			if t.tailLevel > t.floor {
				t.floor = clampBandFloor(t.tailLevel)
			}
			ev.Rejected = true
		}
		t.resetDetection()
		return
	}

	if !modulated && !(t.coldOnset && voiced) {
		t.onRun = 0
		return
	}
	t.onRun += frame
	if t.onRun < speechOnHold {
		return
	}
	t.coldOnset = false
	t.speaking = true
	// The window restarts at the onset: the modulation that opened the
	// hypothesis must not also confirm it, so a flat room bump that merely
	// started at a level step cannot become a word.
	t.windowN = 0
	t.windowNext = 0
	t.speech = t.onRun
	t.speechMod = 0
	t.steady = 0
	t.tail = 0
	t.confirmed = false
	t.ref = level
	t.tailLevel = 0
	t.onRun = 0
	ev.Started = true
}
