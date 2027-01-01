package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"capsulad/sdk/codec"
	"capsulad/sdk/opus"
)

// wavFile builds a RIFF/WAVE 16-bit PCM file with canonical sizes.
func wavFile(rate, channels int, samples []int16) []byte {
	dataLen := len(samples) * 2
	buf := make([]byte, 0, 44+dataLen)
	appendU32 := func(v uint32) { buf = binary.LittleEndian.AppendUint32(buf, v) }
	appendU16 := func(v uint16) { buf = binary.LittleEndian.AppendUint16(buf, v) }
	buf = append(buf, "RIFF"...)
	appendU32(uint32(36 + dataLen))
	buf = append(buf, "WAVEfmt "...)
	appendU32(16)
	appendU16(1)
	appendU16(uint16(channels))
	appendU32(uint32(rate))
	appendU32(uint32(rate * channels * 2))
	appendU16(uint16(channels * 2))
	appendU16(16)
	buf = append(buf, "data"...)
	appendU32(uint32(dataLen))
	for _, sample := range samples {
		appendU16(uint16(sample))
	}
	return buf
}

func TestOggOpusRoundTrip(t *testing.T) {
	for _, samples := range []int{0, 100, 250, 320, 570, 960} {
		var buf bytes.Buffer
		enc, err := opus.NewOggEncoder(&buf)
		if errors.Is(err, opus.ErrUnavailable) {
			t.Skip(err)
		}
		if err != nil {
			t.Fatal(err)
		}
		input := make([]byte, samples*2)
		if _, err := enc.Write(input); err != nil {
			t.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		pcm, err := DecodeToPlayback(buf.Bytes())
		if err != nil || len(pcm) != len(input) {
			t.Fatalf("samples %d: decoded %d bytes: %v", samples, len(pcm), err)
		}
		var streamed []byte
		err = streamOggOpus(bytes.NewReader(buf.Bytes()), func(p []byte) error {
			streamed = append(streamed, p...)
			return nil
		})
		if err != nil || len(streamed) != len(input) {
			t.Fatalf("samples %d: streamed %d bytes: %v", samples, len(streamed), err)
		}
	}
}

func TestDecodeWAVDownmixesStereo(t *testing.T) {
	samples := []int16{1000, 3000, -1000, -3000, 32767, 32767}
	data := wavFile(48000, 2, samples)
	pcm, format, err := DecodeWAV(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if format.SampleRate != 48000 || format.Channels != 2 {
		t.Fatalf("format = %+v", format)
	}
	want := []int16{2000, -2000, 32767}
	if len(pcm) != len(want)*2 {
		t.Fatalf("pcm length = %d", len(pcm))
	}
	for i, expected := range want {
		if got := int16(binary.LittleEndian.Uint16(pcm[i*2:])); got != expected {
			t.Fatalf("sample %d = %d, want %d", i, got, expected)
		}
	}
}

type countingReader struct {
	r   io.Reader
	n   int
	max int
}

func (r *countingReader) Read(p []byte) (int, error) {
	if r.max > 0 && len(p) > r.max {
		p = p[:r.max]
	}
	n, err := r.r.Read(p)
	r.n += n
	return n, err
}

func TestWAVStreamingBeforeDownloadCompletes(t *testing.T) {
	for _, tc := range []struct {
		name             string
		tag              uint16
		bits             int
		extensible, rf64 bool
	}{
		{"pcm24", 1, 24, false, false},
		{"float32", 3, 32, false, false},
		{"extensible24in32", 1, 32, true, false},
		{"rf64", 1, 16, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := make([]byte, 16000*(tc.bits/8))
			var data bytes.Buffer
			data.WriteString("RIFF")
			binary.Write(&data, binary.LittleEndian, uint32(0xffffffff))
			if tc.rf64 {
				copy(data.Bytes()[:4], "RF64")
			}
			data.WriteString("WAVE")
			if tc.rf64 {
				data.WriteString("ds64")
				binary.Write(&data, binary.LittleEndian, uint32(28))
				binary.Write(&data, binary.LittleEndian, uint64(len(pcm)+72))
				binary.Write(&data, binary.LittleEndian, uint64(len(pcm)))
				binary.Write(&data, binary.LittleEndian, uint64(16000))
				binary.Write(&data, binary.LittleEndian, uint32(0))
			}
			data.WriteString("fmt ")
			formatSize := uint32(16)
			if tc.extensible {
				formatSize = 40
			}
			binary.Write(&data, binary.LittleEndian, formatSize)
			tag := tc.tag
			if tc.extensible {
				tag = 0xfffe
			}
			binary.Write(&data, binary.LittleEndian, tag)
			binary.Write(&data, binary.LittleEndian, uint16(1))
			binary.Write(&data, binary.LittleEndian, uint32(16000))
			binary.Write(&data, binary.LittleEndian, uint32(16000*tc.bits/8))
			binary.Write(&data, binary.LittleEndian, uint16(tc.bits/8))
			binary.Write(&data, binary.LittleEndian, uint16(tc.bits))
			if tc.extensible {
				binary.Write(&data, binary.LittleEndian, uint16(22))
				binary.Write(&data, binary.LittleEndian, uint16(24))
				binary.Write(&data, binary.LittleEndian, uint32(0))
				binary.Write(&data, binary.LittleEndian, tc.tag)
				data.Write([]byte{0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71})
			}
			data.WriteString("data")
			size := uint32(len(pcm))
			if tc.rf64 {
				size = 0xffffffff
			}
			binary.Write(&data, binary.LittleEndian, size)
			data.Write(pcm)
			reader := &countingReader{r: bytes.NewReader(data.Bytes())}
			firstRead, total := -1, 0
			fetch := &Fetch{}
			err := fetch.decodeStream(context.Background(), &mediaStream{body: reader}, "", func(p []byte) error {
				if firstRead < 0 {
					firstRead = reader.n
				}
				total += len(p)
				return nil
			})
			if err != nil || firstRead < 0 || firstRead >= data.Len() || total != 32000 {
				t.Fatalf("first read %d/%d, PCM %d: %v", firstRead, data.Len(), total, err)
			}
		})
	}
}

func TestDecodeWAVExtendedSamples(t *testing.T) {
	for _, tc := range []struct {
		name string
		tag  uint16
		bits uint16
		data []byte
		want int16
	}{
		{"pcm8", 1, 8, []byte{192, 128}, 16384},
		{"pcm24", 1, 24, []byte{0, 0, 0x40, 0, 0, 0}, 16384},
		{"pcm32", 1, 32, []byte{0, 0, 0, 0x40}, 16384},
		{"float32", 3, 32, []byte{0, 0, 0, 0x3f}, 16384},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := wavFile(16000, 1, make([]int16, len(tc.data)/2))
			binary.LittleEndian.PutUint16(data[20:], tc.tag)
			binary.LittleEndian.PutUint16(data[32:], tc.bits/8)
			binary.LittleEndian.PutUint16(data[34:], tc.bits)
			copy(data[44:], tc.data)
			pcm, _, err := DecodeWAV(data)
			if err != nil || len(pcm) < 2 || int16(binary.LittleEndian.Uint16(pcm)) != tc.want {
				t.Fatalf("decoded %x: %v", pcm, err)
			}
		})
	}
}

