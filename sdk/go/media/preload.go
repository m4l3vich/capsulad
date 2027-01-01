package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
)

const preloadBodyLimit = 4 << 20
const preloadTotalLimit = 8 << 20

type preloadedMedia struct {
	url, auth   string
	body        []byte
	contentType string
	finalURL    *url.URL
	finalAuth   string
}

func (f *Fetch) Preload(ctx context.Context, rawURL, auth string) error {
	s, err := f.openStream(ctx, rawURL, auth)
	if err != nil {
		return err
	}
	defer s.Close()
	body, err := io.ReadAll(io.LimitReader(s.body, preloadBodyLimit+1))
	if err != nil {
		return err
	}
	if len(body) > preloadBodyLimit {
		return errors.New("media: preload exceeds size limit")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < len(f.preloads); {
		if f.preloads[i].url == rawURL && f.preloads[i].auth == auth {
			f.removePreload(i)
		} else {
			i++
		}
	}
	for len(f.preloads) >= 4 || f.preloadBytes+len(body) > preloadTotalLimit {
		f.removePreload(0)
	}
	f.preloads = append(f.preloads, preloadedMedia{url: rawURL, auth: auth, body: body, contentType: s.contentType, finalURL: s.url, finalAuth: s.auth})
	f.preloadBytes += len(body)
	return nil
}

func (f *Fetch) removePreload(i int) {
	f.preloadBytes -= len(f.preloads[i].body)
	copy(f.preloads[i:], f.preloads[i+1:])
	f.preloads[len(f.preloads)-1] = preloadedMedia{}
	f.preloads = f.preloads[:len(f.preloads)-1]
}

func (f *Fetch) takePreload(rawURL, auth string) *mediaStream {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, p := range f.preloads {
		if p.url == rawURL && p.auth == auth {
			f.removePreload(i)
			return &mediaStream{body: bytes.NewReader(p.body), contentType: p.contentType, url: p.finalURL, auth: p.finalAuth, length: int64(len(p.body))}
		}
	}
	return nil
}
