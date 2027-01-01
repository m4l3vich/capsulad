package codec

import (
	"errors"
	"io"
)

// readADTS reads header and payload without allocating the complete packet.
func readADTS(input io.Reader, packet []byte) ([]byte, error) {
	header := packet[:7]
	_, err := io.ReadFull(input, header)
	if err != nil {
		return nil, err // io.ErrUnexpectedEOF if a partial header was read
	}
	if header[0] != 0xff || header[1]&0xf6 != 0xf0 {
		return nil, errors.New("media: invalid ADTS header")
	}
	size := int(header[3]&3)<<11 | int(header[4])<<3 | int(header[5]>>5)
	if size <= 7 || size > len(packet) {
		return nil, errors.New("media: invalid ADTS frame length")
	}
	packet = packet[:size]
	_, err = io.ReadFull(input, packet[7:])
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return packet, err
}