func TestDecodeWAVRejectsUnsupported(t *testing.T) {
	cases := map[string][]byte{
		"ogg":     append([]byte("OggS"), make([]byte, 64)...),
		"garbage": []byte("not audio at all"),
	}
	for name, body := range cases {
		_, _, err := DecodeWAV(body)
		if err == nil {
			t.Fatalf("%s decoded", name)
		}
	}
	data := wavFile(48000, 1, []int16{1, 2, 3})
	// Turn the sample width into 24 bits: same header layout is no longer valid.
	data[34] = 24
	data[35] = 0
	if _, _, err := DecodeWAV(data); err == nil {
		t.Fatal("invalid 24-bit block alignment accepted")
	}
}

const aacFixture = `//FgQBif/NwATGF2YzYzLjEuMTAxAAJEoVpg6RVK7r7PrTiiZKkuVKQkg0dmHMWYbaxXEsV0lo3S
XFuYti6O3DFoxmKeZ6pnKWcVKaeE4h/D1HC237/U0Bf3B3Wtys3Ktarc7ra67a21TOmzprU1qa0y
0yUyUyUSUS0SUDAwMDAwMDAwMDAwMDAwMiBgYGBgYGBgZEbNmzYMiRSyyyyyyyyyyyyyyyyyyyyy
yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy8P/xYEAVH/wBBJbaEWFxC4sv2Hj/+p/5/XWtTWq+3/9j
/2/lxduJ/4//D8ezg1IEvG5K555555LXJNJ/Sl1aPKdYu3nb6aoFoqlwYIZKU70873yne5p3vkqf
zTzc08Lz3N8p9gbY9PzPjIfXPgJG92dxh2eUnNn4PWl5/w/el5+D4Jnn/D+aXP3v3on3vghcn8P5
v3v3oB/D+b9796AB/D+b97979797wP/xYEABn/wBGIG0cA==`

func TestStreamingAAC(t *testing.T) {
	data, err := base64.StdEncoding.DecodeString(aacFixture)
	if err != nil {
		t.Fatal(err)
	}
	var output []byte
	err = codec.DecodeAAC(bytes.NewReader(data), codecResampler, func(p []byte) error { output = append(output, p...); return nil })
	if errors.Is(err, codec.ErrAACUnavailable) {
		t.Skip(err)
	}
	if err != nil || len(output) == 0 {
		t.Fatalf("AAC output %d bytes: %v", len(output), err)
	}
}

type hlsTestTransport struct {
	aac         []byte
	segmentAuth string
	calls       int
}

