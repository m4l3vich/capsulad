package audio

import (
	"context"
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// idleManager is a manager whose mixer is not running, so a test drives each
// mixer quantum of a stream itself through streamTick: consumption is fully
// controlled.
func idleManager(t *testing.T) *Manager {
	t.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(context.Background(), clock, logs, &fakeDevice{}, Options{})
	t.Cleanup(m.Close)
	return m
}

// streamTick runs one mixer quantum for p, in the mixer's order, and returns
// the pulled stereo frames.
func streamTick(p *Playback) []float32 {
	out := make([]float32, p.mgr.out.RateHz*mixFrameMS/1000*2)
	p.drainControl()
	p.feed()
	p.mu.Lock()
	starved := p.queuedBytes == 0 && p.inputClosed
	p.mu.Unlock()
	if starved {
		p.conv.finish()
	}
	p.conv.pull(out)
	return out
}

func queuedBytes(p *Playback) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queuedBytes
}

// The queue is bounded by audio duration: a writer is accepted up to the
// bound and blocks beyond it until the mixer consumes, however the audio is
// chunked; a chunk longer than the whole bound is accepted piecewise as the
// mixer consumes, not rejected and not dropped. The resampler takes only the
// next quantum from a long chunk, so it does not become a second queue.
func TestPlaybackQueueBoundedByDuration(t *testing.T) {
	for _, format := range []backend.AudioFormat{
		{Format: backend.S16LE, RateHz: 48000, Channels: 2},
		{Format: backend.S16LE, RateHz: 44100, Channels: 2},
		{Format: backend.F32LE, RateHz: 16000, Channels: 1},
		{Format: backend.F32LE, RateHz: 192000, Channels: 2},
	} {
		m := idleManager(t)
		p, err := m.OpenPlayback("test.audio", "run", "", format, "")
		if err != nil {
			t.Fatal(err)
		}
		bound := playbackQueueBytes(format)
		wantFrames := min(format.RateHz*playbackQueueMS/1000, maxPlaybackQueueBytes/format.BytesPerFrame())
		if bound != wantFrames*format.BytesPerFrame() {
			t.Fatalf("%v: bound %d bytes, want %d frames", format, bound, wantFrames)
		}
		// Two seconds in writes as large as the per-write limit allows:
		// more than the bound, and at low rates in one write.
		total := 2 * format.RateHz * format.BytesPerFrame()
		piece := maxPlaybackItem - maxPlaybackItem%format.BytesPerFrame()
		done := make(chan error, 1)
		go func() {
			buf := make([]byte, piece)
			for left := total; left > 0; left -= piece {
				if err := p.Write(buf[:min(piece, left)]); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		deadline := time.Now().Add(2 * time.Second)
		for queuedBytes(p) < bound-format.BytesPerFrame() {
			if time.Now().After(deadline) {
				t.Fatalf("%v: queue reached %d of %d bytes", format, queuedBytes(p), bound)
			}
			time.Sleep(time.Millisecond)
		}
		select {
		case err := <-done:
			t.Fatalf("%v: write of %d bytes returned (%v) with a %d-byte bound and no consumption", format, total, err, bound)
		case <-time.After(50 * time.Millisecond):
		}
		if got := queuedBytes(p); got > bound {
			t.Fatalf("%v: queued %d bytes, bound %d", format, got, bound)
		}
		// Controlled consumption: each tick frees space and the writer
		// proceeds; the queue and the resampler stay bounded throughout.
		for ticks := 0; ; ticks++ {
			if ticks > 2*2000/mixFrameMS+100 {
				t.Fatalf("%v: writer and queue did not drain (queued %d)", format, queuedBytes(p))
			}
			streamTick(p)
			if q := queuedBytes(p); q > bound {
				t.Fatalf("%v: queued %d bytes, bound %d", format, q, bound)
			}
			if got := p.conv.srcFrames(); got > p.feedFrames {
				t.Fatalf("%v: resampler holds %d frames, feed bound %d", format, got, p.feedFrames)
			}
			if len(done) == 1 && queuedBytes(p) == 0 {
				break
			}
			time.Sleep(200 * time.Microsecond)
		}
		if err := <-done; err != nil {
			t.Fatalf("%v: write: %v", format, err)
		}
	}
}

// Many small writes are bounded the same way: the duration bound, not only
// the chunk count, stops the writer.
func TestPlaybackQueueBoundsSmallChunks(t *testing.T) {
	m := idleManager(t)
	format := backend.AudioFormat{Format: backend.S16LE, RateHz: 48000, Channels: 2}
	p, err := m.OpenPlayback("test.audio", "run", "", format, "")
	if err != nil {
		t.Fatal(err)
	}
	bound := playbackQueueBytes(format)
	// 25 ms chunks: 32 of them would exceed the 750 ms bound.
	chunk := make([]byte, format.RateHz*25/1000*format.BytesPerFrame())
	accepted := make(chan int, 1)
	go func() {
		n := 0
		for {
			if err := p.Write(chunk); err != nil {
				accepted <- n
				return
			}
			n += len(chunk)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for queuedBytes(p) < bound {
		if time.Now().After(deadline) {
			t.Fatalf("queue reached %d of %d bytes", queuedBytes(p), bound)
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if got := queuedBytes(p); got != bound {
		t.Fatalf("queued %d bytes, want exactly the %d-byte bound", got, bound)
	}
	p.Close()
	select {
	case n := <-accepted:
		if n != bound/len(chunk)*len(chunk) {
			t.Fatalf("writer was told %d whole chunks' bytes were accepted, bound %d", n, bound)
		}
	case <-time.After(time.Second):
		t.Fatal("abort did not unblock the writer")
	}
}

// A FLUSH published before a write must not discard that write, even when
// the mixer receives the new chunk on a tick whose command pass already ran:
// the producer sends the command, then the chunk, between the mixer's
// drainControl and feed. Applying the command only on the next tick reset the
// resampler after it had taken the new audio, so the cue went silent.
func TestFlushBeforeWriteSurvivesMidTickArrival(t *testing.T) {
	m := idleManager(t)
	in := backend.AudioFormat{Format: backend.S16LE, RateHz: 24000, Channels: 1}
	p, err := m.OpenPlayback("test.audio", "run", "", in, "")
	if err != nil {
		t.Fatal(err)
	}
	const backlogLevel, cueLevel = 0x1000, 0x2000
	// A backlog slightly longer than one quantum, so a remainder of it is
	// still queued or resampling when the next tick starts.
	if err := p.Write(s16Constant(backlogLevel, 250)); err != nil {
		t.Fatal(err)
	}
	streamTick(p)
	// The next tick: its command pass finds nothing ...
	p.drainControl()
	// ... then the producer flushes and writes the cue ...
	p.Control("FLUSH")
	if err := p.Write(s16Constant(cueLevel, 2400)); err != nil {
		t.Fatal(err)
	}
	p.CloseInput()
	// ... before the tick's feed and pull. Every cue frame must then play:
	// 2400 input frames are 4800 output frames at 48 kHz. The resampler
	// rises from and falls back to silence across half-level, so counting
	// output frames above half the cue counts the cue's length.
	out := make([]float32, p.mgr.out.RateHz*mixFrameMS/1000*2)
	p.feed()
	p.conv.pull(out)
	half := float32(cueLevel) / 32768 / 2
	played := 0
	for ticks := 0; ; ticks++ {
		for i := 0; i < len(out); i += 2 {
			if out[i] > half {
				played++
			}
		}
		if queuedBytes(p) == 0 && p.conv.drained() {
			break
		}
		if ticks > 40 {
			t.Fatal("cue never drained")
		}
		out = streamTick(p)
	}
	if played < 4800-1 || played > 4800+1 {
		t.Fatalf("played %d cue frames, want 4800: the flush discarded audio written after it", played)
	}
}

// Half-close drains every queued frame to the mixer, including audio written
// in one long chunk, and the accounting returns to zero.
func TestHalfCloseDrainsLongChunk(t *testing.T) {
	for _, rate := range []int{48000, 44100, 24000} {
		m := idleManager(t)
		format := backend.AudioFormat{Format: backend.S16LE, RateHz: rate, Channels: 1}
		p, err := m.OpenPlayback("test.audio", "run", "", format, "")
		if err != nil {
			t.Fatal(err)
		}
		const ms = 1500 // longer than the queue bound
		inFrames := rate * ms / 1000
		written := make(chan error, 1)
		go func() {
			err := p.Write(s16Constant(0x2000, inFrames))
			p.CloseInput()
			written <- err
		}()
		nonzero := 0
		for ticks := 0; ; ticks++ {
			if ticks > ms/mixFrameMS+50 {
				t.Fatalf("%d Hz: stream never drained", rate)
			}
			out := streamTick(p)
			for i := 0; i < len(out); i += 2 {
				if out[i] != 0 {
					nonzero++
				}
			}
			if len(written) == 1 && queuedBytes(p) == 0 && p.conv.drained() {
				break
			}
			time.Sleep(100 * time.Microsecond)
		}
		if err := <-written; err != nil {
			t.Fatal(err)
		}
		want := inFrames * 48000 / rate
		if nonzero < want-2 || nonzero > want+2 {
			t.Fatalf("%d Hz: %d nonzero output frames, want about %d", rate, nonzero, want)
		}
	}
}

func TestOpenPlaybackRejectsUnboundedFormats(t *testing.T) {
	m := idleManager(t)
	for _, f := range []backend.AudioFormat{
		{Format: backend.S16LE, RateHz: maxPlaybackRateHz + 1, Channels: 2},
		{Format: backend.S16LE, RateHz: 48000, Channels: maxPlaybackChannels + 1},
	} {
		if p, err := m.OpenPlayback("test.audio", "run", "", f, ""); err == nil {
			p.Close()
			t.Fatalf("format %v accepted", f)
		}
	}
}
