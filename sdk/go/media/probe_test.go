package media

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

type countingTransport struct {
	response *HTTPResponse
	requests int
}

func (t *countingTransport) Do(context.Context, HTTPRequest, time.Duration) (*HTTPResponse, error) {
	t.requests++
	return t.response, nil
}

func TestProbeMediaUsesPreloadWithoutStealing(t *testing.T) {
	body := wavFile(16000, 1, make([]int16, 3200))
	transport := &countingTransport{response: &HTTPResponse{
		StatusCode: 200,
		Header:     map[string]string{"content-type": "audio/wav"},
		Body:       body,
	}}
	fetch := &Fetch{Transport: transport}
	if err := fetch.Preload(context.Background(), "https://media.example/clip.wav", ""); err != nil {
		t.Fatal(err)
	}
	probe, err := fetch.ProbeMedia(context.Background(), "https://media.example/clip.wav", "")
	if err != nil || !probe.Seekable || probe.Duration != 200*time.Millisecond {
		t.Fatalf("probe = %+v, %v", probe, err)
	}
	if transport.requests != 1 {
		t.Fatalf("probe requests = %d, want preloaded body", transport.requests)
	}
	var output []byte
	if err := fetch.StreamMedia(context.Background(), "https://media.example/clip.wav", "", func(p []byte) error {
		output = append(output, p...)
		return nil
	}); err != nil || len(output) == 0 {
		t.Fatalf("playback output=%d error=%v", len(output), err)
	}
	if transport.requests != 1 {
		t.Fatalf("preload was consumed by probe: requests=%d", transport.requests)
	}
}

func TestProbeMediaRedirectDropsAuthorization(t *testing.T) {
	if os.Getenv("CAPSULAD_LIBRARY") == "" {
		t.Skip("set CAPSULAD_LIBRARY for native loopback media")
	}
	body := wavFile(16000, 1, make([]int16, 1600))
	var mu sync.Mutex
	var originAuth, cdnAuth string
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cdnAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(body)
	}))
	defer cdn.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		originAuth = r.Header.Get("Authorization")
		mu.Unlock()
		http.Redirect(w, r, cdn.URL+"/clip.wav", http.StatusFound)
	}))
	defer origin.Close()
	probe, err := NewFetch().ProbeMedia(context.Background(), origin.URL+"/start.wav", "Bearer secret")
	if err != nil || !probe.Seekable || probe.Duration != 100*time.Millisecond {
		t.Fatalf("probe = %+v, %v", probe, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if originAuth != "Bearer secret" || cdnAuth != "" {
		t.Fatalf("authorization origin=%q cdn=%q", originAuth, cdnAuth)
	}
}