func (t *hlsTestTransport) Do(_ context.Context, req HTTPRequest, _ time.Duration) (*HTTPResponse, error) {
	t.calls++
	if strings.Contains(req.URL, "playlist") {
		return &HTTPResponse{StatusCode: 200, Header: map[string]string{"content-type": "application/vnd.apple.mpegurl"}, Body: []byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nhttps://cdn.example/segment\n#EXT-X-ENDLIST\n")}, nil
	}
	t.segmentAuth = req.Header["Authorization"]
	return &HTTPResponse{StatusCode: 200, Body: t.aac}, nil
}

func TestHLSStreamsAACWithoutLeakingAuth(t *testing.T) {
	aac, err := base64.StdEncoding.DecodeString(aacFixture)
	if err != nil {
		t.Fatal(err)
	}
	transport := &hlsTestTransport{aac: aac}
	fetch := &Fetch{Transport: transport}
	var output []byte
	err = fetch.StreamMedia(context.Background(), "https://vendor.example/playlist", "Bearer secret", func(p []byte) error {
		output = append(output, p...)
		return nil
	})
	if errors.Is(err, codec.ErrAACUnavailable) {
		t.Skip(err)
	}
	if err != nil || len(output) == 0 || transport.segmentAuth != "" {
		t.Fatalf("HLS output=%d auth=%q error=%v", len(output), transport.segmentAuth, err)
	}
}

func TestPreloadReusedForPlayback(t *testing.T) {
	aac, err := base64.StdEncoding.DecodeString(aacFixture)
	if err != nil {
		t.Fatal(err)
	}
	transport := &hlsTestTransport{aac: aac}
	fetch := &Fetch{Transport: transport}
	if err := fetch.Preload(context.Background(), "https://example.test/clip", "secret"); err != nil {
		t.Fatal(err)
	}
	var output []byte
	err = fetch.StreamMedia(context.Background(), "https://example.test/clip", "secret", func(p []byte) error {
		output = append(output, p...)
		return nil
	})
	if errors.Is(err, codec.ErrAACUnavailable) {
		t.Skip(err)
	}
	if err != nil || len(output) == 0 || transport.calls != 1 {
		t.Fatalf("preloaded PCM=%d requests=%d error=%v", len(output), transport.calls, err)
	}
}

func TestMPEGTSStreamAAC(t *testing.T) {
	aac, err := base64.StdEncoding.DecodeString(aacFixture)
	if err != nil {
		t.Fatal(err)
	}
	var stream []byte
	add := func(pid int, start bool, payload []byte) {
		packet := bytes.Repeat([]byte{0xff}, 188)
		packet[0], packet[1], packet[2], packet[3] = 0x47, byte(pid>>8)&31, byte(pid), 0x30
		if start {
			packet[1] |= 0x40
		}
		adapt := 183 - len(payload)
		packet[4] = byte(adapt)
		if adapt > 0 {
			packet[5] = 0
		}
		copy(packet[5+adapt:], payload)
		stream = append(stream, packet...)
	}
	add(0, true, []byte{0, 0, 0xb0, 13, 0, 1, 0xc1, 0, 0, 0, 1, 0xe1, 0, 0, 0, 0, 0})
	add(256, true, []byte{0, 2, 0xb0, 18, 0, 1, 0xc1, 0, 0, 0xe1, 1, 0xf0, 0, 0x0f, 0xe1, 1, 0xf0, 0, 0, 0, 0, 0})
	pes := append([]byte{0, 0, 1, 0xc0, 0, 0, 0x80, 0, 0}, aac...)
	for first := true; len(pes) > 0; first = false {
		n := min(182, len(pes))
		add(257, first, pes[:n])
		pes = pes[n:]
	}
	var pcm []byte
	err = codec.DecodeAAC(&tsAACReader{src: bytes.NewReader(stream)}, codecResampler, func(p []byte) error { pcm = append(pcm, p...); return nil })
	if errors.Is(err, codec.ErrAACUnavailable) {
		t.Skip(err)
	}
	if err != nil || len(pcm) == 0 {
		t.Fatalf("MPEG-TS PCM %d bytes: %v", len(pcm), err)
	}
}

func TestDecodeFLAC(t *testing.T) {
	const fixture = `ZkxhQwAAACIEAAQAAACAAAF6A+gA8AAABQBvHN9fcl21siHzmpBQmr7yhAAALAwAAABMYXZmNjMu
MS4xMDEBAAAAFAAAAGVuY29kZXI9TGF2ZjYzLjEuMTAx//ilCACqTAAAAsAFawftCjIMKg3F5iol
xePyuCC/2XE7XqlACEsKSoRKULhKYQiGEwlJKWemRCUww0KBnCYUPlL+SZJhkhQMMk4UpElyhSaE
yYTJCITKZlwiackIhJkOQ4TzIhUOUlhKHCFAwwoSWGVApZYeGEySGYFhlKQoRMllCkkwwkkk88p0
IlPJQwwOEmFDkLOWdAswzMJKBkMnQLmk0lkmYFCFJhwlhSVCJShcJTCEQwmEpJSz0yISmGGhQM4T
Ch8pfyTJMMkKBhknClIkuUKTQmTCZIRCZTMuETTkhEJMhyHCeZEKhyksJQ4QoGGFCSwyoFLLDwwm
SQzAsMpSFCJksoUkmGEkknnlOhEp5KGGBwkwochZyzoFmGZhJQMhk6Bc0mkskzAoQpMOEsKSoRKU
LhKYQiGEwlJKWemRCUww0KBnCYUPlL+SZJhkhQMMk4UpElyhSaEyYTJCITKZlwiackIhJkOQ4TzI
hUOUlhKHCFAwwqcz//iFCAHuRg2BDscPnA/75jBklihgc+K4AsrTyNOnJ0WSREQkJBYilJqZDTvp
kyikKEiIiJJKUmvZDTTtULFAshEkLCkiaXo6cyNLUWKEhQLEUirEa0+/U0pJILCKESFIVojU8hka
MQyxaKEWFCSEoSWXX7nGT1KFIWChIiSA/a0=`
	data, err := base64.StdEncoding.DecodeString(fixture)
	if err != nil {
		t.Fatal(err)
	}
	pcm, err := DecodeToPlayback(data)
	if err != nil && strings.Contains(err.Error(), "requires runtime libsndfile") {
		t.Skip(err)
	}
	if err != nil || len(pcm) != 2560 {
		t.Fatalf("FLAC output %d bytes: %v", len(pcm), err)
	}
	reader := &countingReader{r: bytes.NewReader(data), max: 64}
	var streamed []byte
	firstRead := -1
	err = codec.StreamFLAC(reader, MaxBody, codecResampler, func(p []byte) error {
		if firstRead < 0 {
			firstRead = reader.n
		}
		streamed = append(streamed, p...)
		return nil
	})
	if err != nil || len(streamed) != 2560 {
		t.Fatalf("streamed FLAC output %d bytes: %v", len(streamed), err)
	}
	if codec.FLACStreamingAvailable() && (firstRead < 0 || firstRead >= len(data)) {
		t.Fatalf("FLAC first output after %d/%d encoded bytes", firstRead, len(data))
	}
}

func TestStreamingResamplerChunkBoundaries(t *testing.T) {
	input := make([]byte, 4800*4)
	for i := range 4800 {
		binary.LittleEndian.PutUint16(input[i*4:], uint16(int16(9000*math.Sin(float64(i)*0.1))))
		binary.LittleEndian.PutUint16(input[i*4+2:], uint16(int16(5000*math.Sin(float64(i)*0.1))))
	}
	one, _ := NewMonoResampler(48000, 2)
	want := append(one.Process(input), one.Flush()...)
	chunked, _ := NewMonoResampler(48000, 2)
	var got []byte
	for start := 0; start < len(input); {
		end := min(start+137, len(input))
		got = append(got, chunked.Process(input[start:end])...)
		start = end
	}
	got = append(got, chunked.Flush()...)
	if !bytes.Equal(got, want) || len(got) != 3200 {
		t.Fatalf("chunked resampling differs: %d bytes, want %d", len(got), len(want))
	}
}

func TestResampleKeepsDCGain(t *testing.T) {
	samples := make([]int16, 4800)
	for i := range samples {
		samples[i] = 1000
	}
	pcm := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(sample))
	}
	out := Resample(pcm, 48000, 16000)
	if len(out) != 1600*2 {
		t.Fatalf("output length = %d", len(out))
	}
	for i := 100; i < 1500; i++ {
		got := int16(binary.LittleEndian.Uint16(out[i*2:]))
		if got < 995 || got > 1005 {
			t.Fatalf("sample %d = %d, want ~1000", i, got)
		}
	}
}

func TestResamplePreservesSineRMS(t *testing.T) {
	const rate = 48000
	const freq = 440.0
	samples := make([]int16, rate/2)
	for i := range samples {
		samples[i] = int16(8000 * math.Sin(2*math.Pi*freq*float64(i)/rate))
	}
	pcm := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(sample))
	}
	out := Resample(pcm, rate, 16000)
	if len(out) != (rate/2)*2/3 {
		t.Fatalf("output length = %d", len(out))
	}
	var sum float64
	count := 0
	for i := 200; i < len(out)/2-200; i++ {
		value := float64(int16(binary.LittleEndian.Uint16(out[i*2:])))
		sum += value * value
		count++
	}
	rms := math.Sqrt(sum / float64(count))
	want := 8000 / math.Sqrt2
	if math.Abs(rms-want)/want > 0.05 {
		t.Fatalf("rms = %.1f, want ~%.1f", rms, want)
	}
}

// testTransport is the in-process HTTP adapter behind media.Transport.
type testTransport struct{ client *http.Client }

func (t *testTransport) Do(ctx context.Context, req HTTPRequest, timeout time.Duration) (*HTTPResponse, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	request, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return nil, err
	}
	for name, value := range req.Header {
		request.Header.Set(name, value)
	}
	response, err := t.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	headers := make(map[string]string, len(response.Header))
	for name, values := range response.Header {
		if len(values) > 0 {
			headers[strings.ToLower(name)] = values[len(values)-1]
		}
	}
	return &HTTPResponse{StatusCode: response.StatusCode, Header: headers, Body: body}, nil
}

func TestFetchBoundsAndHeaders(t *testing.T) {
	var userAgent string
	body := wavFile(16000, 1, []int16{0, 100, -100})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userAgent = r.Header.Get("User-Agent")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	fetcher := &Fetch{Transport: &testTransport{client: server.Client()}}
	got, err := fetcher.Fetch(context.Background(), server.URL+"/tts.wav")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatal("body mismatch")
	}
	if userAgent != "voice-agent/1" {
		t.Fatalf("User-Agent = %q", userAgent)
	}

	if _, err := fetcher.Fetch(context.Background(), "file:///etc/passwd"); err == nil {
		t.Fatal("file scheme must be rejected")
	}

	small := &Fetch{Transport: &testTransport{client: server.Client()}, MaxBytes: 10}
	if _, err := small.Fetch(context.Background(), server.URL+"/tts.wav"); err == nil ||
		!strings.Contains(err.Error(), "playback limit") {
		t.Fatalf("size cap error = %v", err)
	}
}

