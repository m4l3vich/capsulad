package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	probeTimeout       = 4 * time.Second
	probePrefixLimit   = 16 << 10
	probeStreamPrefix  = 8 << 10
	probeHTMLPrefix    = 1024
	probePlaylistLimit = 1 << 20
)

// MediaProbe is what a bounded probe learned about a media URL. Media is
// seekable only when the format and response describe a finite direct item or
// a finite HLS playlist.
type MediaProbe struct {
	Seekable bool
	Duration time.Duration
}

// ProbeMedia classifies rawURL without downloading more than a bounded body
// prefix or playlist. It uses the same stream transport, URL policy and
// same-origin Authorization rule as playback. A preloaded body is inspected
// without being consumed. A live stream, unsupported container or probe error
// leaves media unseekable.
func (f *Fetch) ProbeMedia(ctx context.Context, rawURL, auth string) (MediaProbe, error) {
	if strings.ContainsAny(auth, "\r\n") {
		return MediaProbe{}, errors.New("media: invalid authorization header")
	}
	initial, err := url.Parse(rawURL)
	if err != nil || (initial.Scheme != "http" && initial.Scheme != "https") || initial.Hostname() == "" || initial.User != nil || strings.ContainsAny(initial.Host, "\r\n") || strings.ContainsAny(initial.RequestURI(), "\r\n") {
		return MediaProbe{}, errors.New("media: invalid URL")
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return f.probeURL(ctx, initial, rawURL, auth, 0)
}

func (f *Fetch) probeURL(ctx context.Context, initial *url.URL, rawURL, auth string, depth int) (MediaProbe, error) {
	s := f.peekPreload(rawURL, auth)
	if s == nil {
		var err error
		s, err = f.openStream(ctx, rawURL, auth)
		if err != nil {
			return MediaProbe{}, err
		}
	}
	defer s.Close()
	ct, params, _ := mime.ParseMediaType(s.contentType)
	ct = strings.ToLower(strings.TrimSpace(ct))
	base := s.url
	if base == nil {
		base = initial
	}
	if strings.Contains(ct, "mpegurl") || hasHLSName(base) {
		body, err := io.ReadAll(io.LimitReader(s.body, probePlaylistLimit+1))
		if err != nil {
			return MediaProbe{}, err
		}
		if len(body) > probePlaylistLimit {
			return MediaProbe{}, unsupportedf("HLS playlist too large")
		}
		return f.parseProbeHLS(ctx, initial, base, auth, depth, body)
	}
	switch {
	case ct == "text/html" || ct == "application/xhtml+xml":
		return MediaProbe{}, unsupportedf("the body is HTML, which this build cannot decode")
	case ct == "audio/l16":
		return probeL16(s.length, params), nil
	case probeUnsupportedType(ct):
		return MediaProbe{}, unsupportedf("unsupported %s media", ct)
	}
	limit := probePrefixLimit
	switch {
	case strings.HasPrefix(ct, "text/") || strings.Contains(ct, "html") || strings.Contains(ct, "xml"):
		limit = probeHTMLPrefix
	case ct == "audio/flac" || ct == "audio/ogg" || strings.Contains(ct, "opus") || ct == "audio/mpeg" || ct == "audio/mp3" || ct == "audio/aac":
		limit = probeStreamPrefix
	}
	prefix, err := io.ReadAll(io.LimitReader(s.body, int64(limit)))
	if err != nil {
		return MediaProbe{}, err
	}
	if probeHLSBody(prefix) {
		rest, err := io.ReadAll(io.LimitReader(s.body, int64(probePlaylistLimit)))
		if err != nil {
			return MediaProbe{}, err
		}
		body := append(prefix, rest...)
		if len(body) > probePlaylistLimit {
			return MediaProbe{}, unsupportedf("HLS playlist too large")
		}
		return f.parseProbeHLS(ctx, initial, base, auth, depth, body)
	}
	return classifyProbe(s.length, ct, prefix)
}

func (f *Fetch) parseProbeHLS(ctx context.Context, initial *url.URL, base *url.URL, auth string, depth int, body []byte) (MediaProbe, error) {
	if isHTMLPrefix(body) {
		return MediaProbe{}, unsupportedf("the body is HTML, which this build cannot decode")
	}
	p, err := parseHLS(base, body)
	if err != nil {
		return MediaProbe{}, err
	}
	if p.variant != nil {
		if depth >= 4 {
			return MediaProbe{}, unsupportedf("HLS playlist nesting too deep")
		}
		nextAuth := ""
		if sameOrigin(initial, p.variant) {
			nextAuth = auth
		}
		return f.probeURL(ctx, initial, p.variant.String(), nextAuth, depth+1)
	}
	if !p.end || p.duration <= 0 {
		return MediaProbe{Seekable: false}, nil
	}
	return MediaProbe{Seekable: true, Duration: p.duration}, nil
}

func (f *Fetch) peekPreload(rawURL, auth string) *mediaStream {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.preloads {
		if p.url == rawURL && p.auth == auth {
			return &mediaStream{body: bytes.NewReader(p.body), contentType: p.contentType, url: p.finalURL, auth: p.finalAuth, length: int64(len(p.body))}
		}
	}
	return nil
}

func probeL16(length int64, params map[string]string) MediaProbe {
	if length <= 0 {
		return MediaProbe{}
	}
	rate := intParam(params["rate"], 8000)
	channels := intParam(params["channels"], 1)
	if rate < 8000 || channels < 1 || channels > 2 {
		return MediaProbe{}
	}
	duration := time.Duration(length) * time.Second / time.Duration(rate*channels*2)
	return MediaProbe{Seekable: duration > 0, Duration: duration}
}

func classifyProbe(length int64, ct string, prefix []byte) (MediaProbe, error) {
	if isHTMLPrefix(prefix) {
		return MediaProbe{}, unsupportedf("the body is HTML, which this build cannot decode")
	}
	if isMP4(prefix) || isWebM(prefix) || probeUnsupportedType(ct) {
		return MediaProbe{}, unsupportedf("unsupported media container")
	}
	if len(prefix) == 0 {
		return MediaProbe{}, unsupportedf("empty media body")
	}
	if length < 0 {
		length = 0
	}
	if len(prefix) >= 4 && (string(prefix[:4]) == "RIFF" || string(prefix[:4]) == "RF64") {
		if duration := wavDurationMS(prefix, uint64(length)); duration > 0 {
			return MediaProbe{Seekable: true, Duration: time.Duration(duration) * time.Millisecond}, nil
		}
		return MediaProbe{}, nil
	}
	if len(prefix) >= 4 && string(prefix[:4]) == "fLaC" {
		if duration := flacDurationMS(prefix); duration > 0 {
			return MediaProbe{Seekable: true, Duration: time.Duration(duration) * time.Millisecond}, nil
		}
		return MediaProbe{}, nil
	}
	direct := false
	switch {
	case len(prefix) >= 4 && string(prefix[:4]) == "OggS":
		direct = true
	case len(prefix) >= 3 && string(prefix[:3]) == "ID3":
		direct = true
	case len(prefix) >= 2 && prefix[0] == 0xff && prefix[1]&0xf6 == 0xf0:
		direct = true
	case len(prefix) >= 2 && prefix[0] == 0xff && prefix[1]&0xe0 == 0xe0:
		direct = true
	case ct == "audio/ogg" || strings.Contains(ct, "opus") || ct == "audio/mpeg" || ct == "audio/mp3" || ct == "audio/aac":
		direct = true
	}
	if direct && length > 0 {
		return MediaProbe{Seekable: true}, nil
	}
	return MediaProbe{}, nil
}

func probeUnsupportedType(ct string) bool {
	for _, marker := range []string{"text/html", "application/xhtml", "video/mp4", "audio/mp4", "m4a", "video/webm", "audio/webm"} {
		if strings.Contains(ct, marker) {
			return true
		}
	}
	return false
}

func hasHLSName(u *url.URL) bool {
	if u == nil {
		return false
	}
	path := strings.ToLower(u.Path)
	return strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u")
}

func probeHLSBody(prefix []byte) bool {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(prefix, []byte("\xef\xbb\xbf")))
	return bytes.HasPrefix(trimmed, []byte("#EXT"))
}

