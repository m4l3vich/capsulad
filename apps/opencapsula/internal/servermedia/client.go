// Package servermedia reads decoded PCM from the configured OpenCapsule server.
package servermedia

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"capsulad/sdk/capsulad"
)

type connection interface {
	Read(context.Context, []byte) (int, error)
	Write(context.Context, []byte) (int, error)
	Close() error
}
type dialer func(context.Context, capsulad.Env, string, uint16, capsulad.TCPOptions) (connection, error)

type reader struct {
	ctx  context.Context
	conn connection
}

func (r reader) Read(p []byte) (int, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	defer cancel()
	return r.conn.Read(ctx, p)
}

type Track struct {
	Title    string
	Duration time.Duration
	body     io.Reader
	conn     connection
}

func (t *Track) Read(p []byte) (int, error) { return t.body.Read(p) }
func (t *Track) Close() error               { return t.conn.Close() }

// Open sends the selection only to the operator-configured origin. Redirects
// are rejected, so credentials are never forwarded to another origin.
func Open(ctx context.Context, env capsulad.Env, server, token, key, value string) (*Track, error) {
	return OpenWithCA(ctx, env, server, token, key, value, "", time.Time{})
}

func OpenWithCA(ctx context.Context, env capsulad.Env, server, token, key, value, caPEM string, deadline time.Time) (*Track, error) {
	return openWithCA(ctx, env, server, token, key, value, caPEM, deadline, func(ctx context.Context, env capsulad.Env, host string, port uint16, opts capsulad.TCPOptions) (connection, error) {
		return capsulad.OpenTCP(ctx, env, host, port, opts)
	})
}

// OpenWithDialDeadline also bounds the native DNS/TCP/TLS handshake by deadline.
// The stream's request and body still use ctx, independently of this deadline.
func OpenWithDialDeadline(ctx context.Context, env capsulad.Env, server, token, key, value string, deadline time.Time) (*Track, error) {
	return open(ctx, env, server, token, key, value, deadline, func(ctx context.Context, env capsulad.Env, host string, port uint16, opts capsulad.TCPOptions) (connection, error) {
		return capsulad.OpenTCP(ctx, env, host, port, opts)
	})
}
func open(ctx context.Context, env capsulad.Env, server, token, key, value string, deadline time.Time, dial dialer) (*Track, error) {
	return openWithCA(ctx, env, server, token, key, value, "", deadline, dial)
}

