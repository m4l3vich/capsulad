package webui

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// Decode the shipped assets independently of the HTTP handler and Vite.
func decodedDist(t *testing.T) fstest.MapFS {
	t.Helper()
	embedded := fstest.MapFS{}
	err := fs.WalkDir(distFS, distRoot, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := distFS.ReadFile(name)
		if err != nil {
			return err
		}
		served := "dist/" + strings.TrimPrefix(name, distRoot+"/")
		if strings.HasSuffix(served, ".gz") {
			served = strings.TrimSuffix(served, ".gz")
			zr, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if data, err = io.ReadAll(zr); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if _, dup := embedded[served]; dup {
			t.Fatalf("%s is embedded both compressed and plain", served)
		}
		embedded[served] = &fstest.MapFile{Data: data}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return embedded
}

func TestEmbeddedDistMatchesSource(t *testing.T) {
	if _, err := os.Stat("dist"); os.IsNotExist(err) {
		t.Skip("run make web to compare Vite output with the embedded bundle")
	}
	embedded := decodedDist(t)
	err := fs.WalkDir(os.DirFS("."), "dist", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if got := embedded[name]; got == nil || !bytes.Equal(got.Data, want) {
			t.Errorf("missing or stale embedded asset for %s; run go generate ./internal/webui", name)
		}
		delete(embedded, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range embedded {
		t.Errorf("embedded asset has no source at %s; run go generate ./internal/webui", name)
	}
}

// legacyStatic is the handler the daemon used before the bundle was embedded
// compressed: http.FileServer over the plain tree. It is the oracle for
// "served behavior is unchanged apart from the transfer encoding".
func legacyStatic(sub fs.FS) http.Handler {
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		if info, err := fs.Stat(sub, path); err == nil && !info.IsDir() {
			if strings.HasPrefix(path, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			files.ServeHTTP(w, r)
			return
		}
		index, _ := fs.ReadFile(sub, "index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}

func decodedBody(t *testing.T, rec *httptest.ResponseRecorder) []byte {
	t.Helper()
	body := rec.Body.Bytes()
	if rec.Header().Get("Content-Encoding") != "gzip" {
		return body
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip body: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip body: %v", err)
	}
	return out
}

// Every served path answers as the FileServer-based handler did — status,
// Content-Type, Cache-Control, Location, ranges and decoded bytes — for a
// client that accepts gzip and for one that does not. Compressible files go
// out gzip-encoded (with Vary) only to the client that accepts it.
func TestStaticMatchesLegacyForBothEncodings(t *testing.T) {
	var paths []string
	sub, err := fs.Sub(decodedDist(t), "dist")
	if err != nil {
		t.Fatal(err)
	}
	err = fs.WalkDir(sub, ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			paths = append(paths, "/"+name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, "/", "/index.html", "/index.html?x=1", "/applications/capsulad.clock",
		"/assets", "/assets/", "/assets/missing.js", "/../etc/passwd", "/index.html/")

	type variant struct {
		name    string
		method  string
		headers map[string]string
	}
	variants := []variant{
		{"gzip", http.MethodGet, map[string]string{"Accept-Encoding": "gzip, deflate, br"}},
		{"identity", http.MethodGet, nil},
		{"gzip refused", http.MethodGet, map[string]string{"Accept-Encoding": "gzip;q=0, identity"}},
		{"head gzip", http.MethodHead, map[string]string{"Accept-Encoding": "gzip"}},
		{"head identity", http.MethodHead, nil},
		{"range identity", http.MethodGet, map[string]string{"Range": "bytes=10-99"}},
	}
	handler := (&Server{}).static()
	legacy := legacyStatic(sub)
	gzipped := 0
	for _, p := range paths {
		for _, v := range variants {
			req := httptest.NewRequest(v.method, p, nil)
			for k, val := range v.headers {
				req.Header.Set(k, val)
			}
			got := httptest.NewRecorder()
			handler.ServeHTTP(got, req.Clone(req.Context()))
			want := httptest.NewRecorder()
			legacy.ServeHTTP(want, req.Clone(req.Context()))

			label := v.name + " " + p
			if got.Code != want.Code {
				t.Errorf("%s: status %d, want %d", label, got.Code, want.Code)
				continue
			}
			for _, h := range []string{"Content-Type", "Cache-Control", "Location", "Content-Range"} {
				if got.Header().Get(h) != want.Header().Get(h) {
					t.Errorf("%s: %s = %q, want %q", label, h, got.Header().Get(h), want.Header().Get(h))
				}
			}
			if want.Code == http.StatusMovedPermanently {
				continue
			}
			enc := got.Header().Get("Content-Encoding")
			acceptsGz := v.headers["Accept-Encoding"] != "" && !strings.Contains(v.headers["Accept-Encoding"], "q=0")
			if enc == "gzip" {
				gzipped++
				if !acceptsGz {
					t.Errorf("%s: gzip sent to a client that does not accept it", label)
				}
				if !strings.Contains(strings.Join(got.Header().Values("Vary"), ","), "Accept-Encoding") {
					t.Errorf("%s: gzip response without Vary: Accept-Encoding", label)
				}
			} else if enc != "" {
				t.Errorf("%s: Content-Encoding %q", label, enc)
			}
			if v.method == http.MethodHead {
				if got.Body.Len() != 0 {
					t.Errorf("%s: HEAD carried a body", label)
				}
				continue
			}
			if !bytes.Equal(decodedBody(t, got), want.Body.Bytes()) {
				t.Errorf("%s: decoded body differs from the original", label)
			}
			if cl := got.Header().Get("Content-Length"); cl != "" && cl != strconv.Itoa(got.Body.Len()) {
				t.Errorf("%s: Content-Length %s for a %d-byte body", label, cl, got.Body.Len())
			}
		}
	}
	if gzipped == 0 {
		t.Fatal("no response was gzip-encoded")
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / = %d", rec.Code)
	}
}

func TestAcceptsGzip(t *testing.T) {
	cases := map[string]bool{
		"":                              false,
		"identity":                      false,
		"gzip":                          true,
		"GZIP":                          true,
		"x-gzip":                        true,
		"deflate, gzip;q=0.5":           true,
		"gzip;q=0":                      false,
		"gzip; q=0.000":                 false,
		"*":                             true,
		"*;q=0":                         false,
		"br, *;q=0.1":                   true,
		"gzip;q=0, *":                   false,
		"br;q=1.0, gzip;q=0.8, *;q=0.1": true,
		"gzip;q=bogus":                  false,
	}
	for header, want := range cases {
		var values []string
		if header != "" {
			values = []string{header}
		}
		if got := acceptsGzip(values); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", header, got, want)
		}
	}
	if !acceptsGzip([]string{"br", "gzip"}) {
		t.Error("gzip in a second Accept-Encoding field was ignored")
	}
}
