package media

import (
	"encoding/binary"
	"errors"
	"io"

	"capsulad/sdk/opus"
)

func streamOggOpus(src io.Reader, emit func([]byte) error) error {
	var decoder *opus.Decoder
	defer func() {
		if decoder != nil {
			decoder.Close()
		}
	}()
	var resampler *MonoResampler
	var packet, held []byte
	var heldStart, decoded int64
	var preSkip int64
	var channels, index int
	var serial, sequence uint32
	started := false
	flushHeld := func(end int64) error {
		if len(held) == 0 {
			return nil
		}
		start := heldStart
		if start < preSkip {
			start = preSkip
		}
		stop := heldStart + int64(len(held)/(channels*2))
		if end >= 0 && stop > end {
			stop = end
		}
		if stop > start {
			out := resampler.Process(held[(start-heldStart)*int64(channels*2) : (stop-heldStart)*int64(channels*2)])
			if len(out) > 0 {
				if err := emit(out); err != nil {
					return err
				}
			}
		}
		held = held[:0]
		return nil
	}
	for {
		var header [27]byte
		if _, err := io.ReadFull(src, header[:]); err != nil {
			if err == io.EOF {
				return errors.New("media: missing Ogg end page")
			}
			return err
		}
		if string(header[:4]) != "OggS" || header[4] != 0 {
			return errors.New("media: invalid Ogg page")
		}
		flags := header[5]
		currentSerial := binary.LittleEndian.Uint32(header[14:])
		currentSeq := binary.LittleEndian.Uint32(header[18:])
		if !started {
			if flags&2 == 0 || currentSeq != 0 {
				return errors.New("media: missing Ogg beginning")
			}
			serial = currentSerial
			started = true
		} else if currentSerial != serial || currentSeq != sequence {
			return errors.New("media: discontinuous Ogg stream")
		}
		sequence = currentSeq + 1
		if (flags&1 != 0) != (len(packet) > 0) {
			return errors.New("media: invalid Ogg continuation")
		}
		laces := make([]byte, int(header[26]))
		if _, err := io.ReadFull(src, laces); err != nil {
			return err
		}
		for _, l := range laces {
			part := make([]byte, int(l))
			if _, err := io.ReadFull(src, part); err != nil {
				return err
			}
			packet = append(packet, part...)
			if len(packet) > 1<<20 {
				return errors.New("media: oversized Ogg packet")
			}
			if l == 255 {
				continue
			}
			switch index {
			case 0:
				if len(packet) < 19 || string(packet[:8]) != "OpusHead" || packet[8] != 1 || packet[18] != 0 {
					return errors.New("media: unsupported Opus header")
				}
				channels = int(packet[9])
				if channels < 1 || channels > 2 {
					return errors.New("media: unsupported Opus channels")
				}
				preSkip = int64(binary.LittleEndian.Uint16(packet[10:]))
				var err error
				decoder, err = opus.NewDecoder(channels)
				if err != nil {
					return err
				}
				resampler, err = NewMonoResampler(opus.DecodeSampleRateHz, channels)
				if err != nil {
					return err
				}
			case 1:
				if len(packet) < 8 || string(packet[:8]) != "OpusTags" {
					return errors.New("media: missing Opus tags")
				}
			default:
				if err := flushHeld(-1); err != nil {
					return err
				}
				pcm, err := decoder.Decode(packet)
				if err != nil {
					return err
				}
				held = append(held[:0], pcm...)
				heldStart = decoded
				decoded += int64(len(pcm) / (channels * 2))
			}
			index++
			packet = packet[:0]
		}
		if flags&4 != 0 {
			granule := binary.LittleEndian.Uint64(header[6:])
			if len(packet) != 0 || index < 2 || granule > uint64(decoded) || granule < uint64(preSkip) || int64(granule) < heldStart {
				return errors.New("media: invalid Ogg end page")
			}
			if err := flushHeld(int64(granule)); err != nil {
				return err
			}
			if resampler != nil {
				out := resampler.Flush()
				if len(out) > 0 {
					return emit(out)
				}
			}
			return nil
		}
	}
}
