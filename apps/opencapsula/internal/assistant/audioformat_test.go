package assistant

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/sdk/capsulad"
)

func stereoSignal(frames, channels, rate int) []byte {
	pcm := make([]byte, frames*channels*2)
	for i := range frames {
		for channel := range channels {
			value := int16(6000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
			if channel%2 == 1 {
				value = -value
			}
			binary.LittleEndian.PutUint16(pcm[(i*channels+channel)*2:], uint16(value))
		}
	}
	return pcm
}

func TestValidateInputFormatAdaptationRange(t *testing.T) {
	for _, format := range []capsulad.AudioFormat{
		{},
		{SampleFormat: capsulad.SampleFormatUnspecified, SampleRateHz: 48000, Channels: 2},
		{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1},
		{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 7350, Channels: 1},
		{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 192000, Channels: 32},
	} {
		if err := validateInputFormat(format); err != nil {
			t.Errorf("%+v: %v", format, err)
		}
	}
	for _, format := range []capsulad.AudioFormat{
		{SampleFormat: capsulad.SampleFormatPCMF32LE, SampleRateHz: 16000, Channels: 1},
		{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 7349, Channels: 1},
		{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 192001, Channels: 1},
		{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 33},
	} {
		if err := validateInputFormat(format); err == nil {
			t.Errorf("accepted %+v", format)
		}
	}
}

func TestCaptureAdapterPreservesExact16kMono(t *testing.T) {
	adapter := newCaptureAdapter()
	if tail, err := adapter.configure(capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1,
	}); err != nil || len(tail) != 0 {
		t.Fatalf("configure: tail=%d err=%v", len(tail), err)
	}
	in := []byte{1, 2, 3, 4}
	out := adapter.process(in)
	if len(out) != len(in) || &out[0] != &in[0] {
		t.Fatal("16 kHz mono input was not passed through")
	}
	if tail := adapter.flush(); tail != nil {
		t.Fatalf("passthrough flush = %d bytes", len(tail))
	}
}

func TestCaptureAdapterStreamingContinuityAndFlush(t *testing.T) {
	const frames = 4800
	in := stereoSignal(frames, 2, 48000)
	format := capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 48000, Channels: 2,
	}
	one := newCaptureAdapter()
	if _, err := one.configure(format); err != nil {
		t.Fatal(err)
	}
	want := append(one.process(in), one.flush()...)
	if len(want) != frames*16000/48000*2 {
		t.Fatalf("resampled length = %d", len(want))
	}
	chunked := newCaptureAdapter()
	if _, err := chunked.configure(format); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for start := 0; start < len(in); {
		end := start + 137
		if end > len(in) {
			end = len(in)
		}
		got = append(got, chunked.process(in[start:end])...)
		start = end
	}
	got = append(got, chunked.flush()...)
	if !bytes.Equal(got, want) {
		t.Fatal("chunked capture resampling differs from one pass")
	}
}

func TestCaptureAdapterFormatChangeResetAndFlush(t *testing.T) {
	format48 := capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 48000, Channels: 2,
	}
	format16 := capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1,
	}
	adapter := newCaptureAdapter()
	if tail, err := adapter.configure(format48); err != nil || len(tail) != 0 {
		t.Fatalf("initial configure: tail=%d err=%v", len(tail), err)
	}
	in := stereoSignal(480, 2, 48000)
	if tail, err := adapter.configure(format48); err != nil || len(tail) != 0 {
		t.Fatalf("repeat configure reset the stream: tail=%d err=%v", len(tail), err)
	}
	if len(adapter.process(in)) == 0 {
		t.Fatal("resampler produced no audio before format change")
	}
	tail, err := adapter.configure(format16)
	if err != nil || len(tail) == 0 {
		t.Fatalf("format change tail=%d err=%v", len(tail), err)
	}
	direct := []byte{7, 0, 8, 0}
	if out := adapter.process(direct); &out[0] != &direct[0] {
		t.Fatal("switching to 16 kHz mono did not bypass the resampler")
	}
	if tail := adapter.flush(); tail != nil {
		t.Fatalf("direct flush = %d bytes", len(tail))
	}

	gap := newCaptureAdapter()
	if _, err := gap.configure(capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 48000, Channels: 1,
	}); err != nil {
		t.Fatal(err)
	}
	mono := stereoSignal(480, 1, 48000)
	gap.process(mono)
	gap.reset()
	out := append(gap.process(mono), gap.flush()...)
	if len(out) != 480*16000/48000*2 {
		t.Fatalf("reset retained stale tail: %d bytes", len(out))
	}
}