// stubTransport returns a canned response or error; it is the smallest way to
// drive the fetch failure paths without a network.
type stubTransport struct {
	response *HTTPResponse
	err      error
}

func (t stubTransport) Do(context.Context, HTTPRequest, time.Duration) (*HTTPResponse, error) {
	return t.response, t.err
}

// TestFetchErrorsDropSignedQuery covers the leak the media layer must not open:
// the vendor signs the play_url in its query string, and a transport error can
// quote the request URL back. Every returned error must name only
// scheme://host/path.
func TestFetchErrorsDropSignedQuery(t *testing.T) {
	const signed = "https://tts.example/voice/reply.wav?X-Amz-Signature=deadbeef&X-Amz-Credential=secret"
	const safe = "https://tts.example/voice/reply.wav"

	check := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("fetch must fail")
		}
		message := err.Error()
		for _, secret := range []string{"deadbeef", "secret", "X-Amz-Signature"} {
			if strings.Contains(message, secret) {
				t.Fatalf("error leaked the signed query (%s): %v", secret, err)
			}
		}
		if !strings.Contains(message, safe) {
			t.Fatalf("error must name scheme://host/path, got: %v", err)
		}
	}

	t.Run("transport error quoting the request url", func(t *testing.T) {
		fetcher := &Fetch{Transport: stubTransport{
			err: fmt.Errorf("capsulad: http request: GET %s: connection refused", signed),
		}}
		_, err := fetcher.Fetch(context.Background(), signed)
		check(t, err)
	})

	t.Run("non-2xx status", func(t *testing.T) {
		fetcher := &Fetch{Transport: stubTransport{response: &HTTPResponse{StatusCode: 404}}}
		_, err := fetcher.Fetch(context.Background(), signed)
		check(t, err)
		if !strings.Contains(err.Error(), "HTTP 404") {
			t.Fatalf("status must stay actionable: %v", err)
		}
	})

	t.Run("body over the cap", func(t *testing.T) {
		fetcher := &Fetch{Transport: stubTransport{response: &HTTPResponse{
			StatusCode: 200, Body: []byte("0123456789")}}, MaxBytes: 4}
		_, err := fetcher.Fetch(context.Background(), signed)
		check(t, err)
		if !strings.Contains(err.Error(), "playback limit") {
			t.Fatalf("cap must stay actionable: %v", err)
		}
	})

	t.Run("malformed url with a signed query", func(t *testing.T) {
		fetcher := &Fetch{Transport: stubTransport{}}
		_, err := fetcher.Fetch(context.Background(), "https://tts.example/%zz?X-Amz-Signature=deadbeef")
		if err == nil {
			t.Fatal("a malformed URL must be rejected")
		}
		if strings.Contains(err.Error(), "deadbeef") {
			t.Fatalf("the parse error echoed the signed query: %v", err)
		}
		if !strings.Contains(err.Error(), "invalid play_url") {
			t.Fatalf("the parse error must stay actionable: %v", err)
		}
	})
}

func TestDecodeToPlayback(t *testing.T) {
	body := wavFile(48000, 2, []int16{1000, 1000, 2000, 2000})
	pcm, err := DecodeToPlayback(body)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Two input frames at 48 kHz round to one output sample (s16le = 2 bytes).
	if len(pcm) != 2 {
		t.Fatalf("playback pcm length = %d", len(pcm))
	}
}

func TestDecodeNamesUnsupportedContainers(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{"ogg", []byte("OggS\x00\x02not really opus"), "Ogg"},
		{"mp3-id3", []byte("ID3\x04\x00\x00not really mp3"), "MP3"},
		{"mp3-frame", []byte{0xFF, 0xFB, 0x90, 0x00, 0x01, 0x02, 0x03, 0x04}, "MP3"},
		{"flac", []byte("fLaC\x00\x00\x00\x22rest"), "FLAC"},
		{"mp4", []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00"), "MP4/AAC"},
	} {
		_, _, err := DecodeWAV(tc.body)
		if err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
		if !errors.Is(err, ErrNotWAV) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error = %v, want a %s name", tc.name, err, tc.want)
		}
	}
}

func TestDecodeMediaL16BigEndianMono(t *testing.T) {
	const frames = 2400 // 100 ms at 24 kHz
	raw := make([]byte, frames*2)
	for i := range frames {
		binary.BigEndian.PutUint16(raw[i*2:], uint16(int16(1000)))
	}
	decoded, err := DecodeMedia(raw, "audio/l16;rate=24000;channels=1;endianness=big-endian")
	if err != nil {
		t.Fatalf("DecodeMedia: %v", err)
	}
	wantFrames := frames * PlaybackRate / 24000
	if len(decoded) != wantFrames*2 {
		t.Fatalf("decoded %d bytes, want %d", len(decoded), wantFrames*2)
	}
	for i := range wantFrames {
		got := int16(binary.LittleEndian.Uint16(decoded[i*2:]))
		if got < 998 || got > 1002 {
			t.Fatalf("sample %d = %d, want 1000", i, got)
		}
	}
}

func TestDecodeL16StereoDownmix(t *testing.T) {
	raw := make([]byte, 4)
	binary.BigEndian.PutUint16(raw[0:2], uint16(int16(1000)))
	binary.BigEndian.PutUint16(raw[2:4], uint16(int16(2000)))
	decoded := DecodeL16(raw, 2, true)
	if len(decoded) != 2 {
		t.Fatalf("decoded %d bytes, want 2", len(decoded))
	}
	if got := int16(binary.LittleEndian.Uint16(decoded)); got != 1500 {
		t.Fatalf("downmixed sample = %d, want 1500", got)
	}
}

type recordingTransport struct {
	request  HTTPRequest
	response *HTTPResponse
}

func (t *recordingTransport) Do(_ context.Context, req HTTPRequest, _ time.Duration) (*HTTPResponse, error) {
	t.request = req
	return t.response, nil
}

func TestFetchMediaSendsAuthorizationAndReturnsType(t *testing.T) {
	transport := &recordingTransport{response: &HTTPResponse{
		StatusCode: 200,
		Body:       []byte("abcdef"),
		Header:     map[string]string{"Content-Type": "audio/l16;rate=24000;channels=1;endianness=big-endian"},
	}}
	fetcher := &Fetch{Transport: transport}
	body, contentType, err := fetcher.FetchMedia(context.Background(),
		"https://vc.example/stream?stream_id=stream-1", "Bearer session-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "abcdef" {
		t.Fatalf("body = %q", body)
	}
	if !strings.HasPrefix(contentType, "audio/l16") {
		t.Fatalf("content type = %q", contentType)
	}
	if got := transport.request.Header["Authorization"]; got != "Bearer session-1" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := transport.request.Header["User-Agent"]; got != "voice-agent/1" {
		t.Fatalf("User-Agent = %q", got)
	}
}

// --- Synthetic MP4/M4A and WebM/Matroska fixture builders ---

