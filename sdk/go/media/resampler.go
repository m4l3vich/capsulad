package media

import (
	"capsulad/sdk/codec"
	"encoding/binary"
	"errors"
	"math"
)

type MonoResampler struct {
	rate, channels            int
	pending                   []byte
	samples                   []int16
	base, next                int64
	inputFrames, outputFrames int64
	table                     *[1024][32]float64
}

func NewMonoResampler(rate, channels int) (*MonoResampler, error) {
	if rate < 7350 || rate > 192000 || channels < 1 || channels > 32 {
		return nil, errors.New("media: invalid capture format")
	}
	ratio := float64(PlaybackRate) / float64(rate)
	return &MonoResampler{rate: rate, channels: channels, table: resampleTable(rate, PlaybackRate, 0.5*math.Min(1, ratio)*0.94)}, nil
}

func (r *MonoResampler) Reset() {
	r.pending = nil
	r.samples = nil
	r.base = 0
	r.next = 0
	r.inputFrames = 0
	r.outputFrames = 0
}

func (r *MonoResampler) Process(pcm []byte) []byte {
	r.pending = append(r.pending, pcm...)
	frameBytes := r.channels * 2
	frames := len(r.pending) / frameBytes
	r.inputFrames += int64(frames)
	for i := range frames {
		var sum int64
		for c := range r.channels {
			sum += int64(int16(binary.LittleEndian.Uint16(r.pending[i*frameBytes+c*2:])))
		}
		r.samples = append(r.samples, int16(sum/int64(r.channels)))
	}
	consumed := frames * frameBytes
	copy(r.pending, r.pending[consumed:])
	r.pending = r.pending[:len(r.pending)-consumed]
	var out []byte
	for {
		center := r.next / int64(PlaybackRate)
		if center+16 >= r.base+int64(len(r.samples)) {
			break
		}
		frac := r.next % int64(PlaybackRate)
		phase := int(frac * 1024 / int64(PlaybackRate))
		var sum, weightSum float64
		for tap, weight := range r.table[phase] {
			idx := center + int64(tap) - 15
			if idx < 0 {
				idx = 0
			}
			sum += float64(r.samples[idx-r.base]) * weight
			weightSum += weight
		}
		value := 0.0
		if weightSum != 0 {
			value = sum / weightSum
		}
		out = binary.LittleEndian.AppendUint16(out, uint16(sampleToInt16(value)))
		r.next += int64(r.rate)
	}
	keep := r.next/int64(PlaybackRate) - 15
	if keep > r.base {
		drop := keep - r.base
		if drop > int64(len(r.samples)) {
			drop = int64(len(r.samples))
		}
		copy(r.samples, r.samples[drop:])
		r.samples = r.samples[:int64(len(r.samples))-drop]
		r.base += drop
	}
	r.outputFrames += int64(len(out) / 2)
	return out
}

func (r *MonoResampler) Flush() []byte {
	if r.inputFrames == 0 || len(r.samples) == 0 {
		r.Reset()
		return nil
	}
	target := (r.inputFrames*PlaybackRate + int64(r.rate)/2) / int64(r.rate)
	remaining := target - r.outputFrames
	sample := r.samples[len(r.samples)-1]
	pad := make([]byte, 17*r.channels*2)
	for i := range 17 * r.channels {
		binary.LittleEndian.PutUint16(pad[i*2:], uint16(sample))
	}
	out := r.Process(pad)
	if remaining < 0 {
		remaining = 0
	}
	if int64(len(out)/2) > remaining {
		out = out[:remaining*2]
	}
	r.Reset()
	return out
}

func codecResampler(rate, channels int) (codec.Resampler, error) {
	return NewMonoResampler(rate, channels)
}
