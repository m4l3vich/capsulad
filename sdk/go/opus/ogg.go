package opus

import (
	"encoding/binary"
	"errors"
	"io"
)

type OggEncoder struct {
	w        io.Writer
	encoder  *Encoder
	pending  []byte
	sequence uint32
	samples  uint64
	err      error
	closed   bool
}

func NewOggEncoder(w io.Writer) (*OggEncoder, error) {
	if w == nil {
		return nil, errors.New("opus: nil writer")
	}
	enc, err := NewEncoder()
	if err != nil {
		return nil, err
	}
	o := &OggEncoder{w: w, encoder: enc}
	head := make([]byte, 19)
	copy(head, "OpusHead")
	head[8] = 1
	head[9] = 1
	binary.LittleEndian.PutUint16(head[10:], uint16(enc.lookahead*3))
	binary.LittleEndian.PutUint32(head[12:], 16000)
	tags := make([]byte, 16)
	copy(tags, "OpusTags")
	binary.LittleEndian.PutUint32(tags[8:], 0)
	binary.LittleEndian.PutUint32(tags[12:], 0)
	if err = o.page(head, 2, 0); err == nil {
		err = o.page(tags, 0, 0)
	}
	if err != nil {
		enc.Close()
		return nil, err
	}
	return o, nil
}

func (o *OggEncoder) page(packet []byte, flags byte, granule uint64) error {
	segments := len(packet)/255 + 1
	if segments > 255 {
		return errors.New("opus: Ogg packet too large")
	}
	p := make([]byte, 27+segments+len(packet))
	copy(p, "OggS")
	p[5] = flags
	binary.LittleEndian.PutUint64(p[6:], granule)
	binary.LittleEndian.PutUint32(p[14:], 0x43415053)
	binary.LittleEndian.PutUint32(p[18:], o.sequence)
	p[26] = byte(segments)
	for i := 0; i < segments-1; i++ {
		p[27+i] = 255
	}
	p[27+segments-1] = byte(len(packet) % 255)
	copy(p[27+segments:], packet)
	var crc uint32
	for _, b := range p {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint32(p[22:], crc)
	n, err := o.w.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err == nil {
		o.sequence++
	}
	return err
}

func (o *OggEncoder) Write(p []byte) (int, error) {
	if o.closed {
		return 0, errors.New("opus: Ogg encoder closed")
	}
	if o.err != nil {
		return 0, o.err
	}
	total := len(p)
	for len(p) > 0 {
		n := FrameSamples*2 - len(o.pending)
		if n > len(p) {
			n = len(p)
		}
		o.pending = append(o.pending, p[:n]...)
		p = p[n:]
		if len(o.pending) == FrameSamples*2 {
			packet, err := o.encoder.Encode(o.pending)
			if err == nil {
				o.samples += FrameSamples
				err = o.page(packet, 0, o.samples*3)
			}
			o.pending = o.pending[:0]
			if err != nil {
				o.err = err
				return total - len(p), err
			}
		}
	}
	return total, nil
}

func (o *OggEncoder) Close() error {
	if o.closed {
		return o.err
	}
	o.closed = true
	defer o.encoder.Close()
	if o.err != nil {
		return o.err
	}
	if len(o.pending)%2 != 0 {
		o.err = errors.New("opus: incomplete PCM sample")
		return o.err
	}
	actual := o.samples + uint64(len(o.pending)/2)
	frame := make([]byte, FrameSamples*2)
	copy(frame, o.pending)
	packet, err := o.encoder.Encode(frame)
	if err == nil && actual*3+uint64(o.encoder.lookahead*3) > (o.samples+FrameSamples)*3 {
		err = o.page(packet, 0, (o.samples+FrameSamples)*3)
		if err == nil {
			clear(frame)
			packet, err = o.encoder.Encode(frame)
		}
	}
	if err == nil {
		err = o.page(packet, 4, actual*3+uint64(o.encoder.lookahead*3))
	}
	o.err = err
	return err
}
