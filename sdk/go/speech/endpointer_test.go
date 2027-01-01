package speech

import (
	"encoding/binary"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

func TestStreamBoundaries(t *testing.T) {
	tr := &Endpointer{}
	cal := whiteNoisePCM(1, 0.01)
	warm := speechPCM(0.5, 0.2)
	tr.Observe(cal, fixtureRate, FeedCalibrate)
	count := tr.calCount
	if ev := tr.Observe(warm, fixtureRate, FeedWarm); ev != (Events{}) || tr.calCount != count || tr.Active() {
		t.Fatalf("warm audio affected calibration or detection: %+v", ev)
	}
	tr.Observe(make([]byte, 840), fixtureRate, FeedLive)
	if tr.fill == 0 || !tr.armed {
		t.Fatal("expected a partial frame and calibrated floor")
	}
	tr.Gap()
	if tr.fill != 0 || !tr.armed || tr.Active() {
		t.Fatal("gap did not clear partial audio while preserving floor")
	}
	tr.Observe(cal, 8000, FeedCalibrate)
	if tr.rate != 8000 || tr.armed || tr.calCount == 0 {
		t.Fatal("rate change did not reset the prior stream")
	}
	tr.Reset()
	if tr.calCount == 0 || tr.armed {
		t.Fatal("reset did not retain pending calibration")
	}
}

// The wakeword itself is in the pre-roll window. A low percentile must keep a
// late phrase from raising the floor above the following speech.
func TestSpeechTrackerCalibrationIgnoresLateWord(t *testing.T) {
	tr := &Endpointer{}
	for range 50 {
		tr.calibrate(0.002)
	}
	for range 30 {
		tr.calibrate(0.2) // the word that triggered the activation
	}
	tr.finishCalibration()
	if !tr.armed {
		t.Fatal("calibration did not arm the tracker")
	}
	if gate := math.Max(speechBandFloorMin, tr.floor*speechBandOnset); gate > 0.02 {
		t.Fatalf("late word raised the onset gate to %f", gate)
	}
}

// The old detector classified background by zero-crossing rate, which only
// recognizes broadband noise. A colored room (fan hum, air conditioner,
// low-frequency rumble) reads as low-frequency, so the escape never fired and a
// turn held the microphone until the listen cap. These fixtures reproduce that
// room and the speech over it without recorded audio.

const fixtureRate = 16000

// pcmFromSamples normalizes samples to the requested full-scale RMS and encodes
// 16-bit little-endian mono.
func pcmFromSamples(samples []float64, level float64) []byte {
	sum := 0.0
	for _, s := range samples {
		sum += s * s
	}
	scale := 1.0
	if rms := math.Sqrt(sum / float64(len(samples))); rms > 0 {
		scale = level / rms
	}
	pcm := make([]byte, len(samples)*2)
	for i, s := range samples {
		v := s * scale
		if v > 1 {
			v = 1
		}
		if v < -1 {
			v = -1
		}
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(v*32767)))
	}
	return pcm
}

// roomNoisePCM renders a colored, non-stationary room: a low-frequency harmonic
// hum with slow wobble, shaped hiss and fan buffeting that moves the level by
// several times. Deterministic; no recorded audio.
func roomNoisePCM(seconds int, level float64) []byte {
	frames := seconds * fixtureRate
	samples := make([]float64, frames)
	rng := rand.New(rand.NewPCG(0x9e3779b9, 0x85ebca6b))
	var shaped [3]float64
	for i := range samples {
		t := float64(i) / fixtureRate
		hum := 0.0
		for k, tone := range [][2]float64{{95, 1}, {145, .7}, {205, .5}, {310, .35}, {430, .25}, {620, .15}} {
			wobble := 1 + 0.02*math.Sin(2*math.Pi*0.11*t+float64(k)*1.7)
			hum += tone[1] * math.Sin(2*math.Pi*tone[0]*wobble*t+float64(k)*1.3)
		}
		white := rng.Float64()*2 - 1
		for k := range shaped {
			shaped[k] += (white - shaped[k]) * 0.25
		}
		// A synthetic fan/AC room matched to the authorized capture's band
		// statistics: band/full RMS 0.39, 160 ms band-level relative deviation
		// 0.118 median / 0.180 at the 90th percentile. (That capture is external
		// music, not a fan and not speech-free; only its level statistics are
		// borrowed here, not a noise label.) Fan buffeting moves the low hum,
		// in-band air movement wanders the hiss, and the room breathes slightly.
		am := 1 + 0.28*math.Sin(2*math.Pi*0.17*t) + 0.18*math.Sin(2*math.Pi*3.7*t+1.1)
		wander := 1 + 0.4*math.Sin(2*math.Pi*0.23*t+0.7) + 0.2*math.Sin(2*math.Pi*4.3*t+2.1)
		glob := 1 + 0.25*math.Sin(2*math.Pi*0.31*t+1.9) + 0.15*math.Sin(2*math.Pi*6.7*t)
		// The authorized capture's 99th-percentile deviation came from music
		// from external speakers, not from the fan this fixture models; its
		// p50/p90 (matched above) are the noise profile to preserve.
		samples[i] = (hum*am + shaped[2]*wander) * glob
	}
	return pcmFromSamples(samples, level)
}

