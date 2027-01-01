package codec

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <limits.h>
typedef struct FLAC__StreamDecoder FLACDecoder;
typedef struct FLAC__Frame FLACFrame;
typedef int (*read_cb)(const FLACDecoder*,uint8_t*,size_t*,void*);
typedef int (*write_cb)(const FLACDecoder*,const FLACFrame*,const int32_t *const[],void*);
typedef void (*error_cb)(const FLACDecoder*,int,void*);
static FLACDecoder *(*flac_new)(void);
static void (*flac_delete)(FLACDecoder*);
static int (*flac_init)(FLACDecoder*,read_cb,void*,void*,void*,void*,write_cb,void*,error_cb,void*);
static int (*flac_process)(FLACDecoder*);
static int (*flac_state)(const FLACDecoder*);
static unsigned (*flac_channels)(const FLACDecoder*);
static unsigned (*flac_rate)(const FLACDecoder*);
static unsigned (*flac_bits)(const FLACDecoder*);
static unsigned (*flac_block)(const FLACDecoder*);
extern int goFLACRead(uintptr_t, unsigned char*, size_t*);
typedef struct { FLACDecoder *decoder; uintptr_t handle; int16_t *pcm; unsigned frames,rate; int failed; } flac_stream;
static int cap_flac_load(void) {
 const char *names[]={"libFLAC.so.14","libFLAC.so.12","libFLAC.so.8","libFLAC.so","libFLAC.14.dylib","libFLAC.dylib","/opt/homebrew/lib/libFLAC.dylib","/usr/local/lib/libFLAC.dylib"};
 for (unsigned i=0;i<sizeof(names)/sizeof(names[0]);i++) { void *h=dlopen(names[i],RTLD_NOW|RTLD_LOCAL); if(!h) continue;
 #define F(name,sym) name=dlsym(h,sym)
 F(flac_new,"FLAC__stream_decoder_new"); F(flac_delete,"FLAC__stream_decoder_delete"); F(flac_init,"FLAC__stream_decoder_init_stream"); F(flac_process,"FLAC__stream_decoder_process_single"); F(flac_state,"FLAC__stream_decoder_get_state"); F(flac_channels,"FLAC__stream_decoder_get_channels"); F(flac_rate,"FLAC__stream_decoder_get_sample_rate"); F(flac_bits,"FLAC__stream_decoder_get_bits_per_sample"); F(flac_block,"FLAC__stream_decoder_get_blocksize");
 if(flac_new&&flac_delete&&flac_init&&flac_process&&flac_state&&flac_channels&&flac_rate&&flac_bits&&flac_block) return 0;
 dlclose(h);
 }
 return -1;
}
static int cap_flac_read(const FLACDecoder *d,uint8_t *b,size_t *n,void *opaque) { (void)d; return goFLACRead(((flac_stream*)opaque)->handle,b,n); }
static int cap_flac_write(const FLACDecoder *d,const FLACFrame *frame,const int32_t *const input[],void *opaque) {
 (void)frame; flac_stream *s=opaque; unsigned channels=flac_channels(d),bits=flac_bits(d),frames=flac_block(d),rate=flac_rate(d);
 if(channels<1||channels>8||bits<4||bits>32||frames<1||frames>65535||rate<8000||rate>192000||(s->rate&&s->rate!=rate)) { s->failed=1; return 1; }
 int16_t *pcm=realloc(s->pcm,frames*sizeof(*pcm)); if(!pcm) { s->failed=1; return 1; } s->pcm=pcm; s->frames=frames; s->rate=rate;
 for(unsigned i=0;i<frames;i++) { int64_t sum=0; for(unsigned c=0;c<channels;c++) { int64_t v=input[c][i]; if(bits>16) v>>=(bits-16); else v*=((int64_t)1<<(16-bits)); sum+=v; } sum/=channels; if(sum>32767) sum=32767; if(sum< -32768) sum=-32768; pcm[i]=(int16_t)sum; } return 0;
}
static void cap_flac_error(const FLACDecoder *d,int code,void *opaque) { (void)d; (void)code; ((flac_stream*)opaque)->failed=1; }
static flac_stream *cap_flac_open(uintptr_t handle) { flac_stream *s=calloc(1,sizeof(*s)); if(!s) return NULL; s->handle=handle; s->decoder=flac_new(); if(!s->decoder || flac_init(s->decoder,cap_flac_read,NULL,NULL,NULL,NULL,cap_flac_write,NULL,cap_flac_error,s)!=0) { if(s->decoder) flac_delete(s->decoder); free(s); return NULL; } return s; }
static int cap_flac_next(flac_stream *s) { s->frames=0; int ok=flac_process(s->decoder); if(s->failed || !ok) return -1; if(s->frames) return 1; return flac_state(s->decoder)==4 ? 0 : 2; }
static void cap_flac_close(flac_stream *s) { if(!s) return; flac_delete(s->decoder); free(s->pcm); free(s); }
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"runtime/cgo"
	"sync"
	"unsafe"
)

