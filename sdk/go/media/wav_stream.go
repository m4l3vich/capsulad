package media

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

func parseWAVFormat(chunk []byte) (WAVFormat, uint16, int, error) {
	if len(chunk) < 16 {
		return WAVFormat{}, 0, 0, fmt.Errorf("%w: short fmt chunk", ErrNotWAV)
	}
	tag := binary.LittleEndian.Uint16(chunk)
	channels := int(binary.LittleEndian.Uint16(chunk[2:]))
	rate := int(binary.LittleEndian.Uint32(chunk[4:]))
	bits := int(binary.LittleEndian.Uint16(chunk[14:]))
	if tag == 0xfffe {
		if len(chunk) < 40 || binary.LittleEndian.Uint16(chunk[16:18]) < 22 || string(chunk[26:40]) != "\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71" {
			return WAVFormat{}, 0, 0, fmt.Errorf("%w: invalid extensible format", ErrNotWAV)
		}
		tag = binary.LittleEndian.Uint16(chunk[24:26])
		valid := int(binary.LittleEndian.Uint16(chunk[18:20]))
		if valid > bits || (tag == 3 && valid != 0 && valid != bits) {
			return WAVFormat{}, 0, 0, fmt.Errorf("%w: unsupported valid sample bits", ErrNotWAV)
		}
	}
	if (tag != 1 || (bits != 8 && bits != 16 && bits != 24 && bits != 32)) && (tag != 3 || (bits != 32 && bits != 64)) {
		return WAVFormat{}, 0, 0, fmt.Errorf("%w: unsupported format %d/%d", ErrNotWAV, tag, bits)
	}
	if channels < 1 || channels > 32 {
		return WAVFormat{}, 0, 0, fmt.Errorf("%w: unsupported channel count %d", ErrNotWAV, channels)
	}
	if int(binary.LittleEndian.Uint16(chunk[12:14])) != channels*(bits/8) {
		return WAVFormat{}, 0, 0, fmt.Errorf("%w: invalid block alignment", ErrNotWAV)
	}
	if rate < 8000 || rate > 192000 {
		return WAVFormat{}, 0, 0, fmt.Errorf("%w: %d Hz is outside the supported range", ErrNotWAV, rate)
	}
	return WAVFormat{SampleRate: rate, Channels: channels}, tag, bits, nil
}

func streamWAV(src io.Reader, emit func([]byte) error) error {
	var header [12]byte
	if _, err := io.ReadFull(src, header[:]); err != nil {
		return err
	}
	rf64 := string(header[:4]) == "RF64"
	if (!rf64 && string(header[:4]) != "RIFF") || string(header[8:]) != "WAVE" {
		return fmt.Errorf("%w: missing RIFF/WAVE header", ErrNotWAV)
	}
	var format WAVFormat
	var tag uint16
	var bits int
	var dataSize uint64
	haveDS64, haveFmt := false, false
	for {
		var ch [8]byte
		if _, err := io.ReadFull(src, ch[:]); err != nil {
			return err
		}
		id := string(ch[:4])
		size := uint64(binary.LittleEndian.Uint32(ch[4:]))
		if id == "data" && size == 0xffffffff && rf64 {
			if !haveDS64 {
				return fmt.Errorf("%w: missing ds64", ErrNotWAV)
			}
			size = dataSize
		}
		if size > math.MaxInt64 {
			return fmt.Errorf("%w: chunk too large", ErrNotWAV)
		}
		switch id {
		case "fmt ":
			if size < 16 || size > 65536 {
				return fmt.Errorf("%w: invalid fmt chunk size", ErrNotWAV)
			}
			chunk := make([]byte, int(size))
			if _, err := io.ReadFull(src, chunk); err != nil {
				return err
			}
			var err error
			format, tag, bits, err = parseWAVFormat(chunk)
			if err != nil {
				return err
			}
			haveFmt = true
		case "ds64":
			if size < 28 || size > 65536 {
				return fmt.Errorf("%w: invalid ds64 chunk", ErrNotWAV)
			}
			chunk := make([]byte, int(size))
			if _, err := io.ReadFull(src, chunk); err != nil {
				return err
			}
			dataSize = binary.LittleEndian.Uint64(chunk[8:16])
			haveDS64 = true
		case "data":
			if !haveFmt {
				return fmt.Errorf("%w: data chunk precedes fmt", ErrNotWAV)
			}
			frameBytes := format.Channels * (bits / 8)
			if size%uint64(frameBytes) != 0 {
				return fmt.Errorf("%w: incomplete sample frame", ErrNotWAV)
			}
			r, err := NewMonoResampler(format.SampleRate, 1)
			if err != nil {
				return err
			}
			block := 8192 / frameBytes * frameBytes
			if block == 0 {
				block = frameBytes
			}
			buf := make([]byte, block)
			for size > 0 {
				n := len(buf)
				if uint64(n) > size {
					n = int(size)
				}
				if _, err = io.ReadFull(src, buf[:n]); err != nil {
					return err
				}
				pcm, err := convertWAVPCM(buf[:n], format.Channels, tag, bits)
				if err != nil {
					return err
				}
				out := r.Process(pcm)
				if len(out) > 0 {
					if err = emit(out); err != nil {
						return err
					}
				}
				size -= uint64(n)
			}
			if out := r.Flush(); len(out) > 0 {
				return emit(out)
			}
			return nil
		default:
			if _, err := io.CopyN(io.Discard, src, int64(size)); err != nil {
				return err
			}
		}
		if size&1 != 0 {
			var pad [1]byte
			if _, err := io.ReadFull(src, pad[:]); err != nil {
				return err
			}
		}
	}
}
