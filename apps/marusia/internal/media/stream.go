package media

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"strconv"
	"strings"
	"time"

	"capsulad/apps/marusia/internal/redact"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/codec"
	mp3 "github.com/hajimehoshi/go-mp3"
)

type streamReader struct {
	ctx  context.Context
	conn *capsulad.TCPStream
}

func (r streamReader) Read(p []byte) (int, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	defer cancel()
	return r.conn.Read(ctx, p)
}

type mediaStream struct {
	body        io.Reader
	conn        *capsulad.TCPStream
	contentType string
	url         *url.URL
	auth        string
}

func (s *mediaStream) Close() error {
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

func streamLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	if err != nil {
		return "", err
	}
	if len(line) > 8192 || len(line) < 2 || line[len(line)-2] != '\r' {
		return "", errors.New("media: invalid HTTP line")
	}
	return string(line[:len(line)-2]), nil
}

type chunkReader struct {
	r               *bufio.Reader
	left            int64
	delimiter, done bool
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.done {
		return 0, io.EOF
	}
	if c.left == 0 {
		if c.delimiter {
			var b [2]byte
			if _, err := io.ReadFull(c.r, b[:]); err != nil {
				return 0, err
			}
			if b != [2]byte{'\r', '\n'} {
				return 0, errors.New("media: invalid chunk delimiter")
			}
		}
		line, err := streamLine(c.r)
		if err != nil {
			return 0, err
		}
		size, _, _ := strings.Cut(line, ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil || n < 0 {
			return 0, errors.New("media: invalid chunk length")
		}
		if n == 0 {
			for count := 0; count < 64; count++ {
				line, err = streamLine(c.r)
				if err != nil {
					return 0, err
				}
				if line == "" {
					c.done = true
					return 0, io.EOF
				}
			}
			return 0, errors.New("media: excessive trailers")
		}
		c.left = n
		c.delimiter = true
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

type exactStream struct {
	r    io.Reader
	left int64
}

func (r *exactStream) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.r.Read(p)
	r.left -= int64(n)
	if err == io.EOF && r.left > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func (f *Fetch) openStream(ctx context.Context, rawURL, auth string) (*mediaStream, error) {
	initial, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("media: invalid URL")
	}
	u := initial
	for redirects := 0; redirects <= 4; redirects++ {
		if (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(u.Host, "\r\n") || strings.ContainsAny(auth, "\r\n") {
			return nil, errors.New("media: invalid URL or authorization")
		}
		if f.Transport != nil {
			body, ct, err := f.FetchMedia(ctx, u.String(), auth)
			if err != nil {
				return nil, err
			}
			return &mediaStream{body: bytes.NewReader(body), contentType: ct, url: u, auth: auth}, nil
		}
		port := 80
		if u.Scheme == "https" {
			port = 443
		}
		if u.Port() != "" {
			port, err = strconv.Atoi(u.Port())
			if err != nil || port < 1 || port > 65535 {
				return nil, errors.New("media: invalid port")
			}
		}
		dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		conn, err := capsulad.OpenTCP(dialCtx, capsulad.FromEnv(), u.Hostname(), uint16(port), capsulad.TCPOptions{TLS: u.Scheme == "https", Roots: "system", ServerName: u.Hostname()})
		cancel()
		if err != nil {
			return nil, fetchError(u.String(), err)
		}
		path := u.RequestURI()
		if path == "" {
			path = "/"
		}
		if strings.ContainsAny(path, "\r\n") {
			conn.Close()
			return nil, errors.New("media: invalid path")
		}
		req := "GET " + path + " HTTP/1.1\r\nHost: " + u.Host + "\r\nUser-Agent: voice-agent/1\r\nAccept-Encoding: identity\r\nConnection: close\r\n"
		if auth != "" && sameOrigin(initial, u) {
			req += "Authorization: " + auth + "\r\n"
		}
		req += "\r\n"
		data := []byte(req)
		for len(data) > 0 {
			n, e := conn.Write(ctx, data)
			if e != nil {
				conn.Close()
				return nil, fetchError(u.String(), e)
			}
			if n <= 0 {
				conn.Close()
				return nil, io.ErrShortWrite
			}
			data = data[n:]
		}
		br := bufio.NewReaderSize(streamReader{ctx, conn}, 8192)
		line, e := streamLine(br)
		if e != nil {
			conn.Close()
			return nil, e
		}
		parts := strings.Fields(line)
		if len(parts) < 2 || (parts[0] != "HTTP/1.1" && parts[0] != "HTTP/1.0") {
			conn.Close()
			return nil, errors.New("media: invalid HTTP response")
		}
		status, e := strconv.Atoi(parts[1])
		if e != nil {
			conn.Close()
			return nil, errors.New("media: invalid HTTP status")
		}
		headers := map[string]string{}
		total := 0
		for {
			line, e = streamLine(br)
			if e != nil {
				conn.Close()
				return nil, e
			}
			total += len(line) + 2
			if total > 32768 {
				conn.Close()
				return nil, errors.New("media: headers too large")
			}
			if line == "" {
				break
			}
			name, value, ok := strings.Cut(line, ":")
			name = strings.ToLower(strings.TrimSpace(name))
			value = strings.TrimSpace(value)
			if !ok || name == "" {
				conn.Close()
				return nil, errors.New("media: invalid HTTP header")
			}
			if old, ok := headers[name]; ok {
				switch name {
				case "content-length":
					if old == value {
						continue
					}
				case "transfer-encoding", "content-encoding", "content-type", "location":
				default:
					continue
				}
				conn.Close()
				return nil, errors.New("media: duplicate HTTP header")
			}
			headers[name] = value
		}
		if status >= 300 && status < 400 && headers["location"] != "" {
			next, e := u.Parse(headers["location"])
			conn.Close()
			if e != nil {
				return nil, errors.New("media: invalid redirect")
			}
			u = next
			continue
		}
		if status < 200 || status >= 300 {
			conn.Close()
			return nil, &HTTPStatusError{URL: redact.URL(u.String()), StatusCode: status}
		}
		if enc := headers["content-encoding"]; enc != "" && !strings.EqualFold(enc, "identity") {
			conn.Close()
			return nil, errors.New("media: unsupported content encoding")
		}
		var body io.Reader = br
		if te := headers["transfer-encoding"]; te != "" {
			if !strings.EqualFold(te, "chunked") || headers["content-length"] != "" {
				conn.Close()
				return nil, errors.New("media: unsupported HTTP framing")
			}
			body = &chunkReader{r: br}
		} else if length := headers["content-length"]; length != "" {
			n, e := strconv.ParseInt(length, 10, 64)
			if e != nil || n < 0 {
				conn.Close()
				return nil, errors.New("media: invalid content length")
			}
			body = &exactStream{r: br, left: n}
		}
		effectiveAuth := ""
		if sameOrigin(initial, u) {
			effectiveAuth = auth
		}
		return &mediaStream{body: body, conn: conn, contentType: headers["content-type"], url: u, auth: effectiveAuth}, nil
	}
	return nil, errors.New("media: too many redirects")
}

func (f *Fetch) StreamMedia(ctx context.Context, rawURL, auth string, emit func([]byte) error) error {
	if emit == nil {
		return errors.New("media: nil PCM callback")
	}
	s := f.takePreload(rawURL, auth)
	if s == nil {
		var err error
		s, err = f.openStream(ctx, rawURL, auth)
		if err != nil {
			return err
		}
	}
	defer s.Close()
	return f.decodeStream(ctx, s, s.auth, emit)
}

func (f *Fetch) decodeStream(ctx context.Context, s *mediaStream, auth string, emit func([]byte) error) error {
	br := bufio.NewReaderSize(s.body, 8192)
	prefix, err := br.Peek(4)
	if err != nil && len(prefix) == 0 {
		return err
	}
	ct, params, _ := mime.ParseMediaType(s.contentType)
	ct = strings.ToLower(ct)
	if string(prefix) == "#EXT" || strings.Contains(ct, "mpegurl") {
		return f.streamHLS(ctx, s, br, auth, emit)
	}
	if string(prefix) == "OggS" {
		return streamOggOpus(br, emit)
	}
	if string(prefix) == "RIFF" || string(prefix) == "RF64" {
		return streamWAV(br, emit)
	}
	if string(prefix) == "fLaC" {
		return codec.StreamFLAC(br, MaxBody, codecResampler, emit)
	}
	if ct == "audio/l16" {
		rate := intParam(params["rate"], 8000)
		channels := intParam(params["channels"], 1)
		r, e := NewMonoResampler(rate, channels)
		if e != nil {
			return e
		}
		buf := make([]byte, 8192)
		big := !strings.EqualFold(params["endianness"], "little-endian")
		var tail []byte
		for {
			n, e := br.Read(buf)
			if n > 0 {
				tail = append(tail, buf[:n]...)
				usable := len(tail) / 2 * 2
				if big {
					for i := 0; i < usable; i += 2 {
						tail[i], tail[i+1] = tail[i+1], tail[i]
					}
				}
				out := r.Process(tail[:usable])
				tail = append(tail[:0], tail[usable:]...)
				if len(out) > 0 {
					if e2 := emit(out); e2 != nil {
						return e2
					}
				}
			}
			if e == io.EOF {
				if len(tail) != 0 {
					return io.ErrUnexpectedEOF
				}
				out := r.Flush()
				if len(out) > 0 {
					return emit(out)
				}
				return nil
			}
			if e != nil {
				return e
			}
		}
	}
	if len(prefix) >= 1 && prefix[0] == 0x47 {
		return codec.DecodeAAC(&tsAACReader{src: br}, codecResampler, emit)
	}
	if len(prefix) >= 2 && prefix[0] == 0xff && prefix[1]&0xf6 == 0xf0 {
		return codec.DecodeAAC(br, codecResampler, emit)
	}
	if (len(prefix) >= 3 && string(prefix[:3]) == "ID3") || (len(prefix) >= 2 && prefix[0] == 0xff && prefix[1]&0xe0 == 0xe0) || ct == "audio/mpeg" || ct == "audio/mp3" {
		if len(prefix) >= 3 && string(prefix[:3]) == "ID3" {
			header := make([]byte, 10)
			if _, e := io.ReadFull(br, header); e != nil {
				return e
			}
			size := int(header[6]&127)<<21 | int(header[7]&127)<<14 | int(header[8]&127)<<7 | int(header[9]&127)
			if size > 65536 {
				return errors.New("media: oversized MP3 tag")
			}
			if _, e := io.CopyN(io.Discard, br, int64(size)); e != nil {
				return e
			}
		}
		dec, e := mp3.NewDecoder(br)
		if e != nil {
			return fmt.Errorf("media: MP3: %w", e)
		}
		r, e := NewMonoResampler(dec.SampleRate(), 2)
		if e != nil {
			return e
		}
		buf := make([]byte, 8192)
		for {
			n, e := dec.Read(buf)
			if n > 0 {
				out := r.Process(buf[:n])
				if len(out) > 0 {
					if e2 := emit(out); e2 != nil {
						return e2
					}
				}
			}
			if e == io.EOF {
				out := r.Flush()
				if len(out) > 0 {
					return emit(out)
				}
				return nil
			}
			if e != nil {
				return e
			}
		}
	}
	data, e := io.ReadAll(io.LimitReader(br, MaxBody+1))
	if e != nil {
		return e
	}
	if len(data) > MaxBody {
		return errors.New("media: playback body exceeds limit")
	}
	pcm, e := DecodeMedia(data, s.contentType)
	if e != nil {
		return e
	}
	if len(pcm) == 0 {
		return errors.New("media: no decoded samples")
	}
	return emit(pcm)
}
