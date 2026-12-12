package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestDigestMatchesWriteAndExtractedTree(t *testing.T) {
	dir := packageDir(t)
	archivePath := filepath.Join(t.TempDir(), "pkg.tar.gz")
	if err := Write(dir, archivePath); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256Hex(data)
	original, err := Digest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if original != want {
		t.Fatalf("Digest = %s, want the Write output %s", original, want)
	}
	pkg, err := Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()
	// An installed package is this extracted, immutable tree; its canonical
	// digest must identify the released archive byte-for-byte.
	extracted, err := Digest(pkg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if extracted != original {
		t.Fatalf("extracted tree digest %s != archive digest %s", extracted, original)
	}
}

// TestDigestMatchesPublishedRelease is an opt-in smoke test against a real
// published app archive. It catches canonical writer drift across toolchains
// that a freshly regenerated package would mask.
//
//	CAPSULAD_RELEASED_APP_ARCHIVE=/tmp/app.tar.gz \
//	CAPSULAD_RELEASED_APP_SHA256=b86a... go test ./internal/artifact
func TestDigestMatchesPublishedRelease(t *testing.T) {
	archive := os.Getenv("CAPSULAD_RELEASED_APP_ARCHIVE")
	want := os.Getenv("CAPSULAD_RELEASED_APP_SHA256")
	if archive == "" || want == "" {
		t.Skip("set CAPSULAD_RELEASED_APP_ARCHIVE and CAPSULAD_RELEASED_APP_SHA256 to check a published archive")
	}
	pkg, err := Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()
	got, err := Digest(pkg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("canonical digest of the extracted release = %s, published archive sha256 = %s", got, want)
	}
}