func openWithCA(ctx context.Context, env capsulad.Env, server, token, key, value, caPEM string, deadline time.Time, dial dialer) (*Track, error) {
	if key != "url" && key != "q" || value == "" || (key == "q" && len(value) > 300) {
		return nil, errors.New("invalid media selection")
	}
	if key == "url" {
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, errors.New("media URL must be HTTP(S)")
		}
	}
	u, err := url.Parse(server)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "ws" && u.Scheme != "wss") || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("invalid server origin")
	}
	port := 80
	if u.Scheme == "wss" {
		port = 443
	}
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("invalid server port")
		}
	}
	dialDeadline := time.Now().Add(10 * time.Second)
	if !deadline.IsZero() && deadline.Before(dialDeadline) {
		dialDeadline = deadline
	}
	dialCtx, cancel := context.WithDeadline(ctx, dialDeadline)
	conn, err := dial(dialCtx, env, u.Hostname(), uint16(port), capsulad.TCPOptions{TLS: u.Scheme == "wss", Roots: "system", CAPEM: []byte(caPEM), ServerName: u.Hostname()})
	cancel()
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q := url.Values{key: []string{value}}
	path := ""
	if streamPath := strings.TrimRight(u.EscapedPath(), "/"); strings.HasSuffix(streamPath, "/v1/stream") {
		path = strings.TrimSuffix(streamPath, "/v1/stream")
	}
	path += "/v1/media"
	req := "GET " + path + "?" + q.Encode() + " HTTP/1.1\r\nHost: " + u.Host + "\r\nAccept-Encoding: identity\r\nConnection: close\r\n"
	if token != "" {
		req += "Authorization: Bearer " + token + "\r\n"
	}
	req += "\r\n"
	wctx, wc := context.WithTimeout(ctx, 10*time.Second)
	defer wc()
	p := []byte(req)
	for len(p) > 0 {
		n, e := conn.Write(wctx, p)
		if e != nil {
			return nil, e
		}
		if n <= 0 {
			return nil, io.ErrShortWrite
		}
		p = p[n:]
	}
	br := bufio.NewReaderSize(reader{ctx, conn}, 8192)
	line, err := readLine(br, 8192)
	if err != nil {
		return nil, err
	}
	parts := strings.Fields(line)
	if len(parts) < 2 || (parts[0] != "HTTP/1.1" && parts[0] != "HTTP/1.0") || parts[1] != "200" {
		return nil, errors.New("media server refused request")
	}
	headers := make(map[string]string)
	remaining := 16384
	for {
		line, err = readLine(br, remaining)
		if err != nil {
			return nil, err
		}
		remaining -= len(line) + 2
		if line == "" {
			break
		}
		name, val, found := strings.Cut(line, ":")
		if !found || name == "" {
			return nil, errors.New("invalid media header")
		}
		name = strings.ToLower(strings.TrimSpace(name))
		val = strings.TrimSpace(val)
		if previous, exists := headers[name]; exists {
			switch name {
			case "content-length":
				if previous != val {
					return nil, errors.New("conflicting media content length")
				}
			case "transfer-encoding", "content-encoding", "x-media-format", "x-media-title", "x-media-duration":
				return nil, errors.New("duplicate media header")
			default:
				headers[name] = previous + ", " + val
			}
		} else {
			headers[name] = val
		}
	}
	if f := headers["x-media-format"]; f != "" && f != "s16le;rate=48000;channels=1" {
		return nil, errors.New("unsupported media format")
	}
	if enc := headers["content-encoding"]; enc != "" && !strings.EqualFold(enc, "identity") {
		return nil, errors.New("unsupported media content encoding")
	}
	var body io.Reader = br
	if te := headers["transfer-encoding"]; te != "" {
		if !strings.EqualFold(te, "chunked") || headers["content-length"] != "" {
			return nil, errors.New("unsupported media framing")
		}
		body = &chunked{br: br}
	} else if length := headers["content-length"]; length != "" {
		n, e := strconv.ParseInt(length, 10, 64)
		if e != nil || n < 0 {
			return nil, errors.New("invalid media length")
		}
		body = &exactReader{r: br, left: n}
	}
	title, _ := url.QueryUnescape(headers["x-media-title"])
	seconds, _ := strconv.ParseInt(headers["x-media-duration"], 10, 32)
	if seconds < 0 {
		seconds = 0
	}
	ok = true
	return &Track{Title: title, Duration: time.Duration(seconds) * time.Second, body: body, conn: conn}, nil
}

func readLine(br *bufio.Reader, limit int) (string, error) {
	if limit < 2 {
		return "", errors.New("media headers too large")
	}
	b, err := br.ReadSlice('\n')
	if err != nil {
		return "", err
	}
	if len(b) > limit || len(b) < 2 || b[len(b)-2] != '\r' {
		return "", errors.New("invalid media line")
	}
	return string(b[:len(b)-2]), nil
}

var errTruncatedBody = errors.New("truncated media body")

type exactReader struct {
	r    io.Reader
	left int64
}

func (r *exactReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.r.Read(p)
	r.left -= int64(n)
	if err == io.EOF && r.left > 0 {
		err = errTruncatedBody
	}
	return n, err
}

type chunked struct {
	br             *bufio.Reader
	left           int64
	needCRLF, done bool
}

func (c *chunked) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.done {
		return 0, io.EOF
	}
	if c.left == 0 {
		if c.needCRLF {
			var b [2]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return 0, errTruncatedBody
			}
			if b != [2]byte{'\r', '\n'} {
				return 0, errors.New("invalid chunk delimiter")
			}
		}
		line, err := readLine(c.br, 8192)
		if err == io.EOF {
			return 0, errTruncatedBody
		}
		if err != nil {
			return 0, err
		}
		size, _, _ := strings.Cut(line, ";")
		n, err := strconv.ParseUint(strings.TrimSpace(size), 16, 32)
		if err != nil || n > 4<<20 {
			return 0, errors.New("invalid chunk size")
		}
		if n == 0 {
			remaining := 16384
			for {
				line, err = readLine(c.br, remaining)
				if err == io.EOF {
					return 0, errTruncatedBody
				}
				if err != nil {
					return 0, err
				}
				remaining -= len(line) + 2
				if line == "" {
					break
				}
			}
			c.done = true
			return 0, io.EOF
		}
		c.left = int64(n)
		c.needCRLF = true
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.br.Read(p)
	c.left -= int64(n)
	if err == io.EOF {
		err = errTruncatedBody
	}
	return n, err
}