func splitAACFixture(t *testing.T) (frames [][]byte, profile, sfIndex, channelConfig int) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(aacFixture)
	if err != nil {
		t.Fatal(err)
	}
	for pos := 0; pos+7 <= len(raw); {
		header := raw[pos : pos+7]
		if header[0] != 0xFF || header[1]&0xF6 != 0xF0 {
			t.Fatalf("fixture ADTS header = %x", header)
		}
		size := int(header[3]&3)<<11 | int(header[4])<<3 | int(header[5]>>5)
		if size <= 7 || pos+size > len(raw) {
			t.Fatalf("fixture ADTS frame size %d", size)
		}
		frames = append(frames, append([]byte(nil), raw[pos+7:pos+size]...))
		profile = int(header[2] >> 6)
		sfIndex = int(header[2]>>2) & 15
		channelConfig = int(header[2]&1)<<2 | int(header[3]>>6)
		pos += size
	}
	if len(frames) == 0 {
		t.Fatal("fixture has no AAC frames")
	}
	return frames, profile, sfIndex, channelConfig
}

type testBitWriter struct {
	buf []byte
	cur byte
	n   uint
}

func (b *testBitWriter) put(value uint32, bits uint) {
	for i := bits; i > 0; i-- {
		b.cur = b.cur<<1 | byte((value>>(i-1))&1)
		b.n++
		if b.n == 8 {
			b.buf = append(b.buf, b.cur)
			b.cur, b.n = 0, 0
		}
	}
}

func (b *testBitWriter) bytes() []byte {
	out := append([]byte(nil), b.buf...)
	if b.n > 0 {
		out = append(out, b.cur<<(8-b.n))
	}
	return out
}

func makeAACConfig(objectType, sfIndex, channelConfig int) []byte {
	var bits testBitWriter
	bits.put(uint32(objectType), 5)
	bits.put(uint32(sfIndex), 4)
	bits.put(uint32(channelConfig), 4)
	bits.put(0, 3) // GASpecificConfig flags: frame length, core coder, extension
	return bits.bytes()
}