// whiteNoisePCM renders flat broadband noise from a seeded generator.
func whiteNoisePCM(seconds int, level float64) []byte {
	samples := make([]float64, seconds*fixtureRate)
	rng := rand.New(rand.NewPCG(0x2545f491, 0x1b873593))
	for i := range samples {
		samples[i] = rng.Float64()*2 - 1
	}
	return pcmFromSamples(samples, level)
}

// speechPCM renders speech-like audio: a glottal harmonic stack with a moving
// spectral tilt, a 4.5 Hz syllable envelope and periodic fricative bursts. It
// matches the way real speech modulates the 300-3400 Hz band; a steady tone is
// deliberately not used, because a tone is indistinguishable from a hiss.
func speechPCM(seconds, level float64) []byte {
	frames := int(seconds * fixtureRate)
	samples := make([]float64, frames)
	rng := rand.New(rand.NewPCG(0x51ed270b, 0xc2b2ae35))
	var phase float64
	for i := range samples {
		t := float64(i) / fixtureRate
		f0 := 118 + 10*math.Sin(2*math.Pi*0.9*t)
		phase += 2 * math.Pi * f0 / fixtureRate
		tilt := 0.85 + 0.45*math.Sin(2*math.Pi*1.3*t+0.8)
		src := 0.0
		for k := 1; k <= 40; k++ {
			if 130*k > 7000 {
				break
			}
			src += math.Sin(float64(k)*phase+float64(k)*0.7) / math.Pow(float64(k), tilt)
		}
		env := math.Max(0, math.Sin(2*math.Pi*4.5*t+0.2))
		samples[i] = math.Pow(env, 0.5) * src
	}
	for start := int(0.06 * fixtureRate); start < frames; start += 4000 {
		for j := 0; j < 800 && start+j < frames; j++ {
			samples[start+j] += 0.6 * (rng.Float64()*2 - 1) * float64(800-j) / 800
		}
	}
	return pcmFromSamples(samples, level)
}

// mixPCM adds two PCM streams over their common length, clamping to full scale.
func mixPCM(a, b []byte) []byte {
	n := min(len(a), len(b))
	out := make([]byte, n)
	for i := 0; i+1 < n; i += 2 {
		sum := int32(int16(binary.LittleEndian.Uint16(a[i:]))) +
			int32(int16(binary.LittleEndian.Uint16(b[i:])))
		if sum > math.MaxInt16 {
			sum = math.MaxInt16
		}
		if sum < math.MinInt16 {
			sum = math.MinInt16
		}
		binary.LittleEndian.PutUint16(out[i:], uint16(int16(sum)))
	}
	return out
}

type trackerEvents struct {
	started, ended, rejected int // sample index, -1 when absent
	confirmed                bool
	active                   bool
}

// runTracker calibrates from preroll and then classifies pcm as live audio,
// feeding both in chunks of chunkBytes.
func runTracker(pcm, preroll []byte, chunkBytes int) trackerEvents {
	res := trackerEvents{started: -1, ended: -1, rejected: -1}
	tr := &Endpointer{}
	feed := func(data []byte, mode Feed) {
		for offset := 0; offset < len(data); offset += chunkBytes {
			end := min(offset+chunkBytes, len(data))
			if end%2 != 0 {
				end--
			}
			if end <= offset {
				break
			}
			ev := tr.Observe(data[offset:end], fixtureRate, mode)
			at := end / 2
			if ev.Started && res.started < 0 {
				res.started = at
			}
			if ev.Ended && res.ended < 0 {
				res.ended = at
				// An end is only produced for a confirmed utterance; capture
				// that before the tracker clears the per-hypothesis state.
				res.confirmed = true
			}
			if ev.Rejected && res.rejected < 0 {
				res.rejected = at
			}
		}
	}
	feed(preroll, FeedCalibrate)
	feed(pcm, FeedLive)
	res.active = tr.Active()
	return res
}

