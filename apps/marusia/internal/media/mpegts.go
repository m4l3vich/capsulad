package media

import (
	"errors"
	"io"
)

type tsAACReader struct {
	src              io.Reader
	pmtPID, audioPID int
	section          []byte
	sectionPID       int
	pes              []byte
	pending          []byte
}

func (r *tsAACReader) Read(out []byte) (int, error) {
	for len(r.pending) == 0 {
		var packet [188]byte
		if _, err := io.ReadFull(r.src, packet[:]); err != nil {
			return 0, err
		}
		if packet[0] != 0x47 || packet[1]&0x80 != 0 {
			return 0, errors.New("media: invalid MPEG-TS packet")
		}
		pid := int(packet[1]&31)<<8 | int(packet[2])
		start := packet[1]&0x40 != 0
		mode := (packet[3] >> 4) & 3
		if mode == 0 || mode == 2 {
			continue
		}
		off := 4
		if mode == 3 {
			off += 1 + int(packet[4])
			if off > 188 {
				return 0, errors.New("media: invalid MPEG-TS adaptation")
			}
		}
		if off == 188 {
			continue
		}
		payload := packet[off:]
		if pid == 0 || (r.pmtPID != 0 && pid == r.pmtPID) {
			if start {
				pointer := int(payload[0])
				if pointer+1 > len(payload) {
					return 0, errors.New("media: invalid MPEG-TS section")
				}
				payload = payload[1+pointer:]
				r.section = nil
				r.sectionPID = pid
			}
			if pid != r.sectionPID {
				continue
			}
			r.section = append(r.section, payload...)
			if len(r.section) < 3 {
				continue
			}
			length := 3 + (int(r.section[1]&15)<<8 | int(r.section[2]))
			if length > 4096 {
				return 0, errors.New("media: MPEG-TS section too large")
			}
			if len(r.section) < length {
				continue
			}
			sec := r.section[:length]
			r.section = nil
			if pid == 0 && sec[0] == 0 && len(sec) >= 12 {
				for i := 8; i+4 <= len(sec)-4; i += 4 {
					if sec[i] != 0 || sec[i+1] != 0 {
						r.pmtPID = int(sec[i+2]&31)<<8 | int(sec[i+3])
						break
					}
				}
			} else if pid == r.pmtPID && sec[0] == 2 && len(sec) >= 16 {
				i := 12 + (int(sec[10]&15)<<8 | int(sec[11]))
				for i+5 <= len(sec)-4 {
					typ := sec[i]
					elementary := int(sec[i+1]&31)<<8 | int(sec[i+2])
					extra := int(sec[i+3]&15)<<8 | int(sec[i+4])
					if typ == 0x0f {
						r.audioPID = elementary
						break
					}
					i += 5 + extra
				}
			}
			continue
		}
		if r.audioPID == 0 || pid != r.audioPID {
			continue
		}
		if start {
			r.pes = r.pes[:0]
		}
		if len(r.pes) > 0 || start {
			r.pes = append(r.pes, payload...)
			if len(r.pes) < 9 {
				continue
			}
			if r.pes[0] != 0 || r.pes[1] != 0 || r.pes[2] != 1 {
				return 0, errors.New("media: invalid AAC PES")
			}
			header := 9 + int(r.pes[8])
			if len(r.pes) < header {
				continue
			}
			r.pending = append(r.pending, r.pes[header:]...)
			r.pes = nil
		} else {
			r.pending = append(r.pending, payload...)
		}
	}
	n := copy(out, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