func TestReplyAdapterPreservesSupportedRates(t *testing.T) {
	for _, rate := range []int{16000, 24000} {
		adapter, err := newReplyAdapter(protocol.AudioFormat{
			Encoding: protocol.EncodingLinear16, SampleRateHertz: rate, Channels: 1,
		})
		if err != nil {
			t.Fatalf("%d Hz: %v", rate, err)
		}
		if adapter.resampler != nil {
			t.Fatalf("%d Hz mono was resampled", rate)
		}
		if got := adapter.playbackFormat(); got.SampleRateHz != uint32(rate) || got.Channels != 1 ||
			got.SampleFormat != capsulad.SampleFormatPCM16LE {
			t.Fatalf("%d Hz playback format = %+v", rate, got)
		}
		in := []byte{1, 2, 3, 4}
		if out := adapter.process(in); &out[0] != &in[0] {
			t.Fatalf("%d Hz was not passed through", rate)
		}
		if tail := adapter.flush(); tail != nil {
			t.Fatalf("%d Hz flush = %d bytes", rate, len(tail))
		}
	}
}

func TestReplyAdapterResamplesOtherFormats(t *testing.T) {
	for _, tc := range []struct {
		rate, channels int
	}{
		{8000, 1},
		{48000, 1},
		{16000, 2},
		{48000, 2},
		{22050, 2},
	} {
		format := protocol.AudioFormat{
			Encoding: protocol.EncodingLinear16, SampleRateHertz: tc.rate, Channels: tc.channels,
		}
		adapter, err := newReplyAdapter(format)
		if err != nil {
			t.Fatalf("%d Hz/%d ch: %v", tc.rate, tc.channels, err)
		}
		if adapter.resampler == nil {
			t.Fatalf("%d Hz/%d ch did not use the shared resampler", tc.rate, tc.channels)
		}
		if got := adapter.playbackFormat(); got.SampleRateHz != 16000 || got.Channels != 1 ||
			got.SampleFormat != capsulad.SampleFormatPCM16LE {
			t.Fatalf("%d Hz/%d ch playback format = %+v", tc.rate, tc.channels, got)
		}
		const frames = 1200
		in := stereoSignal(frames, tc.channels, tc.rate)
		wantFrames := (frames*16000 + tc.rate/2) / tc.rate
		one := adapter
		want := append(one.process(in), one.flush()...)
		if len(want) != wantFrames*2 {
			t.Fatalf("%d Hz/%d ch output length = %d, want %d",
				tc.rate, tc.channels, len(want), wantFrames*2)
		}
		chunked, err := newReplyAdapter(format)
		if err != nil {
			t.Fatal(err)
		}
		var got []byte
		for start := 0; start < len(in); {
			end := start + 173
			if end > len(in) {
				end = len(in)
			}
			got = append(got, chunked.process(in[start:end])...)
			start = end
		}
		got = append(got, chunked.flush()...)
		if !bytes.Equal(got, want) {
			t.Fatalf("%d Hz/%d ch chunked output differs from one pass", tc.rate, tc.channels)
		}
	}
}

func TestReplyAdapterRejectsUnsupportedFormats(t *testing.T) {
	for _, format := range []protocol.AudioFormat{
		{Encoding: "OPUS", SampleRateHertz: 16000, Channels: 1},
		{Encoding: protocol.EncodingLinear16, SampleRateHertz: 7349, Channels: 1},
		{Encoding: protocol.EncodingLinear16, SampleRateHertz: 192001, Channels: 1},
		{Encoding: protocol.EncodingLinear16, SampleRateHertz: 16000, Channels: 0},
		{Encoding: protocol.EncodingLinear16, SampleRateHertz: 16000, Channels: 33},
	} {
		if _, err := newReplyAdapter(format); err == nil {
			t.Errorf("accepted %+v", format)
		}
	}
}
