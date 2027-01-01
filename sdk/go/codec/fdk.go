package codec

/*
#include <dlfcn.h>
#include <stdint.h>

// libfdk-aac ABI 2, public prefix of CStreamInfo. DecodeFrame takes the
// output capacity in interleaved INT_PCM samples, not bytes or frames.
typedef struct { int rate, frames, channels; } fdk_info;
static void *(*fdk_open)(int, unsigned);
static int (*fdk_fill)(void *, unsigned char **, const unsigned *, unsigned *);
static int (*fdk_decode)(void *, int16_t *, int, unsigned);
static const fdk_info *(*fdk_stream)(void *);
static void (*fdk_close)(void *);
static int load_fdk(void) {
    void *lib = dlopen("libfdk-aac.so.2", RTLD_NOW | RTLD_LOCAL);
    if (!lib) return 0;
    fdk_open = dlsym(lib, "aacDecoder_Open");
    fdk_fill = dlsym(lib, "aacDecoder_Fill");
    fdk_decode = dlsym(lib, "aacDecoder_DecodeFrame");
    fdk_stream = dlsym(lib, "aacDecoder_GetStreamInfo");
    fdk_close = dlsym(lib, "aacDecoder_Close");
    if (fdk_open && fdk_fill && fdk_decode && fdk_stream && fdk_close) return 1;
    dlclose(lib);
    return 0;
}
static void *open_adts(void) { return fdk_open(2, 1); } // TT_MP4_ADTS, one layer
static void close_adts(void *decoder) { fdk_close(decoder); }
static int decode_adts(void *decoder, unsigned char *data, unsigned size,
                       int16_t *pcm, int capacity, fdk_info *out) {
    unsigned remaining = size;
    if (fdk_fill(decoder, &data, &size, &remaining) || remaining) return -1;
    if (fdk_decode(decoder, pcm, capacity, 0)) return -1;
    const fdk_info *info = fdk_stream(decoder);
    if (!info || info->channels < 1 || info->channels > 8 || info->frames < 1 ||
        info->frames > capacity / info->channels) return -1;
    *out = *info;
    return 0;
}
*/
import "C"

import (
	"errors"
	"io"
	"sync"
	"unsafe"
)

var fdkAvailable = sync.OnceValue(func() bool { return C.load_fdk() != 0 })

func decodeFDK(input io.Reader, factory ResamplerFactory, emit func([]byte) error) error {
	if !fdkAvailable() {
		return ErrAACUnavailable
	}
	d := C.open_adts()
	if d == nil {
		return errors.New("media: cannot open FDK AAC decoder")
	}
	defer C.close_adts(d)
	var frame [8191]byte
	var pcm [8 * 4096]C.int16_t
	var info C.fdk_info
	var resampler Resampler
	var rate, channels int
	for {
		packet, err := readADTS(input, frame[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if C.decode_adts(d, (*C.uchar)(&packet[0]), C.uint(len(packet)), &pcm[0], C.int(len(pcm)), &info) != 0 {
			return errors.New("media: FDK AAC frame decode failed")
		}
		// Use the decoded layout: spectral band replication can double the rate.
		if resampler == nil {
			rate, channels = int(info.rate), int(info.channels)
			resampler, err = factory(rate, channels)
			if err != nil {
				return err
			}
		} else if rate != int(info.rate) || channels != int(info.channels) {
			return errors.New("media: AAC format changed")
		}
		// All supported targets use little-endian INT_PCM.
		raw := unsafe.Slice((*byte)(unsafe.Pointer(&pcm[0])), 2*channels*int(info.frames))
		if out := resampler.Process(raw); len(out) > 0 {
			if err := emit(out); err != nil {
				return err
			}
		}
	}
	if resampler == nil {
		return errors.New("media: empty AAC stream")
	}
	if out := resampler.Flush(); len(out) > 0 {
		return emit(out)
	}
	return nil
}
