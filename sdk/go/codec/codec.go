package codec

type Resampler interface {
	Process([]byte) []byte
	Flush() []byte
}

type ResamplerFactory func(rate, channels int) (Resampler, error)
