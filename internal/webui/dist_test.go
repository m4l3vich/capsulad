package webui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
)

// sourceDist is the checked-in Vite bundle (dist/). The daemon embeds the
// compressed copy in distgz/; TestEmbeddedDistMatchesSource proves the two
// are byte-identical once decoded, so these checks hold for what ships.
var sourceDist = os.DirFS(".")

// The SPA ships a generated subset of Material Symbols Rounded. Guard the
// embedded tree against reintroducing a full family (the bundle previously
// carried rounded, outlined and sharp, 13 MB total) or a stale CSS/hash pair.
func TestEmbeddedDistShipsOneIconSubset(t *testing.T) {
	fonts, err := fs.Glob(sourceDist, "dist/assets/*.woff2")
	if err != nil {
		t.Fatal(err)
	}
	if len(fonts) != 1 {
		t.Fatalf("embedded dist has %d woff2 fonts, want 1: %v", len(fonts), fonts)
	}
	if !strings.Contains(fonts[0], "material-symbols-rounded-subset") {
		t.Fatalf("unexpected icon font %q", fonts[0])
	}
	info, err := fs.Stat(sourceDist, fonts[0])
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 64*1024 {
		t.Fatalf("icon subset is %d bytes, want at most 64 KiB", info.Size())
	}

	styles, err := fs.Glob(sourceDist, "dist/assets/index-*.css")
	if err != nil {
		t.Fatal(err)
	}
	if len(styles) == 0 {
		t.Fatal("embedded dist has no stylesheets")
	}
	referenced := false
	for _, style := range styles {
		css, err := fs.ReadFile(sourceDist, style)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(css), path.Base(fonts[0])) {
			referenced = true
			break
		}
	}
	if !referenced {
		t.Fatalf("no stylesheet references the emitted font %s", path.Base(fonts[0]))
	}

	err = fs.WalkDir(sourceDist, "dist", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(sourceDist, name)
		if err != nil {
			return err
		}
		text := string(data)
		if strings.Contains(text, "material-symbols-outlined") || strings.Contains(text, "material-symbols-sharp") {
			t.Errorf("%s references an unused icon family", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The embedded dist must ship and serve the full third-party license texts
// and reference each one in THIRD-PARTY.md.
func TestEmbeddedDistServesLicenses(t *testing.T) {
	notice, err := fs.ReadFile(sourceDist, "dist/THIRD-PARTY.md")
	if err != nil {
		t.Fatalf("embedded dist has no third-party notice: %v", err)
	}
	handler := (&Server{}).static()
	cases := []struct {
		file       string
		licenseHas []string
		noticeHas  []string
	}{
		{
			file:       "LICENSE-material-symbols.txt",
			licenseHas: []string{"Apache License", "Version 2.0"},
			noticeHas:  []string{"Material Symbols Rounded", "Apache License 2.0", "LICENSE-material-symbols.txt"},
		},
		{
			file:       "LICENSE-tailwindcss.txt",
			licenseHas: []string{"MIT License", "Permission is hereby granted", `THE SOFTWARE IS PROVIDED "AS IS"`},
			noticeHas:  []string{"Tailwind CSS", "LICENSE-tailwindcss.txt"},
		},
		{
			file:       "LICENSE-daisyui.txt",
			licenseHas: []string{"MIT License", "Permission is hereby granted", `THE SOFTWARE IS PROVIDED "AS IS"`},
			noticeHas:  []string{"daisyUI", "LICENSE-daisyui.txt"},
		},
	}
	for _, tc := range cases {
		text, err := fs.ReadFile(sourceDist, "dist/"+tc.file)
		if err != nil {
			t.Fatalf("embedded dist has no %s: %v", tc.file, err)
		}
		for _, want := range tc.licenseHas {
			if !strings.Contains(string(text), want) {
				t.Errorf("%s does not contain %q", tc.file, want)
			}
		}
		for _, want := range tc.noticeHas {
			if !strings.Contains(string(notice), want) {
				t.Errorf("THIRD-PARTY.md does not mention %q", want)
			}
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/"+tc.file, nil))
		if recorder.Code != http.StatusOK || recorder.Body.String() != string(text) {
			t.Fatalf("GET /%s = %d, served copy differs", tc.file, recorder.Code)
		}
	}
}
