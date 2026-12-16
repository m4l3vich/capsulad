// Command gendist writes the compressed copy of the Web UI bundle that the
// daemon embeds.
//
// The Vite build (`make web`) writes the reviewable bundle to
// internal/webui/dist, which Git ignores. CI checks the rebuilt tree that
// the daemon embeds, internal/webui/distgz: every file
// gzip-compressed at the best level with an empty header (no name, zero
// mtime), or copied as-is when gzip would not save at least 10% (already
// compressed fonts). Running it needs only Go, never Node:
//
//	go generate ./internal/webui
//
// The webui tests fail when distgz does not decompress to exactly dist, so a
// bundle rebuilt without regenerating is caught by `make test`.
package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	src, dst := "dist", "distgz"
	if len(os.Args) == 3 {
		src, dst = os.Args[1], os.Args[2]
	} else if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: gendist [SRC DST]")
		os.Exit(2)
	}
	if err := run(src, dst); err != nil {
		fmt.Fprintln(os.Stderr, "gendist:", err)
		os.Exit(1)
	}
}

func run(src, dst string) error {
	if _, err := os.Stat(filepath.Join(src, "index.html")); err != nil {
		return fmt.Errorf("source bundle: %w", err)
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file", path)
		}
		if strings.HasSuffix(rel, ".gz") {
			return fmt.Errorf("%s: a bundle file may not end in .gz", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		packed, err := compress(data)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if len(packed) <= len(data)*9/10 {
			return os.WriteFile(out+".gz", packed, 0o644)
		}
		return os.WriteFile(out, data, 0o644)
	})
}

// compress is deterministic for a given Go release: the header carries no
// name, comment or modification time.
func compress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
