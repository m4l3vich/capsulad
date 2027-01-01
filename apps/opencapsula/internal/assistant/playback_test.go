package assistant

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"capsulad/apps/opencapsula/internal/protocol"
)

type fakePlayback struct {
	mu       sync.Mutex
	chunks   [][]byte
	writes   int
	closed   bool
	aborted  bool
	writeErr error
	wrote    chan struct{}
}

func (f *fakePlayback) Write(pcm []byte) error {
	f.mu.Lock()
	if f.writeErr != nil {
		err := f.writeErr
		f.mu.Unlock()
		return err
	}
	f.chunks = append(f.chunks, append([]byte(nil), pcm...))
	f.writes++
	f.mu.Unlock()
	if f.wrote != nil {
		select {
		case f.wrote <- struct{}{}:
		default:
		}
	}
	return nil
}

func (f *fakePlayback) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakePlayback) Abort() error {
	f.mu.Lock()
	f.aborted = true
	f.mu.Unlock()
	return nil
}

func (f *fakePlayback) data() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []byte
	for _, chunk := range f.chunks {
		out = append(out, chunk...)
	}
	return out
}

func (f *fakePlayback) state() (writes int, closed, aborted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes, f.closed, f.aborted
}

func testPlaybackSink(t *testing.T, format protocol.AudioFormat, stream playbackStream) *playbackSink {
	t.Helper()
	adapter, err := newReplyAdapter(format)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return startPlaybackSink(ctx, cancel, stream, adapter)
}

func TestPlaybackSinkResamplesReplyAndFlushesTail(t *testing.T) {
	format := protocol.AudioFormat{
		Encoding: protocol.EncodingLinear16, SampleRateHertz: 48000, Channels: 2,
	}
	stream := &fakePlayback{}
	sink := testPlaybackSink(t, format, stream)
	if sink.format.SampleRateHz != 16000 || sink.format.Channels != 1 {
		t.Fatalf("playback format = %+v", sink.format)
	}
	in := stereoSignal(480, 2, 48000)
	adapter, err := newReplyAdapter(format)
	if err != nil {
		t.Fatal(err)
	}
	want := append(adapter.process(in), adapter.flush()...)
	if len(want) != 320 {
		t.Fatalf("expected resampled length %d", len(want))
	}
	if err := sink.Write(in); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sink.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if got := stream.data(); !bytes.Equal(got, want) {
		t.Fatalf("played %d bytes, want %d", len(got), len(want))
	}
	if _, closed, aborted := stream.state(); !closed || aborted {
		t.Fatalf("closed=%t aborted=%t", closed, aborted)
	}
	if got := sink.duration(len(want)); got != 10*time.Millisecond {
		t.Fatalf("paced duration = %v", got)
	}
}

func TestPlaybackSinkPreservesSupportedRates(t *testing.T) {
	for _, tc := range []struct {
		rate   int
		format protocol.AudioFormat
	}{
		{16000, protocol.AudioFormat{Encoding: protocol.EncodingLinear16, SampleRateHertz: 16000, Channels: 1}},
		{24000, protocol.AudioFormat{Encoding: protocol.EncodingLinear16, SampleRateHertz: 24000, Channels: 1}},
	} {
		stream := &fakePlayback{}
		sink := testPlaybackSink(t, tc.format, stream)
		if sink.format.SampleRateHz != uint32(tc.rate) || sink.format.Channels != 1 {
			t.Fatalf("%d Hz playback format = %+v", tc.rate, sink.format)
		}
		first := []byte{1, 2, 3, 4, 5, 6}
		second := []byte{7, 8}
		if err := sink.Write(first); err != nil {
			t.Fatal(err)
		}
		if err := sink.Write(second); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := sink.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		if got := stream.data(); !bytes.Equal(got, append(append([]byte(nil), first...), second...)) {
			t.Fatalf("%d Hz direct output = %v", tc.rate, got)
		}
	}
}

func TestPlaybackSinkAbortDiscardsTailAndRejectsWrites(t *testing.T) {
	format := protocol.AudioFormat{
		Encoding: protocol.EncodingLinear16, SampleRateHertz: 48000, Channels: 2,
	}
	stream := &fakePlayback{wrote: make(chan struct{}, 1)}
	sink := testPlaybackSink(t, format, stream)
	in := stereoSignal(480, 2, 48000)
	if err := sink.Write(in); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stream.wrote:
	case <-time.After(time.Second):
		t.Fatal("playback did not start")
	}
	sink.Abort()
	sink.Abort()
	select {
	case <-sink.done:
	case <-time.After(time.Second):
		t.Fatal("writer did not stop after abort")
	}
	if _, closed, aborted := stream.state(); closed || !aborted {
		t.Fatalf("closed=%t aborted=%t", closed, aborted)
	}
	if got := len(stream.data()); got >= 320 {
		t.Fatalf("aborted playback emitted %d bytes including the flush tail", got)
	}
	if err := sink.Write([]byte{1, 2}); !errors.Is(err, errPlaybackClosed) {
		t.Fatalf("write after abort = %v", err)
	}
}

func TestPlaybackSinkReportsWriteError(t *testing.T) {
	stream := &fakePlayback{writeErr: errors.New("output failed")}
	sink := testPlaybackSink(t, protocol.AudioFormat{
		Encoding: protocol.EncodingLinear16, SampleRateHertz: 16000, Channels: 1,
	}, stream)
	if err := sink.Write([]byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sink.Drain(ctx); err == nil || !errors.Is(err, stream.writeErr) {
		t.Fatalf("drain error = %v", err)
	}
}
