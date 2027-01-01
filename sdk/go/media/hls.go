package media

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type hlsSegment struct {
	url      *url.URL
	sequence int64
}
type hlsPlaylist struct {
	segments []hlsSegment
	variant  *url.URL
	end      bool
	delay    time.Duration
	duration time.Duration
}

func parseHLS(base *url.URL, data []byte) (hlsPlaylist, error) {
	var p hlsPlaylist
	p.delay = 3 * time.Second
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 4096), 65536)
	if isHTMLPrefix(data) {
		return p, unsupportedf("the body is HTML, not an HLS playlist")
	}
	if !scanner.Scan() || strings.TrimSpace(scanner.Text()) != "#EXTM3U" {
		return p, unsupportedf("invalid HLS playlist")
	}
	var seq int64
	var seconds float64
	variant := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			variant = true
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
			n, err := strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64)
			if err != nil || n < 0 {
				return p, errors.New("media: invalid HLS sequence")
			}
			seq = n
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-TARGETDURATION:") {
			n, err := strconv.ParseFloat(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"), 64)
			if err == nil && n >= 1 && n <= 120 {
				p.delay = time.Duration(n * float64(time.Second) / 2)
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-KEY:") && !strings.Contains(line, "METHOD=NONE") {
			return p, unsupportedf("encrypted HLS is unsupported")
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") || strings.HasPrefix(line, "#EXT-X-BYTERANGE:") {
			return p, unsupportedf("fMP4 HLS initialization maps and byte ranges are unsupported")
		}
		if line == "#EXT-X-ENDLIST" {
			p.end = true
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			value := strings.TrimPrefix(line, "#EXTINF:")
			if comma := strings.IndexByte(value, ','); comma >= 0 {
				value = value[:comma]
			}
			if n, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && n > 0 && !math.IsNaN(n) && !math.IsInf(n, 0) {
				seconds += n
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		u, err := base.Parse(line)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return p, errors.New("media: invalid HLS URL")
		}
		if variant {
			if p.variant == nil {
				p.variant = u
			}
			variant = false
			continue
		}
		if len(p.segments) >= 10000 {
			return p, unsupportedf("HLS playlist too large")
		}
		p.segments = append(p.segments, hlsSegment{u, seq})
		seq++
	}
	if err := scanner.Err(); err != nil {
		return p, err
	}
	p.duration = time.Duration(math.Round(seconds*1000)) * time.Millisecond
	return p, nil
}

type hlsReader struct {
	ctx      context.Context
	f        *Fetch
	playlist *url.URL
	origin   *url.URL
	auth     string
	queue    []hlsSegment
	active   *mediaStream
	last     int64
	seen     bool
	end      bool
	delay    time.Duration
}

func (r *hlsReader) Read(b []byte) (int, error) {
	for {
		if r.active != nil {
			n, err := r.active.body.Read(b)
			if n > 0 {
				return n, nil
			}
			if err != io.EOF {
				return n, err
			}
			r.active.Close()
			r.active = nil
		}
		if len(r.queue) > 0 {
			seg := r.queue[0]
			r.queue = r.queue[1:]
			auth := ""
			if sameOrigin(r.origin, seg.url) {
				auth = r.auth
			}
			s, err := r.f.openStream(r.ctx, seg.url.String(), auth)
			if err != nil {
				return 0, err
			}
			r.active = s
			r.last = seg.sequence
			r.seen = true
			continue
		}
		if r.end {
			return 0, io.EOF
		}
		timer := time.NewTimer(r.delay)
		select {
		case <-r.ctx.Done():
			timer.Stop()
			return 0, r.ctx.Err()
		case <-timer.C:
		}
		auth := ""
		if sameOrigin(r.origin, r.playlist) {
			auth = r.auth
		}
		s, err := r.f.openStream(r.ctx, r.playlist.String(), auth)
		if err != nil {
			return 0, err
		}
		body, err := io.ReadAll(io.LimitReader(s.body, 1<<20+1))
		s.Close()
		if err != nil {
			return 0, err
		}
		if len(body) > 1<<20 {
			return 0, unsupportedf("HLS playlist too large")
		}
		p, err := parseHLS(r.playlist, body)
		if err != nil {
			return 0, err
		}
		r.delay = p.delay
		r.end = p.end
		for _, seg := range p.segments {
			if !r.seen || seg.sequence > r.last {
				r.queue = append(r.queue, seg)
			}
		}
	}
}
func (r *hlsReader) Close() {
	if r.active != nil {
		r.active.Close()
	}
}

func (f *Fetch) streamHLS(ctx context.Context, s *mediaStream, body io.Reader, auth string, emit func([]byte) error) error {
	origin := s.url
	current := s.url
	for depth := 0; depth < 4; depth++ {
		data, err := io.ReadAll(io.LimitReader(body, 1<<20+1))
		if err != nil {
			return err
		}
		if len(data) > 1<<20 {
			return unsupportedf("HLS playlist too large")
		}
		p, err := parseHLS(current, data)
		if err != nil {
			return err
		}
		if p.variant != nil {
			a := ""
			if sameOrigin(origin, p.variant) {
				a = auth
			}
			next, err := f.openStream(ctx, p.variant.String(), a)
			if err != nil {
				return err
			}
			defer next.Close()
			current = next.url
			if a != "" && next.auth == "" {
				auth = ""
			}
			body = next.body
			continue
		}
		r := &hlsReader{ctx: ctx, f: f, playlist: current, origin: origin, auth: auth, queue: p.segments, end: p.end, delay: p.delay}
		defer r.Close()
		fake := &mediaStream{body: r, url: current}
		return f.decodeStream(ctx, fake, "", emit)
	}
	return unsupportedf("HLS playlist nesting too deep")
}