func sampleClock(frames int) time.Duration {
	return time.Duration(frames) * time.Second / fixtureRate
}

// Intended contract: a voice in the 300-3400 Hz band whose level is modulated,
// over a loud colored room that swings in level and returns afterwards, must
// start a turn after 60 ms and end it 700 ms after the voice stops, producing
// exactly one reply. Room noise alone must never become an utterance.
func TestSpeechTrackerEndsAfterSpeechOverColoredRoom(t *testing.T) {
	noise := roomNoisePCM(6, 0.06)
	preroll := noise[:fixtureRate*2]
	speech := speechPCM(1.2, 0.2)
	start := fixtureRate * 2
	body := mixPCM(speech, noise[start:start+len(speech)])
	pcm := append(body, noise[start+len(speech):]...)

	res := runTracker(pcm, preroll, 640)
	if res.started < 0 {
		t.Fatalf("speech over the colored room was not detected: %+v", res)
	}
	if onset := sampleClock(res.started); onset > 300*time.Millisecond {
		t.Fatalf("onset at %s, want within 300 ms", onset)
	}
	if res.rejected >= 0 || res.ended < 0 {
		t.Fatalf("turn did not finish as speech: %+v", res)
	}
	speechEnd := sampleClock(len(speech) / 2)
	if end := sampleClock(res.ended); end < speechEnd+400*time.Millisecond || end > speechEnd+1100*time.Millisecond {
		t.Fatalf("end at %s, want about 700 ms after speech at %s", end, speechEnd)
	}
	if !res.confirmed {
		t.Fatal("the reply decision was not confirmed")
	}
}

// A dropped chunk after the voice was confirmed must not discard the turn.
// The classifier restarts without splicing audio across the gap, but the
// hypothesis and the recent voice level survive, so the silence that follows
// still ends the utterance instead of leaving it to be cancelled as "no
// speech" three seconds later.
func TestSpeechTrackerGapPreservesConfirmedUtterance(t *testing.T) {
	noise := roomNoisePCM(8, 0.06)
	preroll := noise[:fixtureRate*2]
	speech := speechPCM(0.8, 0.2)
	body := mixPCM(speech, noise[fixtureRate*2:fixtureRate*2+len(speech)])

	tr := &Endpointer{}
	tr.Observe(preroll, fixtureRate, FeedCalibrate)
	feed := func(data []byte) (ended, rejected bool) {
		for off := 0; off+1 < len(data); off += 640 {
			end := min(off+640, len(data))
			if end%2 != 0 {
				end--
			}
			ev := tr.Observe(data[off:end], fixtureRate, FeedLive)
			if ev.Ended {
				return true, rejected
			}
			if ev.Rejected {
				rejected = true
			}
		}
		return false, rejected
	}

	if ended, rejected := feed(body); ended || rejected {
		t.Fatalf("the utterance finished before the gap: ended=%v rejected=%v", ended, rejected)
	}
	if !tr.ConfirmedSpeech() || !tr.Active() {
		t.Fatal("the utterance was not confirmed before the gap")
	}

	tr.Gap()
	if !tr.Active() || !tr.ConfirmedSpeech() {
		t.Fatal("the gap discarded the confirmed utterance")
	}

	ended, rejected := feed(noise[fixtureRate*2+len(speech):])
	if !ended {
		t.Fatal("silence after the gap did not end the confirmed utterance")
	}
	if rejected {
		t.Fatal("the tail after the gap was classified as noise")
	}
}

