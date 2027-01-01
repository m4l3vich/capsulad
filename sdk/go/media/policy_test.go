package media

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"capsulad/sdk/capsulad"
)

func TestUnsupportedContentIsSentinel(t *testing.T) {
	mp4 := []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00")
	webm := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81, 0x01}
	html := []byte("<!DOCTYPE html><html><body>sign in</body></html>")

	cases := []struct {
		name        string
		contentType string
		body        []byte
	}{
		{"html", "audio/mpeg", html},
		{"html mime", "text/html", []byte("nope")},
		{"mp4 mislabeled", "audio/mpeg", mp4},
		{"webm mislabeled", "audio/mpeg", webm},
		{"unknown", "audio/wav", []byte("not audio at all")},
		{"ogg vorbis", "audio/ogg", oggVorbisPage()},
		{"empty", "audio/wav", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &recordingTransport{response: &HTTPResponse{
				StatusCode: 200,
				Header:     map[string]string{"content-type": tc.contentType},
				Body:       tc.body,
			}}
			fetcher := &Fetch{Transport: transport}
			err := fetcher.StreamMedia(context.Background(), "https://media.example/clip", "", func([]byte) error { return nil })
			if !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("error = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

func oggVorbisPage() []byte {
	page := make([]byte, 27+1+7)
	copy(page, "OggS")
	page[4] = 0
	page[5] = 2
	page[26] = 1
	page[27] = 7
	copy(page[28:], "\x01vorbis")
	return page
}

func TestDecodeMediaMislabeledPayloads(t *testing.T) {
	for _, body := range [][]byte{
		[]byte("<!DOCTYPE html><html></html>"),
		[]byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00"),
		{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0x02, 0x03, 0x04},
	} {
		if _, err := DecodeMedia(body, "audio/l16;rate=24000"); !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("DecodeMedia(%q) error = %v", body[:4], err)
		}
	}
}

func TestUnsupportedHLSFeatures(t *testing.T) {
	cases := map[string]string{
		"encrypted": "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://media.example/key\"\n#EXTINF:2,\nhttps://media.example/seg\n#EXT-X-ENDLIST\n",
		"fmp4 map":  "#EXTM3U\n#EXT-X-MAP:URI=\"https://media.example/init.mp4\"\n#EXTINF:2,\nhttps://media.example/seg.m4s\n#EXT-X-ENDLIST\n",
		"byterange": "#EXTM3U\n#EXT-X-BYTERANGE:100@0\n#EXTINF:2,\nhttps://media.example/seg\n#EXT-X-ENDLIST\n",
	}
	for name, playlist := range cases {
		t.Run(name, func(t *testing.T) {
			transport := &recordingTransport{response: &HTTPResponse{
				StatusCode: 200,
				Header:     map[string]string{"content-type": "application/vnd.apple.mpegurl"},
				Body:       []byte(playlist),
			}}
			fetcher := &Fetch{Transport: transport}
			err := fetcher.StreamMedia(context.Background(), "https://media.example/playlist", "", func([]byte) error { return nil })
			if !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("error = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

func TestTransportFailureIsNotUnsupportedFormat(t *testing.T) {
	sinkErr := errors.New("invalid Ogg output sink")
	f := &Fetch{Transport: stubTransport{response: &HTTPResponse{StatusCode: 200, Body: wavFile(16000, 1, make([]int16, 320))}}}
	if err := f.StreamMedia(context.Background(), "https://media.example/clip", "", func([]byte) error { return sinkErr }); !errors.Is(err, sinkErr) || errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("misclassified output failure: %v", err)
	}
	transport := stubTransport{err: errors.New("connection reset by peer")}
	fetcher := &Fetch{Transport: transport}
	err := fetcher.StreamMedia(context.Background(), "https://media.example/clip", "", func([]byte) error { return nil })
	if err == nil || errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("transport error = %v, must not be unsupported", err)
	}
	status := &Fetch{Transport: stubTransport{response: &HTTPResponse{StatusCode: 503}}}
	err = status.StreamMedia(context.Background(), "https://media.example/clip", "", func([]byte) error { return nil })
	if err == nil || errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("HTTP status error = %v, must not be unsupported", err)
	}
}

func TestURLPolicyReachesEveryHLSRequestAndRejects(t *testing.T) {
	type call struct {
		url  string
		opts capsulad.TCPOptions
	}
	var calls []call
	transport := &hlsPolicyTransport{}
	fetcher := &Fetch{Transport: transport}
	fetcher.SetURLPolicy(func(u *url.URL, opts *capsulad.TCPOptions) error {
		calls = append(calls, call{url: u.String(), opts: *opts})
		if u.Hostname() != "allowed.example" {
			return errors.New("host not allowed")
		}
		opts.PublicOnly = true
		return nil
	})
	err := fetcher.StreamMedia(context.Background(), "https://allowed.example/playlist", "secret", func([]byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "host not allowed") {
		t.Fatalf("policy error = %v", err)
	}
	if len(calls) != 2 || calls[0].url != "https://allowed.example/playlist" || calls[1].url != "https://evil.example/segment" {
		t.Fatalf("policy calls = %+v", calls)
	}
	for _, c := range calls {
		if !c.opts.TLS || c.opts.Roots != "system" || c.opts.ServerName != strings.Split(strings.TrimPrefix(c.url, "https://"), "/")[0] {
			t.Fatalf("policy options = %+v for %s", c.opts, c.url)
		}
	}
	if transport.requests != 1 {
		t.Fatalf("requests = %d, blocked segment must not be retrieved", transport.requests)
	}
}

type hlsPolicyTransport struct {
	requests int
}

func (t *hlsPolicyTransport) Do(_ context.Context, req HTTPRequest, _ time.Duration) (*HTTPResponse, error) {
	t.requests++
	return &HTTPResponse{
		StatusCode: 200,
		Header:     map[string]string{"content-type": "application/vnd.apple.mpegurl"},
		Body: []byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n" +
			"https://evil.example/segment\n#EXT-X-ENDLIST\n"),
	}, nil
}

func TestURLPolicyRejectsBeforeTransportAndSanitizes(t *testing.T) {
	transport := &recordingTransport{response: &HTTPResponse{StatusCode: 200, Body: []byte("ok")}}
	fetcher := &Fetch{Transport: transport}
	policyErr := errors.New("blocked")
	const signed = "https://media.example/clip?token=secret"
	seen := ""
	fetcher.SetURLPolicy(func(u *url.URL, _ *capsulad.TCPOptions) error {
		seen = u.Hostname()
		u.Host = "mutated.example"
		return fmt.Errorf("%w: %s", policyErr, u.String())
	})
	_, err := fetcher.Fetch(context.Background(), signed)
	if !errors.Is(err, policyErr) {
		t.Fatalf("error = %v, want policy error", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("policy error leaked the signed query: %v", err)
	}
	if transport.request.URL != "" {
		t.Fatalf("transport called despite rejection: %q", transport.request.URL)
	}
	if seen != "media.example" {
		t.Fatalf("policy saw host %q", seen)
	}
}

func TestURLPolicyMutationDoesNotChangeRequestURL(t *testing.T) {
	transport := &recordingTransport{response: &HTTPResponse{StatusCode: 200, Body: []byte("ok")}}
	fetcher := &Fetch{Transport: transport}
	fetcher.SetURLPolicy(func(u *url.URL, _ *capsulad.TCPOptions) error {
		u.Host = "mutated.example"
		u.Path = "/injected"
		return nil
	})
	if _, err := fetcher.Fetch(context.Background(), "https://media.example/clip?token=1"); err != nil {
		t.Fatal(err)
	}
	if transport.request.URL != "https://media.example/clip?token=1" {
		t.Fatalf("request URL = %q", transport.request.URL)
	}
}

func TestDialTimeoutDefaults(t *testing.T) {
	fetch := NewFetch()
	if got := fetch.dialTimeout(false); got != 20*time.Second {
		t.Fatalf("default dial timeout = %v", got)
	}
	if got := fetch.dialTimeout(true); got != 4*time.Second {
		t.Fatalf("policy dial timeout = %v", got)
	}
	fetch.DialTimeout = 7 * time.Second
	if got := fetch.dialTimeout(true); got != 7*time.Second {
		t.Fatalf("override dial timeout = %v", got)
	}
}