func mp4Box(typ string, parts ...[]byte) []byte {
	size := 8
	for _, p := range parts {
		size += len(p)
	}
	out := make([]byte, 8, size)
	binary.BigEndian.PutUint32(out, uint32(size))
	copy(out[4:], typ)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func mpeg4Descriptor(tag byte, body []byte) []byte {
	out := []byte{tag}
	if len(body) < 0x80 {
		out = append(out, byte(len(body)))
	} else {
		out = append(out, byte(0x80|len(body)>>7), byte(len(body)&0x7F))
	}
	return append(out, body...)
}

func makeESDS(asc []byte) []byte {
	var decoder []byte
	decoder = append(decoder, 0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	decoder = append(decoder, mpeg4Descriptor(0x05, asc)...)
	var es []byte
	es = append(es, 0, 0, 0) // ES_ID and flags
	es = append(es, mpeg4Descriptor(0x04, decoder)...)
	es = append(es, mpeg4Descriptor(0x06, []byte{2})...)
	out := []byte{0, 0, 0, 0}
	return append(out, mpeg4Descriptor(0x03, es)...)
}

type mp4Options struct {
	entryType string
	asc       []byte
	moovFirst bool
	chunkSize int
	sinf      bool
	extraMoov []byte
	extraTop  []byte
}

func makeMP4(frames [][]byte, opts mp4Options) []byte {
	if opts.entryType == "" {
		opts.entryType = "mp4a"
	}
	ftyp := mp4Box("ftyp", []byte("M4A \x00\x00\x00\x00isomM4A "))
	entry := make([]byte, 28)
	binary.BigEndian.PutUint16(entry[6:], 1)
	binary.BigEndian.PutUint16(entry[16:], 1)
	binary.BigEndian.PutUint16(entry[18:], 16)
	binary.BigEndian.PutUint32(entry[24:], 16000<<16)
	children := mp4Box("esds", makeESDS(opts.asc))
	if opts.sinf {
		children = append(children, mp4Box("sinf", make([]byte, 8))...)
	}
	sampleEntry := mp4Box(opts.entryType, append(entry, children...))
	stsd := make([]byte, 8)
	binary.BigEndian.PutUint32(stsd[4:], 1)
	stsd = append(stsd, sampleEntry...)
	stsdBox := mp4Box("stsd", stsd)
	size := opts.chunkSize
	if size <= 0 || size > len(frames) {
		size = len(frames)
	}
	type chunk struct {
		start, count int
	}
	var chunks []chunk
	for i := 0; i < len(frames); i += size {
		n := min(size, len(frames)-i)
		chunks = append(chunks, chunk{i, n})
	}
	type stscEntry struct {
		firstChunk      uint32
		samplesPerChunk uint32
	}
	var stscEntries []stscEntry
	for i, c := range chunks {
		if i == 0 || stscEntries[len(stscEntries)-1].samplesPerChunk != uint32(c.count) {
			stscEntries = append(stscEntries, stscEntry{uint32(i + 1), uint32(c.count)})
		}
	}
	buildMoov := func(offsets []uint32) []byte {
		hdlr := mp4Box("hdlr", append(make([]byte, 8), append([]byte("soun"), make([]byte, 12)...)...))
		stsc := make([]byte, 8)
		binary.BigEndian.PutUint32(stsc[4:], uint32(len(stscEntries)))
		for _, e := range stscEntries {
			stsc = binary.BigEndian.AppendUint32(stsc, e.firstChunk)
			stsc = binary.BigEndian.AppendUint32(stsc, e.samplesPerChunk)
			stsc = binary.BigEndian.AppendUint32(stsc, 1)
		}
		stsz := make([]byte, 12)
		binary.BigEndian.PutUint32(stsz[8:], uint32(len(frames)))
		for _, frame := range frames {
			stsz = binary.BigEndian.AppendUint32(stsz, uint32(len(frame)))
		}
		stco := make([]byte, 8)
		binary.BigEndian.PutUint32(stco[4:], uint32(len(offsets)))
		for _, offset := range offsets {
			stco = binary.BigEndian.AppendUint32(stco, offset)
		}
		stbl := mp4Box("stbl",
			stsdBox,
			mp4Box("stsc", stsc),
			mp4Box("stsz", stsz),
			mp4Box("stco", stco),
		)
		minf := mp4Box("minf", stbl)
		mdia := mp4Box("mdia", hdlr, minf)
		trak := mp4Box("trak", mdia)
		moovParts := [][]byte{trak}
		if len(opts.extraMoov) > 0 {
			moovParts = append(moovParts, opts.extraMoov)
		}
		return mp4Box("moov", moovParts...)
	}
	placeholder := make([]uint32, len(chunks))
	moov := buildMoov(placeholder)
	base := len(ftyp) + len(moov) + 8
	if !opts.moovFirst {
		base = len(ftyp) + 8
	}
	offsets := make([]uint32, len(chunks))
	offset := base
	for i, c := range chunks {
		offsets[i] = uint32(offset)
		for _, frame := range frames[c.start : c.start+c.count] {
			offset += len(frame)
		}
	}
	moov = buildMoov(offsets)
	var mdatPayload []byte
	for _, frame := range frames {
		mdatPayload = append(mdatPayload, frame...)
	}
	mdat := mp4Box("mdat", mdatPayload)
	out := append([]byte(nil), ftyp...)
	if opts.moovFirst {
		out = append(out, moov...)
		out = append(out, mdat...)
	} else {
		out = append(out, mdat...)
		out = append(out, moov...)
	}
	if len(opts.extraTop) > 0 {
		out = append(out, opts.extraTop...)
	}
	return out
}

func TestMP4AACDecodesSyntheticFixtures(t *testing.T) {
	frames, profile, sfIndex, channelConfig := splitAACFixture(t)
	asc := makeAACConfig(int(profile)+1, sfIndex, channelConfig)
	raw, err := base64.StdEncoding.DecodeString(aacFixture)
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	err = codec.DecodeAAC(bytes.NewReader(raw), codecResampler, func(p []byte) error {
		want = append(want, p...)
		return nil
	})
	if errors.Is(err, codec.ErrAACUnavailable) {
		t.Skip(err)
	}
	if err != nil || len(want) == 0 {
		t.Fatalf("fixture decoded %d bytes: %v", len(want), err)
	}
	for _, tc := range []struct {
		name string
		opts mp4Options
	}{
		{"faststart-single-chunk", mp4Options{asc: asc, moovFirst: true}},
		{"faststart-multi-chunk", mp4Options{asc: asc, moovFirst: true, chunkSize: 2}},
		{"moov-after-mdat", mp4Options{asc: asc, moovFirst: false, chunkSize: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mp4 := makeMP4(frames, tc.opts)
			got, err := DecodeToPlayback(mp4)
			if err != nil {
				t.Fatalf("DecodeToPlayback: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("DecodeToPlayback PCM (%d bytes) differs from ADTS decode (%d bytes)", len(got), len(want))
			}
			// DecodeMedia must sniff the container ahead of a mislabeled PCM type.
			mediaOut, err := DecodeMedia(mp4, "audio/l16;rate=24000")
			if err != nil || !bytes.Equal(mediaOut, want) {
				t.Fatalf("DecodeMedia PCM=%d error=%v", len(mediaOut), err)
			}
			transport := &recordingTransport{response: &HTTPResponse{
				StatusCode: 200,
				Header:     map[string]string{"content-type": "audio/mp4"},
				Body:       mp4,
			}}
			fetch := &Fetch{Transport: transport}
			var streamed []byte
			err = fetch.StreamMedia(context.Background(), "https://media.example/clip.m4a", "", func(p []byte) error {
				streamed = append(streamed, p...)
				return nil
			})
			if err != nil || !bytes.Equal(streamed, want) {
				t.Fatalf("StreamMedia PCM=%d error=%v", len(streamed), err)
			}
		})
	}
}

func TestMP4RejectsUnsupportedVariants(t *testing.T) {
	frames, profile, sfIndex, channelConfig := splitAACFixture(t)
	asc := makeAACConfig(int(profile)+1, sfIndex, channelConfig)
	valid := makeMP4(frames, mp4Options{asc: asc, moovFirst: true})
	heAsc := makeAACConfig(5, sfIndex, channelConfig)
	outsideMdat := append([]byte(nil), valid...)
	stcoIdx := bytes.Index(outsideMdat, []byte("stco"))
	if stcoIdx < 0 || stcoIdx+16 > len(outsideMdat) {
		t.Fatal("fixture has no stco box")
	}
	binary.BigEndian.PutUint32(outsideMdat[stcoIdx+12:], 0)
	stscOvercount := append([]byte(nil), valid...)
	stscIdx := bytes.Index(stscOvercount, []byte("stsc"))
	if stscIdx < 0 || stscIdx+24 > len(stscOvercount) {
		t.Fatal("fixture has no stsc box")
	}
	stscSamples := binary.BigEndian.Uint32(stscOvercount[stscIdx+16:])
	binary.BigEndian.PutUint32(stscOvercount[stscIdx+16:], stscSamples+1)
	sampleCountOverLimit := append([]byte(nil), valid...)
	stszIdx := bytes.Index(sampleCountOverLimit, []byte("stsz"))
	if stszIdx < 0 || stszIdx+16 > len(sampleCountOverLimit) {
		t.Fatal("fixture has no stsz box")
	}
	binary.BigEndian.PutUint32(sampleCountOverLimit[stszIdx+8:], 1)
	binary.BigEndian.PutUint32(sampleCountOverLimit[stszIdx+12:], mp4MaxSamples+1)
	cases := []struct {
		name string
		body []byte
	}{
		{"sample-outside-mdat", outsideMdat},
		{"stsc-sample-overcount", stscOvercount},
		{"sample-count-over-limit", sampleCountOverLimit},
		{"encrypted-sample-entry", makeMP4(frames, mp4Options{asc: asc, moovFirst: true, entryType: "enca"})},
		{"sample-entry-sinf", makeMP4(frames, mp4Options{asc: asc, moovFirst: true, sinf: true})},
		{"fragmented-moof", makeMP4(frames, mp4Options{asc: asc, moovFirst: true, extraTop: mp4Box("moof", make([]byte, 8))})},
		{"fragmented-mvex", makeMP4(frames, mp4Options{asc: asc, moovFirst: true, extraMoov: mp4Box("mvex", make([]byte, 8))})},
		{"unsupported-codec", makeMP4(frames, mp4Options{asc: asc, moovFirst: true, entryType: "alac"})},
		{"he-aac", makeMP4(frames, mp4Options{asc: heAsc, moovFirst: true})},
		{"truncated", valid[:len(valid)-20]},
		{"invalid-ftyp", []byte("\x00\x00\x00\x08ftyp")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeToPlayback(tc.body); !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("error = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

func ebmlIDBytes(id uint32) []byte {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], id)
	n := 4
	for n > 1 && buf[4-n] == 0 {
		n--
	}
	return append([]byte(nil), buf[4-n:]...)
}

func ebmlSignedVint(delta int) []byte {
	for length := 1; length <= 8; length++ {
		bias := (1 << (7*length - 1)) - 1
		v := delta + bias
		if v >= 0 && v < (1<<(7*length))-1 {
			raw := uint64(v) | uint64(1)<<(7*length)
			out := make([]byte, length)
			for i := length - 1; i >= 0; i-- {
				out[i] = byte(raw)
				raw >>= 8
			}
			return out
		}
	}
	panic("delta too large")
}

func ebmlVintSize(n int) []byte {
	for length := 1; length <= 8; length++ {
		if length == 8 || n < (1<<(7*length))-1 {
			v := uint64(n) | uint64(1)<<(7*length)
			out := make([]byte, length)
			for i := length - 1; i >= 0; i-- {
				out[i] = byte(v)
				v >>= 8
			}
			return out
		}
	}
	panic("size too large")
}

func ebmlElement(id uint32, parts ...[]byte) []byte {
	var content []byte
	for _, p := range parts {
		content = append(content, p...)
	}
	out := append([]byte(nil), ebmlIDBytes(id)...)
	out = append(out, ebmlVintSize(len(content))...)
	return append(out, content...)
}

func ebmlUintContent(v uint64) []byte {
	if v == 0 {
		return []byte{0}
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 8 && buf[i] == 0 {
		i++
	}
	return append([]byte(nil), buf[i:]...)
}

func ebmlUintElement(id uint32, v uint64) []byte {
	return ebmlElement(id, ebmlUintContent(v))
}

func ebmlStringElement(id uint32, s string) []byte {
	return ebmlElement(id, []byte(s))
}

func testOpusHead(channels int, preSkip uint16) []byte {
	h := make([]byte, 19)
	copy(h, "OpusHead")
	h[8] = 1
	h[9] = byte(channels)
	binary.LittleEndian.PutUint16(h[10:], preSkip)
	binary.LittleEndian.PutUint32(h[12:], 48000)
	h[18] = 0
	return h
}

func testOpusPackets(t *testing.T, count int) [][]byte {
	t.Helper()
	enc, err := opus.NewEncoder()
	if errors.Is(err, opus.ErrUnavailable) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	packets := make([][]byte, 0, count)
	for i := range count {
		pcm := make([]byte, opus.FrameSamples*2)
		for s := range opus.FrameSamples {
			v := int16(6000 * math.Sin(2*math.Pi*440*float64(i*opus.FrameSamples+s)/16000))
			binary.LittleEndian.PutUint16(pcm[s*2:], uint16(v))
		}
		packet, err := enc.Encode(pcm)
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, append([]byte(nil), packet...))
	}
	return packets
}

type webmTestTrack struct {
	number       uint64
	trackType    uint64
	codec        string
	codecPrivate []byte
	channels     int
	encoded      bool
	codecDelay   uint64
}

func makeWebMTrack(tr webmTestTrack) []byte {
	var content []byte
	content = append(content, ebmlUintElement(emlTrackNumberID, tr.number)...)
	content = append(content, ebmlUintElement(emlTrackTypeID, tr.trackType)...)
	content = append(content, ebmlStringElement(emlCodecIDID, tr.codec)...)
	if len(tr.codecPrivate) > 0 {
		content = append(content, ebmlElement(emlCodecPrivateID, tr.codecPrivate)...)
	}
	if tr.codecDelay > 0 {
		content = append(content, ebmlUintElement(emlCodecDelayID, tr.codecDelay)...)
	}
	if tr.channels > 0 {
		content = append(content, ebmlElement(emlAudioID, ebmlUintElement(emlChannelsID, uint64(tr.channels)))...)
	}
	if tr.encoded {
		enc := ebmlElement(emlContentEncodingID, ebmlElement(0x5033, []byte{0x05, 0x00}))
		content = append(content, ebmlElement(emlContentEncodingsID, enc)...)
	}
	return ebmlElement(emlTrackEntryID, content)
}

func webmBlockContent(track byte, flags byte, payload []byte) []byte {
	out := []byte{0x80 | track, 0, 0, flags}
	return append(out, payload...)
}

func webmSimpleBlock(track byte, flags byte, payload []byte) []byte {
	return ebmlElement(emlSimpleBlockID, webmBlockContent(track, flags, payload))
}

func makeWebM(tracks []webmTestTrack, clusters [][]byte, unknownCluster bool) []byte {
	header := ebmlElement(emlHeaderID, ebmlStringElement(emlDocTypeID, "webm"))
	info := ebmlElement(emlInfoID, ebmlUintElement(0x2AD7B1, 1000000))
	var trackContent []byte
	for _, tr := range tracks {
		trackContent = append(trackContent, makeWebMTrack(tr)...)
	}
	tracksElem := ebmlElement(emlTracksID, trackContent)
	var clusterContent []byte
	for i, cluster := range clusters {
		if unknownCluster && i == len(clusters)-1 {
			clusterContent = append(clusterContent, ebmlIDBytes(emlClusterID)...)
			clusterContent = append(clusterContent, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
			clusterContent = append(clusterContent, cluster...)
			continue
		}
		clusterContent = append(clusterContent, ebmlElement(emlClusterID, ebmlUintElement(emlTimecodeID, 0), cluster)...)
	}
	segment := ebmlElement(emlSegmentID, info, tracksElem, clusterContent)
	return append(header, segment...)
}

func webmOpusTrack(channels int, preSkip uint16, encoded bool) webmTestTrack {
	return webmTestTrack{number: 1, trackType: 2, codec: "A_OPUS", codecPrivate: testOpusHead(channels, preSkip), channels: channels, encoded: encoded}
}

func TestWebMOpusDecodesSyntheticFixtures(t *testing.T) {
	packets := testOpusPackets(t, 4)
	track := webmOpusTrack(1, 0, false)
	t.Run("simple-blocks", func(t *testing.T) {
		var blocks [][]byte
		for _, packet := range packets {
			blocks = append(blocks, webmSimpleBlock(1, 0x80, packet))
		}
		doc := makeWebM([]webmTestTrack{track}, [][]byte{bytes.Join(blocks, nil)}, false)
		got, err := DecodeToPlayback(doc)
		if errors.Is(err, opus.ErrUnavailable) {
			t.Skip(err)
		}
		if err != nil || len(got) != len(packets)*opus.FrameSamples*2 {
			t.Fatalf("DecodeToPlayback PCM=%d want=%d error=%v", len(got), len(packets)*opus.FrameSamples*2, err)
		}
		transport := &recordingTransport{response: &HTTPResponse{
			StatusCode: 200,
			Header:     map[string]string{"content-type": "audio/webm"},
			Body:       doc,
		}}
		fetch := &Fetch{Transport: transport}
		var streamed []byte
		err = fetch.StreamMedia(context.Background(), "https://media.example/clip.webm", "", func(p []byte) error {
			streamed = append(streamed, p...)
			return nil
		})
		if err != nil || !bytes.Equal(streamed, got) {
			t.Fatalf("StreamMedia PCM=%d error=%v", len(streamed), err)
		}
	})
	t.Run("xiph-laced-block", func(t *testing.T) {
		payload := []byte{1, byte(len(packets[0]))}
		payload = append(payload, packets[0]...)
		payload = append(payload, packets[1]...)
		block := webmSimpleBlock(1, 0x82, payload) // Xiph lacing
		doc := makeWebM([]webmTestTrack{track}, [][]byte{block}, false)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) != 2*opus.FrameSamples*2 {
			t.Fatalf("laced PCM=%d error=%v", len(got), err)
		}
	})
	t.Run("ebml-laced-block", func(t *testing.T) {
		payload := []byte{2}
		payload = append(payload, ebmlVintSize(len(packets[0]))...)
		payload = append(payload, ebmlSignedVint(len(packets[1])-len(packets[0]))...)
		for _, packet := range packets[:3] {
			payload = append(payload, packet...)
		}
		block := webmSimpleBlock(1, 0x86, payload) // EBML lacing
		doc := makeWebM([]webmTestTrack{track}, [][]byte{block}, false)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) != 3*opus.FrameSamples*2 {
			t.Fatalf("ebml-laced PCM=%d error=%v", len(got), err)
		}
	})
	t.Run("fixed-laced-block", func(t *testing.T) {
		payload := []byte{1}
		payload = append(payload, packets[0]...)
		payload = append(payload, packets[0]...)
		block := webmSimpleBlock(1, 0x84, payload) // fixed-size lacing
		doc := makeWebM([]webmTestTrack{track}, [][]byte{block}, false)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) != 2*opus.FrameSamples*2 {
			t.Fatalf("fixed-laced PCM=%d error=%v", len(got), err)
		}
	})
	t.Run("discard-padding", func(t *testing.T) {
		payload := []byte{1, byte(len(packets[0]))}
		payload = append(payload, packets[0]...)
		payload = append(payload, packets[1]...)
		var blockGroup []byte
		blockGroup = append(blockGroup, ebmlElement(emlBlockID, webmBlockContent(1, 0x82, payload))...)
		padding := make([]byte, 8)
		binary.BigEndian.PutUint64(padding, uint64(20_000_000))
		blockGroup = append(blockGroup, ebmlElement(emlDiscardPaddingID, padding)...)
		doc := makeWebM([]webmTestTrack{track}, [][]byte{ebmlElement(emlBlockGroupID, blockGroup)}, false)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) != opus.FrameSamples*2 {
			t.Fatalf("discard-padding PCM=%d error=%v", len(got), err)
		}
	})
	t.Run("pre-skip", func(t *testing.T) {
		doc := makeWebM([]webmTestTrack{webmOpusTrack(1, 480, false)},
			[][]byte{webmSimpleBlock(1, 0x80, packets[0])}, false)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) != (opus.FrameSamples*3-480)*2/3 {
			t.Fatalf("pre-skip PCM=%d error=%v", len(got), err)
		}
	})
	t.Run("unknown-size-cluster", func(t *testing.T) {
		doc := makeWebM([]webmTestTrack{track},
			[][]byte{webmSimpleBlock(1, 0x80, packets[0])}, true)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) == 0 {
			t.Fatalf("unknown-size cluster PCM=%d error=%v", len(got), err)
		}
	})
	t.Run("large-video-block-skipped", func(t *testing.T) {
		videoTrack := webmTestTrack{number: 2, trackType: 1, codec: "V_VP9"}
		videoBlock := webmSimpleBlock(2, 0x80, make([]byte, webmMaxBlockBytes+32))
		audioBlock := webmSimpleBlock(1, 0x80, packets[0])
		doc := makeWebM([]webmTestTrack{videoTrack, track},
			[][]byte{append(audioBlock, videoBlock...)}, false)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) != opus.FrameSamples*2 {
			t.Fatalf("large video block PCM=%d error=%v", len(got), err)
		}
	})
	t.Run("multiple-clusters", func(t *testing.T) {
		doc := makeWebM([]webmTestTrack{track}, [][]byte{
			webmSimpleBlock(1, 0x80, packets[0]),
			webmSimpleBlock(1, 0x80, packets[1]),
		}, false)
		got, err := DecodeToPlayback(doc)
		if err != nil || len(got) != 2*opus.FrameSamples*2 {
			t.Fatalf("multiple clusters PCM=%d error=%v", len(got), err)
		}
	})
}