func probeHeaderLength(headers map[string]string) int64 {
	if value := headerValue(headers, "content-length"); value != "" {
		if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	if value := headerValue(headers, "content-range"); value != "" {
		if _, total, ok := strings.Cut(value, "/"); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func wavDurationMS(prefix []byte, totalSize uint64) uint64 {
	if len(prefix) < 12 || (string(prefix[:4]) != "RIFF" && string(prefix[:4]) != "RF64") || string(prefix[8:12]) != "WAVE" {
		return 0
	}
	rf64 := string(prefix[:4]) == "RF64"
	var byteRate, dataSize, rf64Data, dataOffset uint64
	var haveFmt, haveData, haveDS64 bool
	for offset := 12; offset+8 <= len(prefix); {
		id := string(prefix[offset : offset+4])
		size := uint64(binary.LittleEndian.Uint32(prefix[offset+4 : offset+8]))
		offset += 8
		if id == "data" {
			if !haveFmt {
				return 0
			}
			dataSize = size
			dataOffset = uint64(offset)
			haveData = true
			if rf64 && size == 0xffffffff {
				if !haveDS64 {
					return 0
				}
				dataSize = rf64Data
			}
			break
		}
		if size > uint64(len(prefix)-offset) {
			return 0
		}
		chunk := prefix[offset : offset+int(size)]
		switch id {
		case "ds64":
			if len(chunk) < 28 {
				return 0
			}
			rf64Data = binary.LittleEndian.Uint64(chunk[8:16])
			haveDS64 = true
		case "fmt ":
			if len(chunk) < 16 {
				return 0
			}
			byteRate = uint64(binary.LittleEndian.Uint32(chunk[8:12]))
			haveFmt = true
		}
		offset += int(size)
		if size%2 == 1 {
			offset++
		}
	}
	if !haveData || byteRate == 0 {
		return 0
	}
	if dataSize == 0xffffffff {
		if totalSize <= dataOffset {
			return 0
		}
		dataSize = totalSize - dataOffset
	}
	if totalSize > 0 {
		if totalSize < dataOffset {
			return 0
		}
		if dataSize > totalSize-dataOffset {
			dataSize = totalSize - dataOffset
		}
	}
	return dataSize * 1000 / byteRate
}

func flacDurationMS(prefix []byte) uint64 {
	if len(prefix) < 8+34 || string(prefix[:4]) != "fLaC" {
		return 0
	}
	blockType := prefix[4] & 0x7f
	length := int(prefix[5])<<16 | int(prefix[6])<<8 | int(prefix[7])
	if blockType != 0 || length < 34 {
		return 0
	}
	b := prefix[8:]
	sampleRate := uint32(b[10])<<12 | uint32(b[11])<<4 | uint32(b[12])>>4
	if sampleRate == 0 {
		return 0
	}
	total := uint64(b[13]&0x0f)<<32 | uint64(b[14])<<24 | uint64(b[15])<<16 | uint64(b[16])<<8 | uint64(b[17])
	if total == 0 {
		return 0
	}
	return total * 1000 / uint64(sampleRate)
}
