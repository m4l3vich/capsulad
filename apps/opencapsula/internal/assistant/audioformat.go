package assistant

import (
	"fmt"

	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/media"
)

const (
	minAdaptRate     = 7350
	maxAdaptRate     = 192000
	maxAdaptChannels = 32
	directOutputRate = 24000
)

func normalizedInputFormat(format capsulad.AudioFormat) capsulad.AudioFormat {
	if format.SampleFormat == capsulad.SampleFormatUnspecified {
		format.SampleFormat = capsulad.SampleFormatPCM16LE
	}
	if format.SampleRateHz == 0 {
		format.SampleRateHz = inputRate
	}
	if format.Channels == 0 {
		format.Channels = inputChannels
	}
	return format
}

func validateInputFormat(format capsulad.AudioFormat) error {
	if format.SampleFormat != capsulad.SampleFormatUnspecified &&
		format.SampleFormat != capsulad.SampleFormatPCM16LE {
		return fmt.Errorf("microphone format %s is not PCM16; OpenCapsule sends LINEAR16", format.SampleFormat)
	}
	if format.SampleRateHz != 0 && (format.SampleRateHz < minAdaptRate || format.SampleRateHz > maxAdaptRate) {
		return fmt.Errorf("microphone format rate %d Hz is outside the supported %d..%d Hz range",
			format.SampleRateHz, minAdaptRate, maxAdaptRate)
	}
	if format.Channels > maxAdaptChannels {
		return fmt.Errorf("microphone format has %d channels; at most %d are supported",
			format.Channels, maxAdaptChannels)
	}
	return nil
}

// captureAdapter converts announced microphone PCM formats to the 16 kHz mono
// PCM16 stream OpenCapsule expects. A 16 kHz mono source is passed through
// untouched; other rates or channel layouts preserve continuity across chunks
// through the shared streaming resampler.
type captureAdapter struct {
	format     capsulad.AudioFormat
	configured bool
	resampler  *media.MonoResampler
}

func newCaptureAdapter() *captureAdapter {
	return &captureAdapter{format: normalizedInputFormat(capsulad.AudioFormat{})}
}

// configure applies a chunk format announcement. It returns the resampler tail
// of a previous format when the layout changed.
func (a *captureAdapter) configure(format capsulad.AudioFormat) ([]byte, error) {
	if err := validateInputFormat(format); err != nil {
		return nil, err
	}
	next := normalizedInputFormat(format)
	if a.configured &&
		next.SampleFormat == a.format.SampleFormat &&
		next.SampleRateHz == a.format.SampleRateHz &&
		next.Channels == a.format.Channels {
		return nil, nil
	}
	var tail []byte
	if a.resampler != nil {
		tail = a.resampler.Flush()
	}
	a.format = next
	a.configured = true
	a.resampler = nil
	if int(next.SampleRateHz) != inputRate || int(next.Channels) != inputChannels {
		resampler, err := media.NewMonoResampler(int(next.SampleRateHz), int(next.Channels))
		if err != nil {
			return tail, fmt.Errorf("microphone format %d Hz/%d ch: %w",
				next.SampleRateHz, next.Channels, err)
		}
		a.resampler = resampler
	}
	return tail, nil
}

func (a *captureAdapter) process(pcm []byte) []byte {
	if a.resampler == nil || len(pcm) == 0 {
		return pcm
	}
	return a.resampler.Process(pcm)
}

// reset discards buffered samples across a capture gap.
func (a *captureAdapter) reset() {
	if a.resampler != nil {
		a.resampler.Reset()
	}
}

// flush drains the lookahead tail at the end of a capture.
func (a *captureAdapter) flush() []byte {
	if a.resampler == nil {
		return nil
	}
	return a.resampler.Flush()
}

// replyAdapter converts a server reply format to the layout sent to framework
// playback. The already supported 16 kHz and 24 kHz mono replies keep their
// exact rate; other valid formats are adapted to 16 kHz mono.
type replyAdapter struct {
	format    capsulad.AudioFormat
	resampler *media.MonoResampler
}

func newReplyAdapter(format protocol.AudioFormat) (*replyAdapter, error) {
	if err := format.Validate(); err != nil {
		return nil, err
	}
	adapter := &replyAdapter{}
	if format.Channels == 1 && (format.SampleRateHertz == inputRate || format.SampleRateHertz == directOutputRate) {
		adapter.format = capsulad.AudioFormat{
			SampleFormat: capsulad.SampleFormatPCM16LE,
			SampleRateHz: uint32(format.SampleRateHertz),
			Channels:     1,
		}
		return adapter, nil
	}
	resampler, err := media.NewMonoResampler(format.SampleRateHertz, format.Channels)
	if err != nil {
		return nil, fmt.Errorf("reply format %d Hz/%d ch: %w",
			format.SampleRateHertz, format.Channels, err)
	}
	adapter.format = capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE,
		SampleRateHz: inputRate,
		Channels:     inputChannels,
	}
	adapter.resampler = resampler
	return adapter, nil
}

func (a *replyAdapter) playbackFormat() capsulad.AudioFormat {
	return a.format
}

func (a *replyAdapter) process(pcm []byte) []byte {
	if a.resampler == nil || len(pcm) == 0 {
		return pcm
	}
	return a.resampler.Process(pcm)
}

func (a *replyAdapter) flush() []byte {
	if a.resampler == nil {
		return nil
	}
	return a.resampler.Flush()
}