// Outcome matrix for acoustic fixtures that share the standard 640-byte
// runTracker harness: noise/room rejection, cold-start behavior, quiet/short
// speech, room bumps, and the documented steady-tone limitation.
func TestSpeechTrackerOutcomes(t *testing.T) {
	room6 := roomNoisePCM(6, 0.06)
	roomPreroll := room6[:fixtureRate*2]
	quiet4 := whiteNoisePCM(4, 0.0015)
	quiet2 := quiet4[:fixtureRate*2]

	mixIntoRoom := func(clip []byte) []byte {
		start := fixtureRate * 2
		return append(mixPCM(clip, room6[start:start+len(clip)]), room6[start+len(clip):]...)
	}

	tone := make([]byte, fixtureRate*2) // 1 s at 430 Hz
	for i := 0; i < fixtureRate; i++ {
		v := int16(0.15 * 32767 * math.Sin(2*math.Pi*430*float64(i)/fixtureRate))
		binary.LittleEndian.PutUint16(tone[i*2:], uint16(v))
	}

	room5 := roomNoisePCM(5, 0.06)
	block := fixtureRate / 5 * 2 // 200 ms
	silence := make([]byte, fixtureRate*60/1000*2)
	var splicedRoom []byte
	for i := 0; i < len(room5); i += block {
		splicedRoom = append(splicedRoom, room5[i:min(i+block, len(room5))]...)
		splicedRoom = append(splicedRoom, silence...)
	}

	bump150 := whiteNoisePCM(1, 0.3)[:int(0.15*fixtureRate)*2]
	bump250 := whiteNoisePCM(1, 0.3)[:int(0.25*fixtureRate)*2]
	shortSpeech := speechPCM(0.3, 0.05)
	blip := speechPCM(0.12, 0.12)

	cases := []struct {
		name         string
		pcm          []byte
		preroll      []byte
		wantReply    bool
		wantRejected bool
	}{
		{
			name:    "colored_room_noise_no_reply",
			pcm:     roomNoisePCM(8, 0.06)[fixtureRate*2:],
			preroll: roomPreroll,
		},
		{
			name:    "steady_broadband_noise_no_reply",
			pcm:     whiteNoisePCM(4, 0.1),
			preroll: quiet2,
		},
		{
			name:      "cold_start_voiced_from_first_sample",
			pcm:       append(append([]byte{}, sustainedVowelPCM(1.2, 0.2)...), quiet4[:fixtureRate*3]...),
			wantReply: true,
		},
		{
			// Documented limitation: a steady 430 Hz tone that starts mid-turn
			// and stops is answered like a held vowel once its level falls.
			name:      "steady_tone_mid_turn_limitation",
			pcm:       mixIntoRoom(tone),
			preroll:   roomPreroll,
			wantReply: true,
		},
		{
			name:      "quiet_composed_word_over_fan_room",
			pcm:       mixIntoRoom(composedWordPCM()),
			preroll:   roomPreroll,
			wantReply: true,
		},
		{
			name:      "quiet_word_over_colored_room",
			pcm:       mixIntoRoom(speechPCM(1.0, 0.12)),
			preroll:   roomPreroll,
			wantReply: true,
		},
		{
			name:    "mid_turn_room_no_reply",
			pcm:     room6,
			preroll: quiet2,
		},
		{
			name: "silence_spliced_room_no_reply",
			pcm:  splicedRoom,
		},
		{
			name:         "room_bump_150ms_rejected",
			pcm:          mixIntoRoom(bump150),
			preroll:      roomPreroll,
			wantRejected: true,
		},
		{
			name:         "room_bump_250ms_rejected",
			pcm:          mixIntoRoom(bump250),
			preroll:      roomPreroll,
			wantRejected: true,
		},
		{
			// Also verifies calibration does not absorb speech from the first live chunk.
			name:      "quiet_short_speech_from_first_chunk",
			pcm:       append(mixPCM(shortSpeech, quiet4[:len(shortSpeech)]), quiet4...),
			preroll:   quiet4,
			wantReply: true,
		},
		{
			name:    "sub_min_speech_blip_no_reply",
			pcm:     append(mixPCM(blip, quiet4[:len(blip)]), quiet4...),
			preroll: quiet4,
		},
		{
			name: "cold_start_room_no_reply",
			pcm:  room6,
		},
		{
			name:      "cold_start_delayed_speech",
			pcm:       append(append(append([]byte{}, quiet4[:fixtureRate]...), speechPCM(0.8, 0.15)...), quiet4[:fixtureRate*3]...),
			wantReply: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runTracker(tc.pcm, tc.preroll, 640)
			if tc.wantReply {
				if res.started < 0 || res.ended < 0 || !res.confirmed {
					t.Fatalf("expected confirmed reply, got %+v", res)
				}
				return
			}
			if res.ended >= 0 || res.confirmed {
				t.Fatalf("unexpected reply: %+v", res)
			}
			if tc.wantRejected && res.rejected < 0 {
				t.Fatalf("expected noise rejection, got %+v", res)
			}
		})
	}
}

