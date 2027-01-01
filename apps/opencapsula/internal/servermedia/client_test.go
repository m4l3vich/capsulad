package servermedia

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"capsulad/sdk/capsulad"
)

type testConn struct{ net.Conn }

func (c testConn) Read(ctx context.Context, p []byte) (int, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.SetReadDeadline(deadline)
	}
	return c.Conn.Read(p)
}
func (c testConn) Write(ctx context.Context, p []byte) (int, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.SetWriteDeadline(deadline)
	}
	return c.Conn.Write(p)
}
func testDial(ctx context.Context, _ capsulad.Env, host string, port uint16, _ capsulad.TCPOptions) (connection, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		return nil, err
	}
	return testConn{c}, nil
}
func TestOpenMedia(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxy/v1/media" || r.URL.Query().Get("q") != "a song" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.Header().Set("X-Media-Title", "A+Song")
		w.Header().Set("X-Media-Format", "s16le;rate=48000;channels=1")
		w.Header().Set("X-Media-Duration", "5")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte{1, 2, 3, 4})
	}))
	defer server.Close()
	track, err := open(context.Background(), capsulad.Env{}, "ws"+strings.TrimPrefix(server.URL, "http")+"/proxy/v1/stream", "secret", "q", "a song", time.Time{}, testDial)
	if err != nil {
		t.Fatal(err)
	}
	defer track.Close()
	b, err := io.ReadAll(track)
	if err != nil || string(b) != string([]byte{1, 2, 3, 4}) || track.Title != "A Song" || track.Duration.Seconds() != 5 {
		t.Fatalf("track %q %v %q %v", b, err, track.Title, track.Duration)
	}
}
func TestRejectRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com", http.StatusFound)
	}))
	defer server.Close()
	track, err := open(context.Background(), capsulad.Env{}, "ws"+strings.TrimPrefix(server.URL, "http")+"/stream", "secret", "q", "song", time.Time{}, testDial)
	if err == nil {
		track.Close()
		t.Fatal("redirect accepted")
	}
}

func TestChunkedFraming(t *testing.T) {
	tests := []struct {
		wire string
		want string
		bad  bool
	}{
		{"2\r\nab\r\n2\r\ncd\r\n0\r\n\r\n", "abcd", false},
		{"3\r\nab", "ab", true},
		{"1\r\naXX0\r\n\r\n", "a", true},
		{"400001\r\n", "", true},
	}
	for _, tt := range tests {
		r := &chunked{br: bufio.NewReader(strings.NewReader(tt.wire))}
		got, err := io.ReadAll(r)
		if string(got) != tt.want || (err != nil) != tt.bad {
			t.Errorf("wire %q: got %q, %v", tt.wire, got, err)
		}
	}
}

func TestTruncatedFramingIsNotCleanEOF(t *testing.T) {
	for _, r := range []io.Reader{
		&exactReader{r: strings.NewReader("ab"), left: 4},
		&chunked{br: bufio.NewReader(strings.NewReader("2\r\nab\r\n"))},
	} {
		buf := make([]byte, 8)
		_, err := io.ReadFull(r, buf)
		if err != errTruncatedBody {
			t.Fatalf("got %v, want truncated body", err)
		}
	}
}

func TestOpenMediaUsesStartupDialDeadline(t *testing.T) {
	deadline := time.Now().Add(5 * time.Second)
	_, err := open(context.Background(), capsulad.Env{}, "wss://speaker.example/v1/stream", "token", "q", "song", deadline,
		func(ctx context.Context, _ capsulad.Env, _ string, _ uint16, _ capsulad.TCPOptions) (connection, error) {
			if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
				t.Errorf("native dial deadline = %v, want %v", got, deadline)
			}
			return nil, io.EOF
		})
	if err != io.EOF {
		t.Fatalf("dial error = %v", err)
	}
}
