package codec

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
typedef int64_t count_t;
typedef struct { count_t frames; int samplerate; int channels; int format; int sections; int seekable; } SF_INFO;
typedef struct { count_t (*get_filelen)(void*); count_t (*seek)(count_t,int,void*); count_t (*read)(void*,count_t,void*); count_t (*write)(const void*,count_t,void*); count_t (*tell)(void*); } SF_VIRTUAL_IO;
typedef struct { const unsigned char *data; count_t size, pos; } memory_file;
static count_t mem_len(void *p) { return ((memory_file*)p)->size; }
static count_t mem_seek(count_t o,int w,void *p) { memory_file *m=p; count_t base=w==0?0:w==1?m->pos:m->size; if (o < -base || o > m->size-base) return -1; m->pos=base+o; return m->pos; }
static count_t mem_read(void *out,count_t n,void *p) { memory_file *m=p; if(n>m->size-m->pos) n=m->size-m->pos; if(n<0) return 0; memcpy(out,m->data+m->pos,(size_t)n); m->pos+=n; return n; }
static count_t mem_write(const void *in,count_t n,void *p) { (void)in; (void)n; (void)p; return 0; }
static count_t mem_tell(void *p) { return ((memory_file*)p)->pos; }
static SF_VIRTUAL_IO vio={mem_len,mem_seek,mem_read,mem_write,mem_tell};
static void *(*p_open)(const SF_VIRTUAL_IO*,int,SF_INFO*,void*);
static count_t (*p_read)(void*,short*,count_t);
static int (*p_close)(void*);
static void *handle;
static int load_sndfile(void) {
 const char *names[]={"libsndfile.so.1","libsndfile.so","libsndfile.1.dylib","/opt/homebrew/lib/libsndfile.dylib","/usr/local/lib/libsndfile.dylib"};
 for (unsigned i=0;i<sizeof(names)/sizeof(names[0]);i++) { void *h=dlopen(names[i],RTLD_NOW|RTLD_LOCAL); if(!h) continue; p_open=dlsym(h,"sf_open_virtual"); p_read=dlsym(h,"sf_readf_short"); p_close=dlsym(h,"sf_close"); if(p_open&&p_read&&p_close) { handle=h; return 0; } dlclose(h); }
 return -1;
}
static void *snd_open(memory_file *m,SF_INFO *info) { return p_open(&vio,0x10,info,m); }
static count_t snd_read(void *s,short *p,count_t n) { return p_read(s,p,n); }
static void snd_close(void *s) { p_close(s); }
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"sync"
	"unsafe"
)

var sndLoad sync.Once
var sndUnavailable bool

func DecodeFLAC(data []byte, newResampler ResamplerFactory) ([]byte, error) {
	if newResampler == nil {
		return nil, errors.New("codec: invalid FLAC arguments")
	}
	sndLoad.Do(func() { sndUnavailable = C.load_sndfile() != 0 })
	if sndUnavailable {
		return nil, errors.New("media: FLAC requires runtime libsndfile")
	}
	if len(data) == 0 {
		return nil, errors.New("media: empty FLAC")
	}
	ptr := C.CBytes(data)
	defer C.free(ptr)
	mem := (*C.memory_file)(C.calloc(1, C.size_t(C.sizeof_memory_file)))
	if mem == nil {
		return nil, errors.New("media: allocation failed")
	}
	defer C.free(unsafe.Pointer(mem))
	mem.data = (*C.uchar)(ptr)
	mem.size = C.count_t(len(data))
	var info C.SF_INFO
	file := C.snd_open(mem, &info)
	if file == nil {
		return nil, errors.New("media: invalid FLAC")
	}
	defer C.snd_close(file)
	if info.channels < 1 || info.channels > 32 || info.samplerate < 8000 || info.samplerate > 192000 || info.frames < 0 || int64(info.frames) > int64(128<<20)/(int64(info.channels)*2) {
		return nil, errors.New("media: invalid FLAC format or duration")
	}
	r, err := newResampler(int(info.samplerate), int(info.channels))
	if err != nil {
		return nil, err
	}
	samples := make([]C.short, 4096*int(info.channels))
	raw := make([]byte, len(samples)*2)
	var out []byte
	for {
		n := int(C.snd_read(file, &samples[0], 4096))
		if n < 0 {
			return nil, errors.New("media: FLAC decode failed")
		}
		if n == 0 {
			break
		}
		for i := range n * int(info.channels) {
			binary.LittleEndian.PutUint16(raw[i*2:], uint16(samples[i]))
		}
		out = append(out, r.Process(raw[:n*int(info.channels)*2])...)
		if len(out) > 128<<20 {
			return nil, errors.New("media: FLAC output exceeds limit")
		}
	}
	out = append(out, r.Flush()...)
	return out, nil
}
