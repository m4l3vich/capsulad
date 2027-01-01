package codec

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"sync"
	"testing"
)

type passthrough struct{}

func (passthrough) Process(p []byte) []byte { return p }
func (passthrough) Flush() []byte           { return nil }

func TestDecoderInputs(t *testing.T) {
	if _, err := readADTS(bytes.NewReader([]byte{0xff, 0xf1, 0x50, 0x80, 1, 0, 0}), make([]byte, 8)); err != io.ErrUnexpectedEOF {
		t.Fatalf("missing ADTS payload: %v", err)
	}
	factory := func(int, int) (Resampler, error) { return passthrough{}, nil }
	emit := func([]byte) error { return nil }
	for name, fn := range map[string]func() error{
		"aac arguments":           func() error { return DecodeAAC(nil, factory, emit) },
		"flac arguments":          func() error { return StreamFLAC(bytes.NewReader(nil), 0, factory, emit) },
		"buffered flac arguments": func() error { _, err := DecodeFLAC(nil, nil); return err },
		"malformed aac":           func() error { return DecodeAAC(bytes.NewReader([]byte("invalid")), factory, emit) },
		"malformed flac":          func() error { return StreamFLAC(bytes.NewReader([]byte("invalid")), 1024, factory, emit) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := fn(); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func TestAACDecodesFirmwareFixture(t *testing.T) {
	// AAC-LC speech frame shared with the media adapter tests.
	const adts = `//FgQBif/NwATGF2YzYzLjEuMTAxAAJEoVpg6RVK7r7PrTiiZKkuVKQkg0dmHMWYbaxXEsV0lo3SXFuYti6O3DFoxmKeZ6pnKWcVKaeE4h/D1HC237/U0Bf3B3Wtys3Ktarc7ra67a21TOmzprU1qa0y0yUyUyUSUS0SUDAwMDAwMDAwMDAwMDAwMiBgYGBgYGBgZEbNmzYMiRSyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy8P/xYEAVH/wBBJbaEWFxC4sv2Hj/+p/5/XWtTWq+3/9j/2/lxduJ/4//D8ezg1IEvG5K555555LXJNJ/Sl1aPKdYu3nb6aoFoqlwYIZKU70873yne5p3vkqfzTzc08Lz3N8p9gbY9PzPjIfXPgJG92dxh2eUnNn4PWl5/w/el5+D4Jnn/D+aXP3v3on3vghcn8P5v3v3oB/D+b9796AB/D+b97979797wP/xYEABn/wBGIG0cA==`
	raw, err := base64.StdEncoding.DecodeString(adts)
	if err != nil {
		t.Fatal(err)
	}
	var pcm []byte
	err = DecodeAAC(bytes.NewReader(raw), func(rate, channels int) (Resampler, error) {
		if rate != 16000 || channels != 1 {
			t.Fatalf("fixture format = %d Hz / %d channels", rate, channels)
		}
		return passthrough{}, nil
	}, func(data []byte) error {
		pcm = append(pcm, data...)
		return nil
	})
	if errors.Is(err, ErrAACUnavailable) {
		t.Skip(err)
	}
	if err != nil || len(pcm) == 0 || len(pcm)%2 != 0 {
		t.Fatalf("decoded %d bytes: %v", len(pcm), err)
	}
}

func TestConcurrentAvailability(t *testing.T) {
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			FLACStreamingAvailable()
		}()
	}
	wg.Wait()
}

func TestFLACReaderError(t *testing.T) {
	want := errors.New("reader failed")
	factory := func(int, int) (Resampler, error) { return passthrough{}, nil }
	err := StreamFLAC(errorReader{want}, 1024, factory, func([]byte) error { return nil })
	if !errors.Is(err, want) && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
}
