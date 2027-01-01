package media

import (
	"context"
	"encoding/binary"
	"io"
	"math"

	"capsulad/sdk/codec"
)

const (
	mp4MaxMetadataBytes = 4 << 20
	mp4MaxSamples       = 2_000_000
	mp4MaxAACFrameBytes = 8184 // 7-byte ADTS header + payload fits 13 bits
)

var aacSampleRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

type mp4Sample struct {
	offset uint64
	size   uint32
}

type mp4AudioTrack struct {
	profile       int // ADTS profile field: audio object type - 1
	sampleRateIdx int
	channelConfig int // ADTS channel configuration field
	channels      int
	samples       []mp4Sample
}

type mp4Range struct {
	start, end int64
}

func boxAt(data []byte, off, limit int64) (typ string, contentStart, contentEnd, next int64, err error) {
	if off < 0 || off+8 > limit {
		return "", 0, 0, 0, unsupportedf("truncated MP4 box")
	}
	size := int64(binary.BigEndian.Uint32(data[off:]))
	typ = string(data[off+4 : off+8])
	headerLen := int64(8)
	switch size {
	case 0:
		size = limit - off
	case 1:
		if off+16 > limit {
			return "", 0, 0, 0, unsupportedf("truncated MP4 box")
		}
		large := binary.BigEndian.Uint64(data[off+8:])
		if large > math.MaxInt64 {
			return "", 0, 0, 0, unsupportedf("invalid MP4 box size")
		}
		size = int64(large)
		headerLen = 16
	default:
		if size < 8 {
			return "", 0, 0, 0, unsupportedf("invalid MP4 box size")
		}
	}
	if size < headerLen || size > limit-off {
		return "", 0, 0, 0, unsupportedf("MP4 box overruns the body")
	}
	return typ, off + headerLen, off + size, off + size, nil
}

