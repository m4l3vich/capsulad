package media

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/bits"

	"capsulad/sdk/opus"
)

const (
	webmMaxHeaderBytes    = 4096
	webmMaxMetadataBytes  = 1 << 20
	webmMaxBlockBytes     = 1 << 20
	webmMaxBlockPCMBytes  = 8 << 20
	webmMaxPaddingNanos   = int64(10 * 1e9)
	webmMaxFramesPerBlock = 256
)

// EBML element identifiers (including their VINT marker bits) and Matroska
// TrackType values used by the WebM/Matroska Opus demuxer.
const (
	emlHeaderID           = 0x1A45DFA3
	emlDocTypeID          = 0x4282
	emlSegmentID          = 0x18538067
	emlSeekHeadID         = 0x114D9B74
	emlInfoID             = 0x1549A966
	emlTracksID           = 0x1654AE6B
	emlTrackEntryID       = 0xAE
	emlTrackNumberID      = 0xD7
	emlTrackTypeID        = 0x83
	emlCodecIDID          = 0x86
	emlCodecPrivateID     = 0x63A2
	emlCodecDelayID       = 0x56AA
	emlAudioID            = 0xE1
	emlChannelsID         = 0x9F
	emlContentEncodingsID = 0x6D80
	emlContentEncodingID  = 0x5035
	emlClusterID          = 0x1F43B675
	emlTimecodeID         = 0xE7
	emlSimpleBlockID      = 0xA3
	emlBlockGroupID       = 0xA0
	emlBlockID            = 0xA1
	emlDiscardPaddingID   = 0x75A2
	emlCuesID             = 0x1C53BB6B
	emlTagsID             = 0x1254C367
	emlAttachmentsID      = 0x1941A469
	emlChaptersID         = 0x1043A770
	emlVoidID             = 0xEC
	emlCRC32ID            = 0xBF

	emlTrackTypeAudio = 2
)

type webmTrack struct {
	number     uint64
	trackType  uint64
	codec      string
	codecData  []byte
	channels   int
	codecDelay uint64
	encoded    bool
}

func isSegmentElement(id uint64) bool {
	switch id {
	case emlSegmentID, emlSeekHeadID, emlInfoID, emlTracksID, emlClusterID,
		emlCuesID, emlTagsID, emlAttachmentsID, emlChaptersID:
		return true
	}
	return false
}

type emitFailure struct{ err error }

func (e *emitFailure) Error() string { return e.err.Error() }
func (e *emitFailure) Unwrap() error { return e.err }

func normalizeContainerError(err error) error {
	if err == nil {
		return nil
	}
	var emitErr *emitFailure
	if errors.As(err, &emitErr) {
		return emitErr.err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnsupportedFormat) {
		return err
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return unsupportedf("truncated WebM/Matroska container")
	}
	return err
}

type ebmlStream struct {
	ctx     context.Context
	r       *bufio.Reader
	scratch []byte
}

func (s *ebmlStream) check() error {
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	default:
		return nil
	}
}

func (s *ebmlStream) readByte() (byte, error) {
	if err := s.check(); err != nil {
		return 0, err
	}
	return s.r.ReadByte()
}