// resonatorSection is a two-pole band-pass used to synthesize formants.
func resonatorSection(rate, freq, bandwidth float64) biquad {
	w0 := 2 * math.Pi * freq / rate
	q := freq / bandwidth
	alpha := math.Sin(w0) / (2 * q)
	cos := math.Cos(w0)
	a0 := 1 + alpha
	return biquad{
		b0: alpha / a0, b1: 0, b2: -alpha / a0,
		a1: -2 * cos / a0, a2: (1 - alpha) / a0,
	}
}

// sustainedVowelPCM renders a continuously voiced vowel: a jittered, vibrato
// glottal pulse train through three fixed formants, plus faint breath noise.
// Unlike speechPCM it has no syllables or consonants, so it tests the case a
// modulation-only endpoint would wrongly cut off.
func sustainedVowelPCM(seconds, level float64) []byte {
	frames := int(seconds * fixtureRate)
	source := make([]float64, frames)
	rng := rand.New(rand.NewPCG(0x2f6b1e3d, 0x9a4c7f11))
	var phase float64
	for i := range source {
		t := float64(i) / fixtureRate
		f0 := 120 * (1 + 0.02*math.Sin(2*math.Pi*5.2*t)) * (1 + 0.003*(rng.Float64()*2-1))
		phase += 2 * math.Pi * f0 / fixtureRate
		sum := 0.0
		for k := 1; k <= 40; k++ {
			if 120*k > 7000 {
				break
			}
			sum += math.Sin(float64(k)*phase) / float64(k)
		}
		source[i] = sum
	}
	samples := make([]float64, frames)
	for n, formant := range [][2]float64{{700, 90}, {1220, 120}, {2600, 180}} {
		section := resonatorSection(fixtureRate, formant[0], formant[1])
		for i, v := range source {
			samples[i] += math.Pow(0.9, float64(n)) * section.process(v)
		}
	}
	attack := fixtureRate * 30 / 1000
	for i := range samples {
		samples[i] += 0.03 * (rng.Float64()*2 - 1)
		if i < attack {
			samples[i] *= float64(i) / float64(attack)
		}
	}
	return pcmFromSamples(samples, level)
}

// A capture gap must not re-learn a floor from a voice already in progress: the
// room estimate survives, and the stream state around it is discarded.
func TestSpeechTrackerResetKeepsTheLearnedFloor(t *testing.T) {
	noise := roomNoisePCM(6, 0.06)
	tr := &Endpointer{}
	feed := func(pcm []byte, mode Feed) Events {
		var ev Events
		for offset := 0; offset < len(pcm); offset += 640 {
			end := min(offset+640, len(pcm))
			if end%2 != 0 {
				end--
			}
			e := tr.Observe(pcm[offset:end], fixtureRate, mode)
			ev.Started = ev.Started || e.Started
			ev.Ended = ev.Ended || e.Ended
			ev.Rejected = ev.Rejected || e.Rejected
		}
		return ev
	}
	feed(noise[:fixtureRate*2], FeedCalibrate)
	feed(noise[fixtureRate*2:fixtureRate*3], FeedLive)
	floor := tr.floor
	if floor <= 0 {
		t.Fatal("no floor was learned")
	}
	tr.Reset()
	if tr.floor != floor || !tr.armed {
		t.Fatalf("reset dropped the learned floor: got %f armed=%v, want %f", tr.floor, tr.armed, floor)
	}
	speech := speechPCM(1.0, 0.12)
	mixed := mixPCM(speech, noise[fixtureRate*3:fixtureRate*3+len(speech)])
	if ev := feed(mixed, FeedLive); !ev.Started {
		t.Fatal("speech after a gap was not detected against the retained floor")
	}
}

