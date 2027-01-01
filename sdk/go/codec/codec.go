package codec

import (
	"errors"
	"fmt"
)

// ErrUnsupportedFormat identifies an input or format the decoder cannot play.
var ErrUnsupportedFormat = errors.New("codec: unsupported format")

func unsupported(detail string) error { return fmt.Errorf("%w: %s", ErrUnsupportedFormat, detail) }

type Resampler interface {
	Process([]byte) []byte
	Flush() []byte
}

type ResamplerFactory func(rate, channels int) (Resampler, error)
