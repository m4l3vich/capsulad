package media

import (
	"encoding/binary"
	"errors"
	"fmt"

	"capsulad/sdk/opus"
)

func decodeOggOpus(data []byte) ([]byte, error) {
	var packet, pcm []byte
	var decoder *opus.Decoder
	var channels, index, preSkip int
	var finalGranule uint64
	var serial uint32
	var seq uint32
	var started, ended bool
	defer func() {
		if decoder != nil {
			decoder.Close()
		}
	}()
	for pos := 0; pos < len(data); {
		if len(data)-pos < 27 || string(data[pos:pos+4]) != "OggS" || data[pos+4] != 0 {
			return nil, errors.New("media: invalid Ogg page")
		}
		p := data[pos:]
		count := int(p[26])
		if len(p) < 27+count {
			return nil, errors.New("media: truncated Ogg page")
		}
		flags := p[5]
		currentSerial := binary.LittleEndian.Uint32(p[14:])
		currentSeq := binary.LittleEndian.Uint32(p[18:])
		if !started {
			if flags&2 == 0 || currentSeq != 0 {
				return nil, errors.New("media: missing Ogg beginning")
			}
			serial = currentSerial
			started = true
		} else if currentSerial != serial || currentSeq != seq || ended {
			return nil, errors.New("media: discontinuous Ogg stream")
		}
		seq = currentSeq + 1
		if (flags&1 != 0) != (len(packet) > 0) {
			return nil, errors.New("media: invalid Ogg continuation")
		}
		off := 27 + count
		for _, l := range p[27:off] {
			n := int(l)
			if off+n > len(p) {
				return nil, errors.New("media: truncated Ogg packet")
			}
			packet = append(packet, p[off:off+n]...)
			off += n
			if len(packet) > 1<<20 {
				return nil, errors.New("media: oversized Ogg packet")
			}
			if n == 255 {
				continue
			}
			switch index {
			case 0:
				if len(packet) < 19 || string(packet[:8]) != "OpusHead" || packet[8] != 1 || packet[18] != 0 {
					return nil, errors.New("media: unsupported Opus header")
				}
				channels = int(packet[9])
				if channels < 1 || channels > 2 {
					return nil, errors.New("media: unsupported Opus channel count")
				}
				preSkip = int(binary.LittleEndian.Uint16(packet[10:]))
				var err error
				decoder, err = opus.NewDecoder(channels)
				if err != nil {
					return nil, err
				}
			case 1:
				if len(packet) < 8 || string(packet[:8]) != "OpusTags" {
					return nil, errors.New("media: missing Opus tags")
				}
			default:
				decoded, err := decoder.Decode(packet)
				if err != nil {
					return nil, err
				}
				if len(pcm)+len(decoded) > 128<<20 {
					return nil, errors.New("media: decoded Opus exceeds limit")
				}
				pcm = append(pcm, decoded...)
			}
			index++
			packet = packet[:0]
		}
		if flags&4 != 0 {
			if len(packet) != 0 {
				return nil, errors.New("media: truncated final packet")
			}
			ended = true
			finalGranule = binary.LittleEndian.Uint64(p[6:])
		}
		pos += off
	}
	if !ended || index < 2 || finalGranule < uint64(preSkip) || finalGranule > uint64(len(pcm)/(channels*2)) {
		return nil, fmt.Errorf("media: invalid Opus duration")
	}
	start := preSkip * channels * 2
	end := int(finalGranule) * channels * 2
	return Resample(DecodeL16(pcm[start:end], channels, false), opus.DecodeSampleRateHz, PlaybackRate), nil
}
