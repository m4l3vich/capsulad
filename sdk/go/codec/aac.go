package codec

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <math.h>
#include <errno.h>
typedef struct AVCodec AVCodec; typedef struct AVCodecContext AVCodecContext; typedef struct AVPacket AVPacket;
typedef struct AVFrame { uint8_t *data[8]; int linesize[8]; uint8_t **extended_data; int width,height,nb_samples,format; } AVFrame;
static const AVCodec *(*find_decoder)(const char*);
static AVCodecContext *(*alloc_context)(const AVCodec*);
static int (*open_context)(AVCodecContext*,const AVCodec*,void*);
static void (*free_context)(AVCodecContext**);
static AVPacket *(*alloc_packet)(void); static void (*free_packet)(AVPacket**);
static int (*new_packet)(AVPacket*,int); static void (*unref_packet)(AVPacket*);
static int (*send_packet)(AVCodecContext*,const AVPacket*); static int (*receive_frame)(AVCodecContext*,AVFrame*);
static AVFrame *(*alloc_frame)(void); static void (*free_frame)(AVFrame**); static void (*unref_frame)(AVFrame*);
// AVPacket's first public ABI fields are buf, pts, dts, data, size.
typedef struct { void *buf; int64_t pts,dts; uint8_t *data; int size; } packet_prefix;
static int load_avcodec(void) {
 const char *names[]={"libavcodec.so.61","libavcodec.so.60","libavcodec.so.59","libavcodec.so.58","libavcodec.so.63","libavcodec.so","libavcodec.63.dylib","libavcodec.dylib","/opt/homebrew/lib/libavcodec.dylib","/usr/local/lib/libavcodec.dylib"};
 for (unsigned i=0;i<sizeof(names)/sizeof(names[0]);i++) { void *h=dlopen(names[i],RTLD_NOW|RTLD_LOCAL); if(!h) continue;
 #define SYM(v,n) v=dlsym(h,n)
 SYM(find_decoder,"avcodec_find_decoder_by_name"); SYM(alloc_context,"avcodec_alloc_context3"); SYM(open_context,"avcodec_open2"); SYM(free_context,"avcodec_free_context"); SYM(alloc_packet,"av_packet_alloc"); SYM(free_packet,"av_packet_free"); SYM(new_packet,"av_new_packet"); SYM(unref_packet,"av_packet_unref"); SYM(send_packet,"avcodec_send_packet"); SYM(receive_frame,"avcodec_receive_frame"); SYM(alloc_frame,"av_frame_alloc"); SYM(free_frame,"av_frame_free"); SYM(unref_frame,"av_frame_unref");
 if(find_decoder&&alloc_context&&open_context&&free_context&&alloc_packet&&free_packet&&new_packet&&unref_packet&&send_packet&&receive_frame&&alloc_frame&&free_frame&&unref_frame) return 0;
 dlclose(h);
 }
 return -1;
}
typedef struct { AVCodecContext *ctx; AVPacket *packet; AVFrame *frame; } aac_decoder;
static aac_decoder *aac_open(void) { const AVCodec *codec=find_decoder("aac"); if(!codec) return NULL; aac_decoder *d=calloc(1,sizeof(*d)); if(!d) return NULL; d->ctx=alloc_context(codec); d->packet=alloc_packet(); d->frame=alloc_frame(); if(!d->ctx||!d->packet||!d->frame||open_context(d->ctx,codec,NULL)<0) { if(d->ctx) free_context(&d->ctx); if(d->packet) free_packet(&d->packet); if(d->frame) free_frame(&d->frame); free(d); return NULL; } return d; }
static int aac_send(aac_decoder *d,const uint8_t *data,int size) { unref_packet(d->packet); int r=new_packet(d->packet,size); if(r<0) return r; memcpy(((packet_prefix*)d->packet)->data,data,(size_t)size); return send_packet(d->ctx,d->packet); }
static int aac_receive(aac_decoder *d) { unref_frame(d->frame); int r=receive_frame(d->ctx,d->frame); if (r == -EAGAIN || r == -541478725) return 1; return r < 0 ? -1 : 0; }
static int aac_samples(aac_decoder *d) { return d->frame->nb_samples; }
static int aac_copy(aac_decoder *d,short *out,int channels) { AVFrame *f=d->frame; int fmt=f->format,planar=fmt>=5 && fmt<=9; if(planar) fmt-=5; if(fmt<0||fmt>4||!f->extended_data) return -1; for(int i=0;i<f->nb_samples;i++) for(int c=0;c<channels;c++) { uint8_t *p=f->extended_data[planar?c:0]; if(!p) return -1; int j=planar?i:i*channels+c; double v; switch(fmt) { case 0:v=((uint8_t*)p)[j]-128; v*=256; break; case 1:v=((int16_t*)p)[j]; break; case 2:v=((int32_t*)p)[j]/65536.0; break; case 3:v=((float*)p)[j]*32768.0; break; default:v=((double*)p)[j]*32768.0; } if(isnan(v)) v=0; if(v>32767) v=32767; if(v< -32768) v=-32768; out[i*channels+c]=(short)v; } return 0; }
static void aac_close(aac_decoder *d) { if(!d) return; free_context(&d->ctx); free_packet(&d->packet); free_frame(&d->frame); free(d); }
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"unsafe"
)