func TestWebMRejectsUnsupportedVariants(t *testing.T) {
	packets := testOpusPackets(t, 1)
	block := webmSimpleBlock(1, 0x80, packets[0])
	valid := makeWebM([]webmTestTrack{webmOpusTrack(1, 0, false)}, [][]byte{block}, false)
	truncatedUnknownCluster := makeWebM([]webmTestTrack{webmOpusTrack(1, 0, false)},
		[][]byte{append(append([]byte(nil), block...), 0xA3)}, true)
	header := ebmlElement(emlHeaderID, ebmlStringElement(emlDocTypeID, "webm"))
	tracks := ebmlElement(emlTracksID, makeWebMTrack(webmOpusTrack(1, 0, false)))
	cluster := ebmlElement(emlClusterID, ebmlUintElement(emlTimecodeID, 0), block)
	truncatedUnknownSegment := append([]byte(nil), header...)
	truncatedUnknownSegment = append(truncatedUnknownSegment, ebmlIDBytes(emlSegmentID)...)
	truncatedUnknownSegment = append(truncatedUnknownSegment, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
	truncatedUnknownSegment = append(truncatedUnknownSegment, tracks...)
	truncatedUnknownSegment = append(truncatedUnknownSegment, cluster...)
	truncatedUnknownSegment = append(truncatedUnknownSegment, 0xA3)
	emptyFixedLacing := makeWebM([]webmTestTrack{webmOpusTrack(1, 0, false)}, [][]byte{
		append(append([]byte(nil), block...), webmSimpleBlock(1, 0x84, []byte{1})...),
	}, false)
	cases := []struct {
		name string
		body []byte
	}{
		{"truncated-unknown-cluster-header", truncatedUnknownCluster},
		{"truncated-unknown-segment-header", truncatedUnknownSegment},
		{"empty-fixed-lacing-after-audio", emptyFixedLacing},
		{"vorbis", makeWebM([]webmTestTrack{{number: 1, trackType: 2, codec: "A_VORBIS", channels: 1}}, [][]byte{block}, false)},
		{"encrypted", makeWebM([]webmTestTrack{webmOpusTrack(1, 0, true)}, [][]byte{block}, false)},
		{"video-only", makeWebM([]webmTestTrack{{number: 1, trackType: 1, codec: "V_VP9"}}, [][]byte{block}, false)},
		{"missing-tracks", makeWebM(nil, [][]byte{block}, false)},
		{"channels-mismatch", makeWebM([]webmTestTrack{func() webmTestTrack {
			tr := webmOpusTrack(1, 0, false)
			tr.channels = 2
			return tr
		}()}, [][]byte{block}, false)},
		{"truncated", valid[:len(valid)-10]},
		{"not-ebml", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeToPlayback(tc.body); !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("error = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

func TestContainerDecodingHonorsCancellation(t *testing.T) {
	packets := testOpusPackets(t, 2)
	webm := makeWebM([]webmTestTrack{webmOpusTrack(1, 0, false)}, [][]byte{
		webmSimpleBlock(1, 0x80, packets[0]),
		webmSimpleBlock(1, 0x80, packets[1]),
	}, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := streamWebM(ctx, bytes.NewReader(webm), func([]byte) error { return nil }); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("streamWebM canceled error = %v", err)
	}
	frames, profile, sfIndex, channelConfig := splitAACFixture(t)
	mp4 := makeMP4(frames, mp4Options{asc: makeAACConfig(int(profile)+1, sfIndex, channelConfig), moovFirst: true})
	transport := &recordingTransport{response: &HTTPResponse{StatusCode: 200, Body: mp4}}
	fetch := &Fetch{Transport: transport}
	err := fetch.StreamMedia(ctx, "https://media.example/clip.m4a", "", func([]byte) error { return nil })
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("StreamMedia MP4 canceled error = %v", err)
	}
}