// Intended contract: a sustained voiced vowel is an utterance, not room. It must
// stay listening while the voice holds its level and only finish 700 ms after
// the level actually falls away to the room — no premature end, and a reply
// once it does end.
func TestSpeechTrackerKeepsSustainedVoicedSpeech(t *testing.T) {
	noise := roomNoisePCM(6, 0.06)
	preroll := noise[:fixtureRate*2]
	vowel := sustainedVowelPCM(1.6, 0.2)
	start := fixtureRate * 2
	body := mixPCM(vowel, noise[start:start+len(vowel)])
	pcm := append(body, noise[start+len(vowel):]...)
	res := runTracker(pcm, preroll, 640)
	if res.started < 0 || res.ended < 0 || !res.confirmed {
		t.Fatalf("sustained vowel over the room was not answered: %+v", res)
	}
	vowelEnd := sampleClock(len(vowel) / 2)
	if end := sampleClock(res.ended); end < vowelEnd+400*time.Millisecond {
		t.Fatalf("sustained vowel ended at %s, before it finished at %s: %+v", end, vowelEnd, res)
	}

	// A vowel that ends into a quiet room is answered the same way.
	quiet := whiteNoisePCM(4, 0.0015)
	res = runTracker(append(append([]byte{}, vowel...), quiet...), quiet, 640)
	if res.started < 0 || res.ended < 0 || !res.confirmed {
		t.Fatalf("sustained vowel followed by silence was not answered: %+v", res)
	}

	// A voice that gets louder without articulating is still the voice: it must
	// start, confirm, and finish only when the room returns — never early.
	soft := sustainedVowelPCM(0.8, 0.12)
	loud := sustainedVowelPCM(0.8, 0.25)
	pcm = append(append(append([]byte{}, soft...), loud...), noise[start:]...)
	res = runTracker(pcm, preroll, 640)
	voiceEnd := sampleClock(len(soft)/2 + len(loud)/2)
	if res.started < 0 {
		t.Fatalf("louder sustained voice was not detected: %+v", res)
	}
	if res.ended < 0 || !res.confirmed {
		t.Fatalf("louder sustained voice did not confirm and complete: %+v", res)
	}
	if end := sampleClock(res.ended); end < voiceEnd+400*time.Millisecond {
		t.Fatalf("louder sustained voice ended early at %s, voice ends at %s: %+v", end, voiceEnd, res)
	}
}

// composedWordPCM renders a short, low-SNR voiced word: a 60 ms articulated
// onset, a steady voiced vowel, one 60 ms articulated burst, then a steady
// vowel. Its total modulated time is ~120 ms (below the 140 ms articulation
// budget used before the fix), while its voiced time is ~340 ms. It is the
// public oracle for confirmation-on-voiced-time: modulation-only confirmation
// rejects it, the settled logic answers it.
func composedWordPCM() []byte {
	var out []byte
	out = append(out, speechPCM(0.06, 0.2)...)
	out = append(out, sustainedVowelPCM(0.1, 0.15)...)
	out = append(out, speechPCM(0.06, 0.2)...)
	out = append(out, sustainedVowelPCM(0.12, 0.15)...)
	return out
}

// The decision is integrated in sample time over fixed analysis frames, so the
// transport's chunk size cannot move the onset or the end by more than one
// chunk.
func TestSpeechTrackerChunkSizeDoesNotChangeDecisions(t *testing.T) {
	noise := roomNoisePCM(6, 0.06)
	preroll := noise[:fixtureRate*2]
	speech := speechPCM(1.2, 0.2)
	body := mixPCM(speech, noise[fixtureRate*2:fixtureRate*2+len(speech)])
	pcm := append(body, noise[fixtureRate*2+len(speech):]...)

	ref := runTracker(pcm, preroll, 640)
	for _, chunk := range []int{160, 320, 1280, 2560} {
		got := runTracker(pcm, preroll, chunk)
		if (got.started >= 0) != (ref.started >= 0) || (got.ended >= 0) != (ref.ended >= 0) {
			t.Fatalf("chunk %d changed the decision sequence: %+v vs %+v", chunk, got, ref)
		}
		// A decision is attributed to the chunk that completed its analysis
		// frame, so the reported time may trail by up to one chunk.
		tolerance := sampleClock(chunk / 2)
		for _, pair := range [][2]int{{got.started, ref.started}, {got.ended, ref.ended}} {
			if pair[0] < 0 {
				continue
			}
			if diff := sampleClock(pair[0] - pair[1]); diff < -tolerance || diff > tolerance {
				t.Fatalf("chunk %d moved a decision by %s: %+v vs %+v", chunk, diff, got, ref)
			}
		}
	}
}

// Genuinely continuous speech has no 700 ms unmodulated tail, so the tracker
// stays in the hypothesis and the caller's listen cap decides.
func TestSpeechTrackerContinuousSpeechHoldsTheTurn(t *testing.T) {
	quiet := whiteNoisePCM(2, 0.0015)
	res := runTracker(speechPCM(11, 0.2), quiet, 640)
	if res.ended >= 0 || res.rejected >= 0 {
		t.Fatalf("continuous speech auto-ended: %+v", res)
	}
	if !res.active {
		t.Fatal("continuous speech left the tracker inactive")
	}
}