var avLoad sync.Once

// ErrAACUnavailable reports that neither firmware AAC decoder can be loaded.
var ErrAACUnavailable = errors.New("media: AAC requires runtime libavcodec or libfdk-aac.so.2")
var avUnavailable bool

func DecodeAAC(input io.Reader, newResampler ResamplerFactory, emit func([]byte) error) error {
	if input == nil || newResampler == nil || emit == nil {
		return errors.New("codec: invalid AAC arguments")
	}
	avLoad.Do(func() { avUnavailable = C.load_avcodec() != 0 })
	if avUnavailable {
		return decodeFDK(input, newResampler, emit)
	}
	d := C.aac_open()
	if d == nil {
		return decodeFDK(input, newResampler, emit)
	}
	defer C.aac_close(d)
	rates := [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
	var resampler Resampler
	rate, channels := 0, 0
	var frame [8191]byte // 13-bit ADTS frame_length, including header
	var samples []C.short
	var raw []byte
	for {
		packet, err := readADTS(input, frame[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		header := packet[:7]
		rateIndex := int((header[2] >> 2) & 15)
		ch := int(header[2]&1)<<2 | int(header[3]>>6)
		if ch == 7 {
			ch = 8
		}
		if rateIndex >= len(rates) || ch < 1 || ch > 8 {
			return errors.New("media: unsupported AAC format")
		}
		hz := rates[rateIndex]
		if resampler == nil {
			rate, channels = hz, ch
			resampler, err = newResampler(rate, channels)
			if err != nil {
				return err
			}
		} else if hz != rate || ch != channels {
			return errors.New("media: AAC format changed")
		}
		if C.aac_send(d, (*C.uint8_t)(unsafe.Pointer(&packet[0])), C.int(len(packet))) < 0 {
			return errors.New("media: AAC packet decode failed")
		}
		for {
			rc := int(C.aac_receive(d))
			if rc == 1 {
				break
			}
			if rc < 0 {
				return errors.New("media: AAC frame decode failed")
			}
			n := int(C.aac_samples(d))
			if n < 1 || n > 8192 {
				return errors.New("media: invalid AAC sample count")
			}
			count := n * channels
			if cap(samples) < count {
				samples = make([]C.short, count)
				raw = make([]byte, count*2)
			}
			samples = samples[:count]
			raw = raw[:count*2]
			if C.aac_copy(d, &samples[0], C.int(channels)) < 0 {
				return errors.New("media: unsupported AAC sample format")
			}
			for i, v := range samples {
				binary.LittleEndian.PutUint16(raw[i*2:], uint16(v))
			}
			pcm := resampler.Process(raw)
			if len(pcm) > 0 {
				if err := emit(pcm); err != nil {
					return err
				}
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