var flacLoad sync.Once
var flacAvailable bool

type flacInput struct {
	r            io.Reader
	err, pending error
}

//export goFLACRead
func goFLACRead(handle C.uintptr_t, data *C.uchar, count *C.size_t) C.int {
	input := cgo.Handle(handle).Value().(*flacInput)
	if input.pending != nil {
		err := input.pending
		input.pending = nil
		*count = 0
		if err == io.EOF {
			return 1
		}
		input.err = err
		return 2
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(data)), int(*count))
	n, err := input.r.Read(buf)
	*count = C.size_t(n)
	if n > 0 {
		input.pending = err
		return 0
	}
	if err == io.EOF {
		return 1
	}
	if err != nil {
		input.err = err
		return 2
	}
	input.err = io.ErrNoProgress
	return 2
}

func FLACStreamingAvailable() bool {
	flacLoad.Do(func() { flacAvailable = C.cap_flac_load() == 0 })
	return flacAvailable
}

func StreamFLAC(src io.Reader, maxBody int64, newResampler ResamplerFactory, emit func([]byte) error) error {
	if src == nil || maxBody <= 0 || maxBody == math.MaxInt64 || newResampler == nil || emit == nil {
		return errors.New("codec: invalid FLAC arguments")
	}
	if !FLACStreamingAvailable() {
		data, err := io.ReadAll(io.LimitReader(src, maxBody+1))
		if err != nil {
			return err
		}
		if int64(len(data)) > maxBody {
			return errors.New("media: FLAC body exceeds limit without libFLAC")
		}
		pcm, err := DecodeFLAC(data, newResampler)
		if err != nil {
			return err
		}
		if len(pcm) > 0 {
			return emit(pcm)
		}
		return nil
	}
	input := &flacInput{r: src}
	h := cgo.NewHandle(input)
	defer h.Delete()
	stream := C.cap_flac_open(C.uintptr_t(h))
	if stream == nil {
		return errors.New("media: FLAC decoder unavailable")
	}
	defer C.cap_flac_close(stream)
	var resampler Resampler
	for {
		state := int(C.cap_flac_next(stream))
		if input.err != nil {
			return input.err
		}
		if state < 0 {
			return errors.New("media: invalid FLAC stream")
		}
		if state == 0 {
			if resampler == nil {
				return errors.New("media: empty FLAC stream")
			}
			if out := resampler.Flush(); len(out) > 0 {
				return emit(out)
			}
			return nil
		}
		if state == 2 {
			continue
		}
		if resampler == nil {
			var err error
			resampler, err = newResampler(int(stream.rate), 1)
			if err != nil {
				return err
			}
		}
		samples := unsafe.Slice((*C.int16_t)(unsafe.Pointer(stream.pcm)), int(stream.frames))
		raw := make([]byte, len(samples)*2)
		for i, v := range samples {
			binary.LittleEndian.PutUint16(raw[2*i:], uint16(v))
		}
		if out := resampler.Process(raw); len(out) > 0 {
			if err := emit(out); err != nil {
				return err
			}
		}
	}
}