// readMP4Body buffers one MP4 body for demuxing with a hard memory bound.
// MP4 sample tables use absolute file offsets, so the demuxer needs the whole
// file (moov may follow mdat) rather than an unbounded stream.
func readMP4Body(ctx context.Context, r io.Reader) ([]byte, error) {
	var body []byte
	buf := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			if len(body) > MaxBody-n {
				return nil, unsupportedf("MP4 body exceeds the %d MiB decode limit", MaxBody>>20)
			}
			body = append(body, buf[:n]...)
		}
		if err == io.EOF {
			return body, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func eachBox(ctx context.Context, data []byte, start, end int64, fn func(typ string, contentStart, contentEnd int64) error) error {
	for off := start; off < end; {
		if err := ctx.Err(); err != nil {
			return err
		}
		typ, cs, ce, next, err := boxAt(data, off, end)
		if err != nil {
			return err
		}
		if err := fn(typ, cs, ce); err != nil {
			return err
		}
		off = next
	}
	return nil
}

func decodeMP4(ctx context.Context, data []byte, newResampler codec.ResamplerFactory, emit func([]byte) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if newResampler == nil || emit == nil {
		return unsupportedf("invalid MP4 decoder arguments")
	}
	if len(data) < 8 {
		return unsupportedf("invalid MP4 container")
	}
	var mdats []mp4Range
	var track *mp4AudioTrack
	sawFtyp := false
	sawMoov := false
	off := int64(0)
	end := int64(len(data))
	for off < end {
		if err := ctx.Err(); err != nil {
			return err
		}
		typ, cs, ce, next, err := boxAt(data, off, end)
		if err != nil {
			return err
		}
		switch typ {
		case "ftyp":
			if sawFtyp || off != 0 {
				return unsupportedf("invalid MP4 file type box")
			}
			if ce-cs < 8 {
				return unsupportedf("invalid MP4 file type box")
			}
			sawFtyp = true
		case "moov":
			if sawMoov {
				return unsupportedf("multiple MP4 movie boxes")
			}
			if ce-cs > mp4MaxMetadataBytes {
				return unsupportedf("MP4 metadata exceeds limit")
			}
			sawMoov = true
			parsed, err := parseMP4Moov(ctx, data, cs, ce)
			if err != nil {
				return err
			}
			track = parsed
		case "mdat":
			mdats = append(mdats, mp4Range{cs, ce})
		case "moof":
			return unsupportedf("fragmented MP4 is unsupported")
		}
		off = next
	}
	if !sawFtyp {
		return unsupportedf("missing MP4 file type box")
	}
	if !sawMoov || track == nil {
		return unsupportedf("MP4 has no supported audio track")
	}
	if len(track.samples) == 0 {
		return unsupportedf("empty MP4 AAC stream")
	}
	inMdat := func(offset, size uint64) bool {
		if offset > uint64(math.MaxInt64) || size > uint64(math.MaxInt64)-offset {
			return false
		}
		s := int64(offset)
		e := int64(offset + size)
		for _, r := range mdats {
			if s >= r.start && e <= r.end {
				return true
			}
		}
		return false
	}
	for i := range track.samples {
		s := track.samples[i]
		if s.size == 0 || s.size > mp4MaxAACFrameBytes {
			return unsupportedf("invalid MP4 AAC sample size")
		}
		if !inMdat(s.offset, uint64(s.size)) {
			return unsupportedf("MP4 AAC sample outside media data")
		}
	}
	reader := newMP4ADTSReader(ctx, data, track)
	if err := codec.DecodeAAC(reader, newResampler, emit); err != nil {
		return err
	}
	return nil
}

func parseMP4Moov(ctx context.Context, data []byte, start, end int64) (*mp4AudioTrack, error) {
	var track *mp4AudioTrack
	err := eachBox(ctx, data, start, end, func(typ string, cs, ce int64) error {
		switch typ {
		case "trak":
			if track != nil {
				// Keep the first audio track; ignore later ones.
				return nil
			}
			parsed, err := parseMP4Trak(ctx, data, cs, ce)
			if err != nil {
				return err
			}
			if parsed != nil {
				track = parsed
			}
		case "mvex", "moof":
			return unsupportedf("fragmented MP4 is unsupported")
		case "pssh":
			return unsupportedf("encrypted MP4 is unsupported")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return track, nil
}

func parseMP4Trak(ctx context.Context, data []byte, start, end int64) (*mp4AudioTrack, error) {
	var handler string
	var minfStart, minfEnd int64
	haveMinf := false
	err := eachBox(ctx, data, start, end, func(typ string, cs, ce int64) error {
		if typ != "mdia" {
			return nil
		}
		return eachBox(ctx, data, cs, ce, func(mtyp string, mcs, mce int64) error {
			switch mtyp {
			case "hdlr":
				if mce-mcs < 12 {
					return unsupportedf("invalid MP4 handler box")
				}
				handler = string(data[mcs+8 : mcs+12])
			case "minf":
				minfStart, minfEnd = mcs, mce
				haveMinf = true
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if handler != "soun" {
		return nil, nil
	}
	if !haveMinf {
		return nil, unsupportedf("MP4 audio track has no media info")
	}
	var stblStart, stblEnd int64
	haveStbl := false
	err = eachBox(ctx, data, minfStart, minfEnd, func(typ string, cs, ce int64) error {
		if typ == "stbl" {
			stblStart, stblEnd = cs, ce
			haveStbl = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !haveStbl {
		return nil, unsupportedf("MP4 audio track has no sample table")
	}
	track, err := parseMP4Stbl(ctx, data, stblStart, stblEnd)
	if err != nil {
		return nil, err
	}
	return track, nil
}

func parseMP4Stbl(ctx context.Context, data []byte, start, end int64) (*mp4AudioTrack, error) {
	var (
		haveStsd      bool
		profile       int
		rateIdx       int
		channelConfig int
		channels      int
		stscEntries   []mp4StscEntry
		haveStsc      bool
		totalSamples  int
		sampleSize    uint32
		sampleSizes   []uint32
		haveStsz      bool
		chunkOffsets  []uint64
		haveChunks    bool
	)
	err := eachBox(ctx, data, start, end, func(typ string, cs, ce int64) error {
		switch typ {
		case "stsd":
			if haveStsd {
				return unsupportedf("duplicate MP4 sample description")
			}
			if ce-cs < 8 {
				return unsupportedf("invalid MP4 sample description")
			}
			entryCount := binary.BigEndian.Uint32(data[cs+4 : cs+8])
			if entryCount == 0 {
				return unsupportedf("MP4 audio track has no sample description")
			}
			entryOff := cs + 8
			if entryOff >= ce {
				return unsupportedf("invalid MP4 sample description")
			}
			entryType, ecs, ece, _, err := boxAt(data, entryOff, ce)
			if err != nil {
				return err
			}
			p, r, cc, ch, err := parseMP4AudioSampleEntry(data, entryType, ecs, ece)
			if err != nil {
				return err
			}
			profile, rateIdx, channelConfig, channels = p, r, cc, ch
			haveStsd = true
		case "stsc":
			if haveStsc {
				return unsupportedf("duplicate MP4 sample-to-chunk box")
			}
			entries, err := parseMP4Stsc(data, cs, ce)
			if err != nil {
				return err
			}
			stscEntries = entries
			haveStsc = true
		case "stsz":
			if haveStsz {
				return unsupportedf("duplicate MP4 sample size box")
			}
			count, size, sizes, err := parseMP4Stsz(data, cs, ce)
			if err != nil {
				return err
			}
			totalSamples, sampleSize, sampleSizes = count, size, sizes
			haveStsz = true
		case "stco":
			if haveChunks {
				return unsupportedf("duplicate MP4 chunk offset box")
			}
			offsets, err := parseMP4ChunkOffsets(data, cs, ce, false)
			if err != nil {
				return err
			}
			chunkOffsets = offsets
			haveChunks = true
		case "co64":
			if haveChunks {
				return unsupportedf("duplicate MP4 chunk offset box")
			}
			offsets, err := parseMP4ChunkOffsets(data, cs, ce, true)
			if err != nil {
				return err
			}
			chunkOffsets = offsets
			haveChunks = true
		case "senc":
			return unsupportedf("encrypted MP4 is unsupported")
		case "sinf":
			return unsupportedf("encrypted MP4 is unsupported")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !haveStsd || !haveStsc || !haveStsz || !haveChunks {
		return nil, unsupportedf("MP4 audio sample table is incomplete")
	}
	if totalSamples == 0 || totalSamples > mp4MaxSamples {
		return nil, unsupportedf("invalid MP4 AAC sample count")
	}
	if len(chunkOffsets) == 0 {
		return nil, unsupportedf("MP4 audio track has no chunks")
	}
	samples := make([]mp4Sample, 0, totalSamples)
	chunkEntry := 0
	sampleIdx := 0
	for chunkIdx := 0; chunkIdx < len(chunkOffsets) && sampleIdx < totalSamples; chunkIdx++ {
		chunkNumber := uint64(chunkIdx + 1)
		for chunkEntry+1 < len(stscEntries) && stscEntries[chunkEntry+1].firstChunk <= chunkNumber {
			chunkEntry++
		}
		entry := stscEntries[chunkEntry]
		if entry.firstChunk > chunkNumber {
			return nil, unsupportedf("MP4 sample-to-chunk table is invalid")
		}
		offset := chunkOffsets[chunkIdx]
		for range entry.samplesPerChunk {
			if sampleIdx >= totalSamples {
				return nil, unsupportedf("MP4 sample-to-chunk table exceeds sample count")
			}
			var size uint32
			if sampleSize != 0 {
				size = sampleSize
			} else {
				size = sampleSizes[sampleIdx]
			}
			if size == 0 || size > mp4MaxAACFrameBytes {
				return nil, unsupportedf("invalid MP4 AAC sample size")
			}
			if offset > math.MaxInt64-uint64(size) {
				return nil, unsupportedf("MP4 AAC sample offset overflows")
			}
			samples = append(samples, mp4Sample{offset: offset, size: size})
			offset += uint64(size)
			sampleIdx++
		}
	}
	if sampleIdx != totalSamples {
		return nil, unsupportedf("MP4 sample table does not cover all samples")
	}
	return &mp4AudioTrack{
		profile:       profile,
		sampleRateIdx: rateIdx,
		channelConfig: channelConfig,
		channels:      channels,
		samples:       samples,
	}, nil
}

type mp4StscEntry struct {
	firstChunk        uint64
	samplesPerChunk   uint32
	sampleDescription uint32
}

func parseMP4Stsc(data []byte, start, end int64) ([]mp4StscEntry, error) {
	if end-start < 8 {
		return nil, unsupportedf("invalid MP4 sample-to-chunk box")
	}
	count := binary.BigEndian.Uint32(data[start+4 : start+8])
	if count == 0 || uint64(count) > mp4MaxSamples || end-start < int64(8)+int64(count)*12 {
		return nil, unsupportedf("invalid MP4 sample-to-chunk box")
	}
	entries := make([]mp4StscEntry, 0, count)
	var previous uint64
	for i := range int(count) {
		off := start + 8 + int64(i)*12
		entry := mp4StscEntry{
			firstChunk:        uint64(binary.BigEndian.Uint32(data[off:])),
			samplesPerChunk:   binary.BigEndian.Uint32(data[off+4:]),
			sampleDescription: binary.BigEndian.Uint32(data[off+8:]),
		}
		if entry.firstChunk == 0 || entry.samplesPerChunk == 0 || entry.sampleDescription != 1 || (i > 0 && entry.firstChunk <= previous) {
			return nil, unsupportedf("invalid MP4 sample-to-chunk entry")
		}
		previous = entry.firstChunk
		entries = append(entries, entry)
	}
	if entries[0].firstChunk != 1 {
		return nil, unsupportedf("invalid MP4 sample-to-chunk entry")
	}
	return entries, nil
}

func parseMP4Stsz(data []byte, start, end int64) (int, uint32, []uint32, error) {
	if end-start < 12 {
		return 0, 0, nil, unsupportedf("invalid MP4 sample size box")
	}
	sampleSize := binary.BigEndian.Uint32(data[start+4:])
	count := binary.BigEndian.Uint32(data[start+8:])
	if count > mp4MaxSamples {
		return 0, 0, nil, unsupportedf("invalid MP4 sample count")
	}
	if sampleSize != 0 {
		if sampleSize > mp4MaxAACFrameBytes {
			return 0, 0, nil, unsupportedf("invalid MP4 AAC sample size")
		}
		return int(count), sampleSize, nil, nil
	}
	if int64(12)+int64(count)*4 > end-start {
		return 0, 0, nil, unsupportedf("invalid MP4 sample size box")
	}
	sizes := make([]uint32, count)
	for i := range int(count) {
		off := start + 12 + int64(i)*4
		sizes[i] = binary.BigEndian.Uint32(data[off:])
		if sizes[i] == 0 || sizes[i] > mp4MaxAACFrameBytes {
			return 0, 0, nil, unsupportedf("invalid MP4 AAC sample size")
		}
	}
	return int(count), 0, sizes, nil
}

func parseMP4ChunkOffsets(data []byte, start, end int64, wide bool) ([]uint64, error) {
	if end-start < 8 {
		return nil, unsupportedf("invalid MP4 chunk offset box")
	}
	count := binary.BigEndian.Uint32(data[start+4 : start+8])
	if count == 0 || count > mp4MaxSamples {
		return nil, unsupportedf("invalid MP4 chunk count")
	}
	width := int64(4)
	if wide {
		width = 8
	}
	if int64(8)+int64(count)*width > end-start {
		return nil, unsupportedf("invalid MP4 chunk offset box")
	}
	offsets := make([]uint64, 0, count)
	for i := range int(count) {
		off := start + 8 + int64(i)*width
		if wide {
			offsets = append(offsets, binary.BigEndian.Uint64(data[off:]))
		} else {
			offsets = append(offsets, uint64(binary.BigEndian.Uint32(data[off:])))
		}
	}
	return offsets, nil
}

func parseMP4AudioSampleEntry(data []byte, entryType string, start, end int64) (profile, rateIdx, channelConfig, channels int, err error) {
	switch entryType {
	case "mp4a":
	case "enca", "encv", "drms", "drmi":
		return 0, 0, 0, 0, unsupportedf("encrypted MP4 is unsupported")
	default:
		return 0, 0, 0, 0, unsupportedf("MP4 audio sample entry %q is unsupported", entryType)
	}
	if end-start < 28 {
		return 0, 0, 0, 0, unsupportedf("invalid MP4 audio sample entry")
	}
	version := binary.BigEndian.Uint16(data[start+8:])
	if version != 0 {
		return 0, 0, 0, 0, unsupportedf("versioned MP4 audio sample entry is unsupported")
	}
	var asc []byte
	haveESDS := false
	err = eachBox(context.Background(), data, start+28, end, func(typ string, cs, ce int64) error {
		switch typ {
		case "esds":
			if haveESDS {
				return unsupportedf("duplicate MP4 esds box")
			}
			config, err := parseMP4ESDS(data[cs:ce])
			if err != nil {
				return err
			}
			asc = config
			haveESDS = true
		case "sinf":
			return unsupportedf("encrypted MP4 is unsupported")
		}
		return nil
	})
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !haveESDS || len(asc) == 0 {
		return 0, 0, 0, 0, unsupportedf("MP4 AAC missing AudioSpecificConfig")
	}
	profile, rateIdx, channelConfig, channels, err = parseMP4ASC(asc)
	return profile, rateIdx, channelConfig, channels, err
}

func parseMP4ESDS(data []byte) ([]byte, error) {
	if len(data) < 5 {
		return nil, unsupportedf("invalid MP4 esds box")
	}
	asc, err := parseMP4Descriptors(data[4:], 0)
	if err != nil {
		return nil, err
	}
	if len(asc) == 0 {
		return nil, unsupportedf("MP4 AAC missing AudioSpecificConfig")
	}
	return asc, nil
}

func parseMP4Descriptors(buf []byte, depth int) ([]byte, error) {
	if depth > 8 {
		return nil, unsupportedf("MP4 descriptor nesting too deep")
	}
	off := 0
	for off < len(buf) {
		tag := buf[off]
		off++
		length := 0
		complete := false
		for i := range 4 {
			if off >= len(buf) {
				return nil, unsupportedf("truncated MP4 descriptor")
			}
			b := buf[off]
			off++
			length = length<<7 | int(b&0x7F)
			if b&0x80 == 0 {
				complete = true
				break
			}
			if i == 3 {
				return nil, unsupportedf("invalid MP4 descriptor length")
			}
		}
		if !complete || length < 0 || length > len(buf)-off {
			return nil, unsupportedf("truncated MP4 descriptor")
		}
		body := buf[off : off+length]
		off += length
		switch tag {
		case 0x03: // ES_Descriptor
			if len(body) < 3 {
				return nil, unsupportedf("invalid MP4 ES descriptor")
			}
			flags := body[2]
			skip := 3
			if flags&0x80 != 0 {
				skip += 2
			}
			if flags&0x40 != 0 {
				if skip >= len(body) {
					return nil, unsupportedf("invalid MP4 ES descriptor")
				}
				urlLen := int(body[skip])
				skip += 1 + urlLen
			}
			if flags&0x20 != 0 {
				skip += 2
			}
			if skip > len(body) {
				return nil, unsupportedf("invalid MP4 ES descriptor")
			}
			asc, err := parseMP4Descriptors(body[skip:], depth+1)
			if err != nil {
				return nil, err
			}
			if len(asc) > 0 {
				return asc, nil
			}
		case 0x04: // DecoderConfigDescriptor
			if len(body) < 13 {
				return nil, unsupportedf("invalid MP4 decoder config descriptor")
			}
			if body[0] != 0x40 {
				return nil, unsupportedf("MP4 audio object type 0x%02X is unsupported", body[0])
			}
			asc, err := parseMP4Descriptors(body[13:], depth+1)
			if err != nil {
				return nil, err
			}
			if len(asc) > 0 {
				return asc, nil
			}
		case 0x05: // DecoderSpecificInfo
			if len(body) == 0 || len(body) > 64 {
				return nil, unsupportedf("invalid MP4 AudioSpecificConfig")
			}
			return append([]byte(nil), body...), nil
		}
	}
	return nil, nil
}

type mp4BitReader struct {
	data []byte
	pos  int
}

func (b *mp4BitReader) read(n int) (uint32, bool) {
	if n < 0 || n > 32 || b.pos+n > len(b.data)*8 {
		return 0, false
	}
	var value uint32
	for range n {
		byteIdx := b.pos / 8
		bit := uint(7 - b.pos%8)
		value = value<<1 | uint32((b.data[byteIdx]>>bit)&1)
		b.pos++
	}
	return value, true
}

func parseMP4ASC(asc []byte) (profile, rateIdx, channelConfig, channels int, err error) {
	bits := mp4BitReader{data: asc}
	objectType, ok := bits.read(5)
	if !ok {
		return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
	}
	if objectType == 31 {
		ext, ok := bits.read(6)
		if !ok {
			return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
		}
		objectType = 32 + ext
	}
	if objectType < 1 || objectType > 4 {
		return 0, 0, 0, 0, unsupportedf("AAC audio object type %d is unsupported", objectType)
	}
	rateIdxBits, ok := bits.read(4)
	if !ok {
		return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
	}
	if rateIdxBits == 15 {
		explicit, ok := bits.read(24)
		if !ok {
			return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
		}
		found := -1
		for i, rate := range aacSampleRates {
			if rate == int(explicit) {
				found = i
				break
			}
		}
		if found < 0 {
			return 0, 0, 0, 0, unsupportedf("unsupported AAC sample rate %d", explicit)
		}
		rateIdxBits = uint32(found)
	} else if rateIdxBits >= uint32(len(aacSampleRates)) {
		return 0, 0, 0, 0, unsupportedf("unsupported AAC sample rate index %d", rateIdxBits)
	}
	channelBits, ok := bits.read(4)
	if !ok {
		return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
	}
	if channelBits == 0 {
		return 0, 0, 0, 0, unsupportedf("AAC program configuration is unsupported")
	}
	if channelBits > 7 {
		return 0, 0, 0, 0, unsupportedf("AAC channel configuration %d is unsupported", channelBits)
	}
	channelConfig = int(channelBits)
	channels = int(channelConfig)
	if channelConfig == 7 {
		channels = 8
	}
	frameLengthFlag, ok := bits.read(1)
	if !ok {
		return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
	}
	if frameLengthFlag != 0 {
		return 0, 0, 0, 0, unsupportedf("960-sample AAC is unsupported")
	}
	dependsOnCoreCoder, ok := bits.read(1)
	if !ok {
		return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
	}
	if dependsOnCoreCoder != 0 {
		return 0, 0, 0, 0, unsupportedf("AAC core coder dependency is unsupported")
	}
	extensionFlag, ok := bits.read(1)
	if !ok {
		return 0, 0, 0, 0, unsupportedf("invalid MP4 AudioSpecificConfig")
	}
	if extensionFlag != 0 {
		return 0, 0, 0, 0, unsupportedf("AAC extension is unsupported")
	}
	return int(objectType) - 1, int(rateIdxBits), channelConfig, channels, nil
}

type mp4ADTSReader struct {
	ctx        context.Context
	data       []byte
	samples    []mp4Sample
	header     [7]byte
	sample     int
	headerPos  int
	payloadPos int
	sampleSize int
}

func newMP4ADTSReader(ctx context.Context, data []byte, track *mp4AudioTrack) *mp4ADTSReader {
	r := &mp4ADTSReader{ctx: ctx, data: data, samples: track.samples}
	r.header[0] = 0xFF
	r.header[1] = 0xF1 // MPEG-4 syntax, no CRC
	r.header[2] = byte(track.profile<<6 | track.sampleRateIdx<<2 | (track.channelConfig >> 2))
	r.header[3] = byte((track.channelConfig & 3) << 6)
	r.header[5] = 0x1F // buffer fullness high bits
	r.header[6] = 0xFC // buffer fullness low bits, one raw data block
	return r
}

func (r *mp4ADTSReader) Read(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		if err := r.ctx.Err(); err != nil {
			return written, err
		}
		if r.sample >= len(r.samples) {
			if written > 0 {
				return written, nil
			}
			return 0, io.EOF
		}
		if r.headerPos < 7 {
			if r.headerPos == 0 {
				size := int(r.samples[r.sample].size) + 7
				r.header[3] = (r.header[3] & 0xC0) | byte((size>>11)&0x03)
				r.header[4] = byte(size >> 3)
				r.header[5] = byte((size&7)<<5) | 0x1F
				r.sampleSize = int(r.samples[r.sample].size)
			}
			n := copy(p[written:], r.header[r.headerPos:])
			r.headerPos += n
			written += n
			continue
		}
		offset := int(r.samples[r.sample].offset)
		n := copy(p[written:], r.data[offset+r.payloadPos:offset+r.sampleSize])
		r.payloadPos += n
		written += n
		if r.payloadPos == r.sampleSize {
			r.sample++
			r.headerPos = 0
			r.payloadPos = 0
		}
	}
	return written, nil
}
