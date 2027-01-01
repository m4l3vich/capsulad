package turn

import (
	"encoding/binary"
	"math"
	"time"

	"capsulad/sdk/speech"
)

// endpointer combines shared speech-band detection with per-turn RMS evidence.

// SilenceFloorDBFS is the integrated level below which a turn is treated as
// having captured no audio to recognize. Digital silence and a disconnected or
// muted microphone sit far below it; quiet room noise at normal gain does not.
const SilenceFloorDBFS = -60.0

type endpointer struct {
	speechSeen bool
	vad        speech.Endpointer
	ended      bool
	// Integrated energy over every frame folded in. It is accumulated from the
	// normalized samples the gate already reads, so measuring a turn costs no
	// extra pass and no copy of the PCM.
	sumSquares float64
	samples    int64
}

type endState struct {
	speechSeen  bool
	endOfSpeech bool
	elapsed     time.Duration
}

func newEndpointer(_ time.Duration) *endpointer {
	return &endpointer{}
}

// frame folds one captured block into the gate. Non-16-bit-aligned input is
// ignored rather than misread.
func (e *endpointer) frame(pcm []byte, now time.Time) {
	e.frameFeed(pcm, now, speech.FeedLive)
}

func (e *endpointer) frameFeed(pcm []byte, now time.Time, feed speech.Feed) {
	if len(pcm) < 2 {
		return
	}
	var sum float64
	samples := 0
	for offset := 0; offset+1 < len(pcm); offset += 2 {
		value := float64(int16(binary.LittleEndian.Uint16(pcm[offset:offset+2]))) / 32768
		sum += value * value
		samples++
	}
	if samples == 0 {
		return
	}
	e.sumSquares += sum
	e.samples += int64(samples)
	events := e.vad.Observe(pcm, 16000, feed)
	e.speechSeen = e.vad.ConfirmedSpeech()
	e.ended = e.ended || events.Ended
}

// rmsDBFS is the integrated level of every frame folded in so far. A turn with
// no samples, or with digital silence only, reports the -120 dBFS floor rather
// than a negative infinity that no log line can read.
func (e *endpointer) rmsDBFS() float64 {
	if e.samples == 0 || e.sumSquares <= 0 {
		return -120
	}
	return 20 * math.Log10(math.Sqrt(e.sumSquares/float64(e.samples)))
}

// state reports the gate's view at now.
func (e *endpointer) state(now time.Time) endState {
	return endState{
		speechSeen:  e.speechSeen,
		endOfSpeech: e.ended,
		elapsed:     time.Duration(e.samples) * time.Second / 16000,
	}
}