func (s *ebmlStream) readFull(p []byte) error {
	for len(p) > 0 {
		if err := s.check(); err != nil {
			return err
		}
		n, err := s.r.Read(p)
		p = p[n:]
		if err != nil {
			if err == io.EOF {
				if len(p) == 0 {
					return nil
				}
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

func (s *ebmlStream) readID() (uint64, int, error) {
	first, err := s.readByte()
	if err != nil {
		return 0, 0, err
	}
	if first == 0 {
		return 0, 0, unsupportedf("invalid EBML element id")
	}
	n := bits.LeadingZeros8(first) + 1
	if n > 4 {
		return 0, 0, unsupportedf("invalid EBML element id")
	}
	id := uint64(first)
	for i := 1; i < n; i++ {
		b, err := s.readByte()
		if err != nil {
			if err == io.EOF {
				return 0, 0, io.ErrUnexpectedEOF
			}
			return 0, 0, err
		}
		id = id<<8 | uint64(b)
	}
	return id, n, nil
}

func (s *ebmlStream) readSize() (uint64, bool, int, error) {
	first, err := s.readByte()
	if err != nil {
		if err == io.EOF {
			return 0, false, 0, io.ErrUnexpectedEOF
		}
		return 0, false, 0, err
	}
	if first == 0 {
		return 0, false, 0, unsupportedf("invalid EBML element size")
	}
	n := bits.LeadingZeros8(first) + 1
	if n > 8 {
		return 0, false, 0, unsupportedf("invalid EBML element size")
	}
	value := uint64(first & (byte(0xFF) >> n))
	unknown := first&(byte(0xFF)>>n) == byte(0xFF)>>n
	for i := 1; i < n; i++ {
		b, err := s.readByte()
		if err != nil {
			if err == io.EOF {
				return 0, false, 0, io.ErrUnexpectedEOF
			}
			return 0, false, 0, err
		}
		value = value<<8 | uint64(b)
		unknown = unknown && b == 0xFF
	}
	return value, unknown, n, nil
}

func (s *ebmlStream) readElementHeader() (id, size uint64, unknown bool, headerLen int, err error) {
	id, idLen, err := s.readID()
	if err != nil {
		return 0, 0, false, 0, err
	}
	size, unknown, sizeLen, err := s.readSize()
	if err != nil {
		return 0, 0, false, 0, err
	}
	return id, size, unknown, idLen + sizeLen, nil
}

func (s *ebmlStream) readBytes(size uint64, limit int) ([]byte, error) {
	if size > uint64(limit) {
		return nil, unsupportedf("WebM element exceeds %d bytes", limit)
	}
	buf := make([]byte, int(size))
	if err := s.readFull(buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *ebmlStream) skip(size uint64) error {
	if s.scratch == nil {
		s.scratch = make([]byte, 32<<10)
	}
	left := size
	for left > 0 {
		if err := s.check(); err != nil {
			return err
		}
		n := uint64(len(s.scratch))
		if left < n {
			n = left
		}
		if err := s.readFull(s.scratch[:n]); err != nil {
			return err
		}
		left -= n
	}
	return nil
}

func sliceVintID(data []byte, off *int) (uint64, bool) {
	if *off >= len(data) {
		return 0, false
	}
	first := data[*off]
	if first == 0 {
		return 0, false
	}
	n := bits.LeadingZeros8(first) + 1
	if n > 4 || *off+n > len(data) {
		return 0, false
	}
	id := uint64(first)
	for i := 1; i < n; i++ {
		id = id<<8 | uint64(data[*off+i])
	}
	*off += n
	return id, true
}

func sliceVintSize(data []byte, off *int) (uint64, bool) {
	if *off >= len(data) {
		return 0, false
	}
	first := data[*off]
	if first == 0 {
		return 0, false
	}
	n := bits.LeadingZeros8(first) + 1
	if n > 8 || *off+n > len(data) {
		return 0, false
	}
	mask := byte(0xFF) >> n
	value := uint64(first & mask)
	unknown := first&mask == mask
	for i := 1; i < n; i++ {
		b := data[*off+i]
		value = value<<8 | uint64(b)
		unknown = unknown && b == 0xFF
	}
	*off += n
	if unknown {
		return 0, false
	}
	return value, true
}

// sliceVintUint decodes a datavalue VINT (marker bit removed), such as a
// Matroska block track number.
func sliceVintUint(data []byte, off *int) (uint64, bool) {
	if *off >= len(data) {
		return 0, false
	}
	first := data[*off]
	if first == 0 {
		return 0, false
	}
	n := bits.LeadingZeros8(first) + 1
	if n > 8 || *off+n > len(data) {
		return 0, false
	}
	mask := byte(0xFF) >> n
	value := uint64(first & mask)
	unknown := first&mask == mask
	for i := 1; i < n; i++ {
		b := data[*off+i]
		value = value<<8 | uint64(b)
		unknown = unknown && b == 0xFF
	}
	*off += n
	if unknown {
		return 0, false
	}
	return value, true
}

// sliceVintSigned decodes a signed EBML VINT datavalue, as used for size
// deltas in EBML lacing.
func sliceVintSigned(data []byte, off *int) (int64, bool) {
	if *off >= len(data) {
		return 0, false
	}
	first := data[*off]
	if first == 0 {
		return 0, false
	}
	n := bits.LeadingZeros8(first) + 1
	if n > 8 || *off+n > len(data) {
		return 0, false
	}
	mask := byte(0xFF) >> n
	value := uint64(first & mask)
	unknown := first&mask == mask
	for i := 1; i < n; i++ {
		b := data[*off+i]
		value = value<<8 | uint64(b)
		unknown = unknown && b == 0xFF
	}
	*off += n
	if unknown {
		return 0, false
	}
	bias := int64(1)<<(7*n-1) - 1
	return int64(value) - bias, true
}

func sliceElement(data []byte, off *int) (id uint64, content []byte, ok bool) {
	id, ok = sliceVintID(data, off)
	if !ok {
		return 0, nil, false
	}
	size, ok := sliceVintSize(data, off)
	if !ok || size > uint64(len(data)-*off) {
		return 0, nil, false
	}
	content = data[*off : *off+int(size)]
	*off += int(size)
	return id, content, true
}

func parseWebMDocType(data []byte) error {
	off := 0
	for off < len(data) {
		id, content, ok := sliceElement(data, &off)
		if !ok {
			return unsupportedf("invalid EBML header")
		}
		if id == emlDocTypeID {
			if len(content) == 0 || len(content) > 32 {
				return unsupportedf("invalid EBML document type")
			}
			docType := string(content)
			if docType != "webm" && docType != "matroska" {
				return unsupportedf("unsupported EBML document type %q", docType)
			}
			return nil
		}
	}
	return unsupportedf("missing EBML document type")
}

func decodeEBMLUint(field []byte, out *uint64) bool {
	if len(field) < 1 || len(field) > 8 {
		return false
	}
	var v uint64
	for _, b := range field {
		v = v<<8 | uint64(b)
	}
	*out = v
	return true
}

func parseWebMTracks(data []byte) ([]webmTrack, error) {
	var tracks []webmTrack
	off := 0
	for off < len(data) {
		id, content, ok := sliceElement(data, &off)
		if !ok {
			return nil, unsupportedf("invalid WebM tracks element")
		}
		if id != emlTrackEntryID {
			continue
		}
		if len(tracks) >= 64 {
			return nil, unsupportedf("too many WebM tracks")
		}
		var track webmTrack
		inner := 0
		for inner < len(content) {
			fieldID, field, ok := sliceElement(content, &inner)
			if !ok {
				return nil, unsupportedf("invalid WebM track entry")
			}
			switch fieldID {
			case emlTrackNumberID:
				if !decodeEBMLUint(field, &track.number) {
					return nil, unsupportedf("invalid WebM track number")
				}
			case emlTrackTypeID:
				if !decodeEBMLUint(field, &track.trackType) {
					return nil, unsupportedf("invalid WebM track type")
				}
			case emlCodecIDID:
				track.codec = string(field)
			case emlCodecPrivateID:
				if len(field) > webmMaxMetadataBytes {
					return nil, unsupportedf("WebM codec private data exceeds limit")
				}
				track.codecData = append([]byte(nil), field...)
			case emlCodecDelayID:
				if !decodeEBMLUint(field, &track.codecDelay) {
					return nil, unsupportedf("invalid WebM codec delay")
				}
			case emlContentEncodingsID:
				// Any content encoding on an audio track (encryption or header
				// stripping) is outside what this demuxer decodes.
				track.encoded = true
			case emlAudioID:
				innerA := 0
				for innerA < len(field) {
					aid, av, ok := sliceElement(field, &innerA)
					if !ok {
						return nil, unsupportedf("invalid WebM audio settings")
					}
					if aid == emlChannelsID {
						var channels uint64
						if !decodeEBMLUint(av, &channels) || channels == 0 || channels > 255 {
							return nil, unsupportedf("invalid WebM channel count")
						}
						track.channels = int(channels)
					}
				}
			}
		}
		if track.number == 0 {
			return nil, unsupportedf("missing WebM track number")
		}
		tracks = append(tracks, track)
	}
	return tracks, nil
}

func parseOpusHead(data []byte) (channels int, preSkip int64, err error) {
	if len(data) < 19 || string(data[:8]) != "OpusHead" || data[8] != 1 || data[18] != 0 {
		return 0, 0, unsupportedf("unsupported Opus header")
	}
	channels = int(data[9])
	if channels < 1 || channels > 2 {
		return 0, 0, unsupportedf("unsupported Opus channels")
	}
	preSkip = int64(binary.LittleEndian.Uint16(data[10:]))
	return channels, preSkip, nil
}

func selectWebMOpusTrack(tracks []webmTrack) (webmTrack, error) {
	for _, track := range tracks {
		if track.trackType != emlTrackTypeAudio {
			continue
		}
		if track.encoded {
			return webmTrack{}, unsupportedf("encrypted WebM/Matroska audio is unsupported")
		}
		if track.codec != "A_OPUS" {
			return webmTrack{}, unsupportedf("WebM/Matroska audio codec %q is unsupported", track.codec)
		}
		return track, nil
	}
	return webmTrack{}, unsupportedf("WebM/Matroska has no audio track")
}

type webmDecoderState struct {
	ctx         context.Context
	emit        func([]byte) error
	decoder     *opus.Decoder
	resampler   *MonoResampler
	channels    int
	preSkip     int64
	trackNumber uint64
	packets     int
}

func (d *webmDecoderState) close() {
	if d.decoder != nil {
		d.decoder.Close()
		d.decoder = nil
	}
}

func (d *webmDecoderState) send(pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	if out := d.resampler.Process(pcm); len(out) > 0 {
		if err := d.ctx.Err(); err != nil {
			return err
		}
		if err := d.emit(out); err != nil {
			return &emitFailure{err: err}
		}
	}
	return nil
}

func (d *webmDecoderState) processBlock(content []byte, discardNanos int64) error {
	if err := d.ctx.Err(); err != nil {
		return err
	}
	track, payload, lacing, err := parseWebMBlock(content)
	if err != nil {
		return err
	}
	if track != d.trackNumber {
		return nil
	}
	if discardNanos < 0 || discardNanos > webmMaxPaddingNanos {
		return unsupportedf("invalid WebM discard padding")
	}
	packets, err := splitWebMBlockFrames(payload, lacing)
	if err != nil {
		return err
	}
	var pcm []byte
	for _, packet := range packets {
		if len(packet) == 0 {
			return unsupportedf("empty WebM Opus packet")
		}
		decoded, err := d.decoder.Decode(packet)
		if err != nil {
			return err
		}
		if len(pcm)+len(decoded) > webmMaxBlockPCMBytes {
			return unsupportedf("WebM block output exceeds limit")
		}
		pcm = append(pcm, decoded...)
		d.packets++
	}
	frameBytes := d.channels * 2
	frames := len(pcm) / frameBytes
	if d.preSkip > 0 {
		skip := d.preSkip
		if skip > int64(frames) {
			skip = int64(frames)
		}
		pcm = pcm[int(skip)*frameBytes:]
		frames -= int(skip)
		d.preSkip -= skip
	}
	if discardNanos > 0 {
		discard := (discardNanos*48000 + 500_000_000) / 1_000_000_000
		if discard > int64(frames) {
			discard = int64(frames)
		}
		pcm = pcm[:len(pcm)-int(discard)*frameBytes]
	}
	return d.send(pcm)
}

func parseWebMBlock(content []byte) (uint64, []byte, int, error) {
	off := 0
	track, ok := sliceVintUint(content, &off)
	if !ok || track == 0 || len(content)-off < 3 {
		return 0, nil, 0, unsupportedf("invalid WebM block")
	}
	// Timecode (int16) and flags follow the track number.
	off += 2
	flags := content[off]
	off++
	lacing := int((flags >> 1) & 3)
	return track, content[off:], lacing, nil
}

func splitWebMBlockFrames(payload []byte, lacing int) ([][]byte, error) {
	switch lacing {
	case 0:
		return [][]byte{payload}, nil
	case 1: // Xiph
		if len(payload) == 0 {
			return nil, unsupportedf("invalid WebM block lacing")
		}
		count := int(payload[0]) + 1
		if count > webmMaxFramesPerBlock {
			return nil, unsupportedf("WebM block has too many frames")
		}
		payload = payload[1:]
		sizes := make([]int, 0, count-1)
		total := 0
		for range count - 1 {
			size := 0
			for {
				if len(payload) == 0 {
					return nil, unsupportedf("invalid WebM block lacing")
				}
				b := int(payload[0])
				payload = payload[1:]
				size += b
				if b != 255 {
					break
				}
			}
			if size > len(payload) || total+size > len(payload) {
				return nil, unsupportedf("invalid WebM block lacing")
			}
			total += size
			sizes = append(sizes, size)
		}
		frames := make([][]byte, 0, count)
		for _, size := range sizes {
			frames = append(frames, payload[:size])
			payload = payload[size:]
		}
		return append(frames, payload), nil
	case 2: // fixed
		if len(payload) == 0 {
			return nil, unsupportedf("invalid WebM block lacing")
		}
		count := int(payload[0]) + 1
		if count > webmMaxFramesPerBlock {
			return nil, unsupportedf("WebM block has too many frames")
		}
		payload = payload[1:]
		if len(payload)%count != 0 {
			return nil, unsupportedf("invalid WebM block lacing")
		}
		size := len(payload) / count
		frames := make([][]byte, 0, count)
		for range count {
			frames = append(frames, payload[:size])
			payload = payload[size:]
		}
		return frames, nil
	case 3: // EBML
		if len(payload) == 0 {
			return nil, unsupportedf("invalid WebM block lacing")
		}
		count := int(payload[0]) + 1
		if count > webmMaxFramesPerBlock {
			return nil, unsupportedf("WebM block has too many frames")
		}
		payload = payload[1:]
		off := 0
		sizes := make([]int, 0, count-1)
		total := 0
		previous := 0
		for i := range count - 1 {
			var size int
			if i == 0 {
				firstSize, ok := sliceVintSize(payload, &off)
				if !ok || firstSize > uint64(len(payload)-off) {
					return nil, unsupportedf("invalid WebM block lacing")
				}
				size = int(firstSize)
			} else {
				delta, ok := sliceVintSigned(payload, &off)
				if !ok {
					return nil, unsupportedf("invalid WebM block lacing")
				}
				next := int64(previous) + delta
				if next < 0 || next > int64(len(payload)-off) {
					return nil, unsupportedf("invalid WebM block lacing")
				}
				size = int(next)
			}
			if total+size > len(payload)-off {
				return nil, unsupportedf("invalid WebM block lacing")
			}
			total += size
			previous = size
			sizes = append(sizes, size)
		}
		payload = payload[off:]
		if total > len(payload) {
			return nil, unsupportedf("invalid WebM block lacing")
		}
		frames := make([][]byte, 0, count)
		for _, size := range sizes {
			frames = append(frames, payload[:size])
			payload = payload[size:]
		}
		return append(frames, payload), nil
	default:
		return nil, unsupportedf("invalid WebM block lacing")
	}
}

func parseDiscardPadding(field []byte) (int64, error) {
	if len(field) < 1 || len(field) > 8 {
		return 0, unsupportedf("invalid WebM discard padding")
	}
	var raw int64
	for _, b := range field {
		raw = raw<<8 | int64(b)
	}
	shift := uint(64 - 8*len(field))
	raw = raw << shift >> shift
	if raw < 0 || raw > webmMaxPaddingNanos {
		return 0, unsupportedf("invalid WebM discard padding")
	}
	return raw, nil
}

func parseWebMBlockGroup(content []byte) (block []byte, discard int64, err error) {
	off := 0
	haveBlock := false
	for off < len(content) {
		id, field, ok := sliceElement(content, &off)
		if !ok {
			return nil, 0, unsupportedf("invalid WebM block group")
		}
		switch id {
		case emlBlockID:
			if haveBlock {
				return nil, 0, unsupportedf("invalid WebM block group")
			}
			block = field
			haveBlock = true
		case emlDiscardPaddingID:
			discard, err = parseDiscardPadding(field)
			if err != nil {
				return nil, 0, err
			}
		}
	}
	if !haveBlock {
		return nil, 0, unsupportedf("WebM block group has no block")
	}
	return block, discard, nil
}

var errClusterEnd = errors.New("webm cluster end")

func checkSegmentBoundary(s *ebmlStream) error {
	if err := s.check(); err != nil {
		return err
	}
	peek, err := s.r.Peek(1)
	if err != nil {
		if err == io.EOF {
			return errClusterEnd
		}
		return err
	}
	first := peek[0]
	if first == 0 {
		return unsupportedf("invalid EBML element id")
	}
	n := bits.LeadingZeros8(first) + 1
	if n > 4 {
		return unsupportedf("invalid EBML element id")
	}
	idBytes, err := s.r.Peek(n)
	if err != nil {
		if err == io.EOF {
			return errClusterEnd
		}
		return err
	}
	var id uint64
	for _, b := range idBytes {
		id = id<<8 | uint64(b)
	}
	if isSegmentElement(id) {
		return errClusterEnd
	}
	return nil
}

func streamWebM(ctx context.Context, src io.Reader, emit func([]byte) error) error {
	err := streamWebMInner(ctx, src, emit)
	return normalizeContainerError(err)
}

func streamWebMInner(ctx context.Context, src io.Reader, emit func([]byte) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	br, ok := src.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(src, 8192)
	}
	s := &ebmlStream{ctx: ctx, r: br}
	id, size, unknown, _, err := s.readElementHeader()
	if err != nil {
		return err
	}
	if id != emlHeaderID || unknown {
		return unsupportedf("invalid EBML header")
	}
	header, err := s.readBytes(size, webmMaxHeaderBytes)
	if err != nil {
		return err
	}
	if err := parseWebMDocType(header); err != nil {
		return err
	}
	var segmentSize uint64
	var segmentUnknown bool
	for {
		id, size, unknown, _, err = s.readElementHeader()
		if err != nil {
			return err
		}
		if id == emlVoidID && !unknown {
			if err := s.skip(size); err != nil {
				return err
			}
			continue
		}
		if id != emlSegmentID {
			return unsupportedf("missing WebM segment")
		}
		segmentSize, segmentUnknown = size, unknown
		break
	}
	remaining := int64(-1)
	if !segmentUnknown {
		if segmentSize > uint64(1<<62) {
			return unsupportedf("WebM segment too large")
		}
		remaining = int64(segmentSize)
	}
	haveTracks := false
	var decoder *webmDecoderState
	defer func() {
		if decoder != nil {
			decoder.close()
		}
	}()
	finish := func() error {
		if decoder == nil || decoder.packets == 0 {
			return unsupportedf("empty WebM Opus stream")
		}
		if out := decoder.resampler.Flush(); len(out) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(out); err != nil {
				return &emitFailure{err: err}
			}
		}
		return nil
	}
	readCluster := func(clusterKnown bool, clusterRemaining int64) error {
		if decoder == nil {
			return unsupportedf("WebM tracks must precede clusters")
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if clusterKnown && clusterRemaining == 0 {
				return nil
			}
			if !clusterKnown {
				if err := checkSegmentBoundary(s); err != nil {
					if err == errClusterEnd {
						return nil
					}
					return err
				}
			}
			var id, size uint64
			var unknown bool
			var headerLen int
			var err error
			if clusterKnown {
				before := clusterRemaining
				id, size, unknown, headerLen, err = s.readElementHeader()
				if err != nil {
					return err
				}
				if int64(headerLen) > before {
					return unsupportedf("WebM cluster element overruns")
				}
				if unknown {
					return unsupportedf("invalid WebM cluster element size")
				}
				if size > uint64(before-int64(headerLen)) {
					return unsupportedf("WebM cluster element overruns")
				}
				clusterRemaining = before - int64(headerLen) - int64(size)
			} else {
				id, size, unknown, _, err = s.readElementHeader()
				if err != nil {
					if err == io.EOF {
						return nil
					}
					return err
				}
				if unknown {
					return unsupportedf("invalid WebM cluster element size")
				}
			}
			switch id {
			case emlSimpleBlockID:
				if size > webmMaxBlockBytes {
					introLen := uint64(16)
					if size < introLen {
						introLen = size
					}
					intro, err := s.readBytes(introLen, 16)
					if err != nil {
						return err
					}
					off := 0
					track, ok := sliceVintUint(intro, &off)
					if !ok || track == 0 {
						return unsupportedf("invalid WebM block")
					}
					if track == decoder.trackNumber {
						return unsupportedf("WebM block exceeds limit")
					}
					if err := s.skip(size - introLen); err != nil {
						return err
					}
					continue
				}
				content, err := s.readBytes(size, webmMaxBlockBytes)
				if err != nil {
					return err
				}
				if err := decoder.processBlock(content, 0); err != nil {
					return err
				}
			case emlBlockGroupID:
				if size > webmMaxBlockBytes+webmMaxHeaderBytes {
					return unsupportedf("WebM block group exceeds limit")
				}
				content, err := s.readBytes(size, webmMaxBlockBytes+webmMaxHeaderBytes)
				if err != nil {
					return err
				}
				block, discard, err := parseWebMBlockGroup(content)
				if err != nil {
					return err
				}
				if err := decoder.processBlock(block, discard); err != nil {
					return err
				}
			default:
				if err := s.skip(size); err != nil {
					return err
				}
			}
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if remaining == 0 {
			return finish()
		}
		var id, size uint64
		var unknown bool
		var headerLen int
		var err error
		id, size, unknown, headerLen, err = s.readElementHeader()
		if err != nil {
			if remaining < 0 && err == io.EOF {
				return finish()
			}
			return err
		}
		if remaining >= 0 {
			if int64(headerLen) > remaining {
				return unsupportedf("WebM segment element overruns")
			}
			remaining -= int64(headerLen)
		}
		switch id {
		case emlInfoID, emlSeekHeadID, emlCuesID, emlTagsID, emlAttachmentsID, emlChaptersID:
			if unknown {
				return unsupportedf("invalid WebM element size")
			}
			if remaining >= 0 && int64(size) > remaining {
				return unsupportedf("WebM segment element overruns")
			}
			if err := s.skip(size); err != nil {
				return err
			}
			if remaining >= 0 {
				remaining -= int64(size)
			}
		case emlTracksID:
			if haveTracks {
				return unsupportedf("multiple WebM tracks elements")
			}
			if unknown || size > webmMaxMetadataBytes {
				return unsupportedf("WebM tracks element exceeds limit")
			}
			if remaining >= 0 && int64(size) > remaining {
				return unsupportedf("WebM segment element overruns")
			}
			data, err := s.readBytes(size, webmMaxMetadataBytes)
			if err != nil {
				return err
			}
			if remaining >= 0 {
				remaining -= int64(size)
			}
			tracks, err := parseWebMTracks(data)
			if err != nil {
				return err
			}
			audio, err := selectWebMOpusTrack(tracks)
			if err != nil {
				return err
			}
			channels, preSkip, err := parseOpusHead(audio.codecData)
			if err != nil {
				return err
			}
			if audio.channels != 0 && audio.channels != channels {
				return unsupportedf("WebM Opus channel count mismatch")
			}
			// CodecDelay is the container's nanosecond form of the Opus
			// pre-skip; honor a larger value when a muxer sets it explicitly.
			if audio.codecDelay > 0 {
				if audio.codecDelay > uint64(webmMaxPaddingNanos) {
					return unsupportedf("invalid WebM codec delay")
				}
				delaySamples := int64((audio.codecDelay*48000 + 500_000_000) / 1_000_000_000)
				if delaySamples > preSkip {
					preSkip = delaySamples
				}
			}
			dec, err := opus.NewDecoder(channels)
			if err != nil {
				return err
			}
			resampler, err := NewMonoResampler(opus.DecodeSampleRateHz, channels)
			if err != nil {
				dec.Close()
				return err
			}
			decoder = &webmDecoderState{
				ctx:         ctx,
				emit:        emit,
				decoder:     dec,
				resampler:   resampler,
				channels:    channels,
				preSkip:     preSkip,
				trackNumber: audio.number,
			}
			haveTracks = true
		case emlClusterID:
			if !haveTracks {
				return unsupportedf("WebM tracks must precede clusters")
			}
			if unknown {
				if err := readCluster(false, 0); err != nil {
					return err
				}
				remaining = -1
				continue
			}
			if remaining >= 0 && int64(size) > remaining {
				return unsupportedf("WebM segment element overruns")
			}
			if err := readCluster(true, int64(size)); err != nil {
				return err
			}
			if remaining >= 0 {
				remaining -= int64(size)
			}
		case emlVoidID, emlCRC32ID:
			if unknown {
				return unsupportedf("invalid WebM element size")
			}
			if remaining >= 0 && int64(size) > remaining {
				return unsupportedf("WebM segment element overruns")
			}
			if err := s.skip(size); err != nil {
				return err
			}
			if remaining >= 0 {
				remaining -= int64(size)
			}
		default:
			return unsupportedf("unsupported WebM segment element 0x%X", id)
		}
	}
}
