// Command wakeprobe feeds 16 kHz mono 16-bit PCM through the daemon's
// wake-word detector on the host and prints per-hop scores and detections.
//
// It is a developer harness: the same audio scored by two builds (for example
// before and after a kernel change) must produce identical -dump files. Input
// is raw PCM on stdin by default, so a live microphone works:
//
//	rec -q -r 16000 -c 1 -b 16 -e signed -t raw - | wakeprobe -record take.wav
//
// A path argument (or -in) reads a file instead; a .wav file must be 16 kHz
// mono 16-bit PCM, anything else is raw PCM. Detection runs through
// wakeword.NewEnsembleRunner over wakeword.NewEnsemble, the same objects the
// daemon wires, with a manual clock driven by stream time so the cooldown
// behaves the same on a file as on live audio. The capture DSP chain is not
// applied: the input is scored as given. Audio never leaves the machine.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"capsulad/internal/audio"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/wakeword"
)

// buildLabel names the variant of this binary, set at build time with
// -ldflags '-X main.buildLabel=before'.
var buildLabel = "dev"

const (
	sampleRate = 16000
	hopSamples = 1280 // 80 ms, the runner's window
	hopBytes   = hopSamples * 2
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "wakeprobe:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		inPath     = flag.String("in", "", "input file (.wav, or raw s16le 16 kHz mono); default stdin")
		modelPath  = flag.String("model", "", "classifier artifact JSON (default: the bundled words)")
		threshold  = flag.Float64("threshold", 0, "override the model's calibrated threshold (0 keeps it)")
		quiet      = flag.Bool("quiet", false, "print only detections and the summary")
		dumpPath   = flag.String("dump", "", "write every hop's exact scores to this file for diffing")
		recordPath = flag.String("record", "", "save the PCM that was processed to this .wav file")
		label      = flag.String("label", buildLabel, "variant name printed on every report line")
	)
	flag.Parse()
	if flag.NArg() > 1 || (flag.NArg() == 1 && *inPath != "") {
		return errors.New("give at most one input, as -in or as an argument")
	}
	if flag.NArg() == 1 {
		*inPath = flag.Arg(0)
	}
	if *inPath == "-" {
		*inPath = ""
	}

	clfs, err := loadClassifiers(*modelPath)
	if err != nil {
		return err
	}
	if *threshold != 0 && (*threshold <= 0 || *threshold >= 1) {
		return fmt.Errorf("-threshold %v must be in (0,1)", *threshold)
	}

	src, closeSrc, name, err := openInput(*inPath)
	if err != nil {
		return err
	}
	defer closeSrc()

	ident := identity(*label)
	p, err := newProbe(clfs, *threshold, os.Stdout, *quiet)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wakeprobe [%s] input=%s\n", ident, name)
	for i, spec := range p.specs {
		fmt.Fprintf(os.Stderr, "wakeprobe [%s] model=%s (%s) threshold=%.4g\n", ident, spec.ModelID, clfs[i].Display, spec.Threshold)
	}

	if *dumpPath != "" {
		f, err := os.Create(*dumpPath)
		if err != nil {
			return err
		}
		w := bufio.NewWriter(f)
		defer func() { w.Flush(); f.Close() }()
		// Identity lines start with '#' so a before/after diff can drop them.
		fmt.Fprintf(w, "# wakeprobe %s\n# input %s\n", ident, name)
		for _, spec := range p.specs {
			fmt.Fprintf(w, "# model %s threshold %.9g\n", spec.ModelID, spec.Threshold)
		}
		p.dump = w
	}
	if *recordPath != "" {
		rec, err := createWAV(*recordPath)
		if err != nil {
			return err
		}
		defer func() {
			if err := rec.Close(); err != nil {
				fmt.Fprintln(os.Stderr, "wakeprobe:", err)
			} else {
				fmt.Fprintf(os.Stderr, "wakeprobe: recorded %.2f s to %s\n", float64(rec.samples)/sampleRate, *recordPath)
			}
		}()
		p.record = rec
	}

	// Read on a separate goroutine so Ctrl-C ends the run cleanly (summary,
	// finalized -record file) even while a pipe read is blocked.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	chunks := make(chan []byte, 16)
	readErr := make(chan error, 1)
	go func() {
		defer close(chunks)
		for {
			buf := make([]byte, hopBytes)
			n, err := io.ReadFull(src, buf)
			if n > 0 {
				chunks <- buf[:n&^1]
			}
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					err = nil
				}
				readErr <- err
				return
			}
		}
	}()
loop:
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "wakeprobe: interrupted")
			break loop
		case buf, ok := <-chunks:
			if !ok {
				if err := <-readErr; err != nil {
					return fmt.Errorf("reading %s: %w", name, err)
				}
				break loop
			}
			if err := p.feed(buf); err != nil {
				return err
			}
		}
	}
	p.summary(os.Stdout, ident)
	return nil
}

// loadClassifiers returns the bundled words, or the one artifact at path, both
// through the package's validating decoder.
func loadClassifiers(path string) ([]*wakeword.Classifier, error) {
	if path != "" {
		clf, err := wakeword.LoadClassifier(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return []*wakeword.Classifier{clf}, nil
	}
	bundled, err := wakeword.BundledArtifacts()
	if err != nil {
		return nil, err
	}
	var out []*wakeword.Classifier
	for _, artifact := range bundled {
		clf, err := wakeword.DecodeClassifier(artifact.Raw)
		if err != nil {
			return nil, err
		}
		out = append(out, clf)
	}
	if len(out) == 0 {
		return nil, errors.New("this build bundles no wake word; pass -model")
	}
	return out, nil
}

// identity names this binary: the label plus the VCS revision it was built
// from, so two variants in two terminals cannot be confused.
func identity(label string) string {
	rev, dirty := "unknown", ""
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
				if len(rev) > 12 {
					rev = rev[:12]
				}
			case "vcs.modified":
				if s.Value == "true" {
					dirty = "+dirty"
				}
			}
		}
	}
	return fmt.Sprintf("%s %s%s", label, rev, dirty)
}

// probe drives one runner and records what it decided.
type probe struct {
	clock  *ids.Clock
	mgr    *wakeword.Manager
	runner *wakeword.Runner
	engine *tapEngine
	specs  []wakeword.DetectionSpec
	names  map[string]string

	out    io.Writer
	quiet  bool
	dump   *bufio.Writer
	record *wavWriter

	samples   int64 // stream position, in samples
	frames    uint64
	hops      int
	busy      time.Duration // time spent inside the detector
	maxScore  float64
	maxAt     float64
	maxModel  string
	fired     []string
	detection *wakeword.Activation
}

// tapEngine passes through to the ensemble and keeps the last scores the
// runner saw, so the probe can print them.
type tapEngine struct {
	*wakeword.Ensemble
	last   []float64
	scored bool
}

func (e *tapEngine) Process(samples []int16) []float64 {
	scores := e.Ensemble.Process(samples)
	copy(e.last, scores)
	e.scored = true
	return scores
}

func newProbe(clfs []*wakeword.Classifier, threshold float64, out io.Writer, quiet bool) (*probe, error) {
	ensemble, err := wakeword.NewEnsemble(clfs)
	if err != nil {
		return nil, err
	}
	clock := ids.NewManualClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		return nil, err
	}
	p := &probe{clock: clock, out: out, quiet: quiet, names: map[string]string{}}
	models := make([]wakeword.Model, 0, len(clfs))
	for _, clf := range clfs {
		t := clf.Threshold
		if threshold != 0 {
			t = threshold
		}
		p.specs = append(p.specs, wakeword.DetectionSpec{ModelID: clf.ID, Threshold: t})
		p.names[clf.ID] = clf.Display
		models = append(models, wakeword.Model{
			ID: clf.ID, DisplayName: clf.Display, Language: clf.Language, EngineID: "oww",
			Available: true, Enabled: true, Threshold: t,
		})
	}
	p.mgr = wakeword.NewManager(context.Background(), clock, logs, models)
	p.mgr.SetEnabled(true)
	p.mgr.SetOnFire(func(a wakeword.Activation) { p.detection = &a })
	p.engine = &tapEngine{Ensemble: ensemble, last: make([]float64, len(clfs))}
	// The same constructor and options the daemon uses (MinConsecutive 2,
	// default cooldown), declaring the processed tap the daemon declares.
	p.runner = wakeword.NewEnsembleRunner(p.mgr, p.engine, p.specs, wakeword.RunnerOptions{
		MinConsecutive: 2, ProcessingTap: audio.CaptureProcessingTap,
	})
	return p, nil
}

// feed processes one chunk of at most one hop. A short final chunk is buffered
// by the runner and never completes a window, exactly as on the device.
func (p *probe) feed(pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	if p.record != nil {
		if err := p.record.Write(pcm); err != nil {
			return err
		}
	}
	p.samples += int64(len(pcm) / 2)
	p.frames++
	// Stream time drives the cooldown; +1 ns keeps the first instant non-zero.
	p.clock.Set(uint64(p.samples)*uint64(time.Second)/sampleRate + 1)
	p.engine.scored = false
	p.detection = nil
	start := time.Now()
	p.runner.HandleFrame(audio.Frame{
		PCM: pcm, RateHz: sampleRate, Sequence: p.frames,
		ProcessingTap: audio.CaptureProcessingTap,
	})
	p.busy += time.Since(start)
	if !p.engine.scored {
		return nil
	}
	p.hops++
	t := float64(p.samples) / sampleRate
	for i, s := range p.engine.last {
		if s > p.maxScore {
			p.maxScore, p.maxAt, p.maxModel = s, t, p.specs[i].ModelID
		}
	}
	if p.dump != nil {
		fmt.Fprintf(p.dump, "%d %d", p.hops, p.samples)
		for _, s := range p.engine.last {
			fmt.Fprintf(p.dump, " %016x %.17g", math.Float64bits(s), s)
		}
		if p.detection != nil {
			fmt.Fprintf(p.dump, " fire=%s", p.detection.ModelID)
		}
		fmt.Fprintln(p.dump)
	}
	if !p.quiet {
		var b strings.Builder
		fmt.Fprintf(&b, "t=%8.3fs", t)
		for i, s := range p.engine.last {
			mark := " "
			if s >= p.specs[i].Threshold {
				mark = "*"
			}
			fmt.Fprintf(&b, "  %s=%.4f%s", p.specs[i].ModelID, s, mark)
		}
		fmt.Fprintln(p.out, b.String())
	}
	if d := p.detection; d != nil {
		score, thr := 0.0, 0.0
		for i, spec := range p.specs {
			if spec.ModelID == d.ModelID {
				score, thr = p.engine.last[i], spec.Threshold
			}
		}
		p.fired = append(p.fired, fmt.Sprintf("%.3fs %s", t, d.ModelID))
		fmt.Fprintf(p.out, ">>> DETECTED t=%.3fs model=%s (%s) score=%.4g threshold=%.4g\n",
			t, d.ModelID, p.names[d.ModelID], score, thr)
	}
	return nil
}

func (p *probe) summary(w io.Writer, ident string) {
	audioSec := float64(p.samples) / sampleRate
	rtf := 0.0
	if audioSec > 0 {
		rtf = p.busy.Seconds() / audioSec
	}
	var ru syscall.Rusage
	cpu := 0.0
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
		cpu = time.Duration(ru.Utime.Nano() + ru.Stime.Nano()).Seconds()
	}
	fmt.Fprintf(w, "summary [%s]: audio=%.2fs hops=%d max=%.6g", ident, audioSec, p.hops, p.maxScore)
	if p.maxModel != "" {
		fmt.Fprintf(w, " (%s at %.3fs)", p.maxModel, p.maxAt)
	}
	fmt.Fprintf(w, " detections=%d", len(p.fired))
	if len(p.fired) > 0 {
		fmt.Fprintf(w, " [%s]", strings.Join(p.fired, ", "))
	}
	fmt.Fprintf(w, "\nsummary [%s]: detector=%.3fs rtf=%.4f (detector seconds per audio second), process cpu=%.3fs\n",
		ident, p.busy.Seconds(), rtf, cpu)
}

// openInput returns the PCM stream: stdin, a raw file, or the data chunk of a
// validated WAV file.
func openInput(path string) (io.Reader, func(), string, error) {
	if path == "" {
		return bufio.NewReaderSize(os.Stdin, hopBytes), func() {}, "stdin", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, "", err
	}
	r := bufio.NewReader(f)
	if !strings.HasSuffix(strings.ToLower(path), ".wav") {
		return r, func() { f.Close() }, path, nil
	}
	data, err := wavData(r, path)
	if err != nil {
		f.Close()
		return nil, nil, "", err
	}
	return data, func() { f.Close() }, path, nil
}

// wavData validates a RIFF/WAVE header and returns a reader over its data
// chunk. Like waketrain, it refuses anything but 16 kHz mono 16-bit PCM rather
// than resampling: the detector must see the device's capture format.
func wavData(r *bufio.Reader, path string) (io.Reader, error) {
	var header [12]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, fmt.Errorf("%s: reading RIFF header: %w", path, err)
	}
	if string(header[0:4]) != "RIFF" || string(header[8:12]) != "WAVE" {
		return nil, fmt.Errorf("%s: not a RIFF/WAVE file", path)
	}
	haveFMT := false
	for {
		var chunk [8]byte
		if _, err := io.ReadFull(r, chunk[:]); err != nil {
			return nil, fmt.Errorf("%s: no data chunk: %w", path, err)
		}
		size := int64(binary.LittleEndian.Uint32(chunk[4:]))
		switch string(chunk[0:4]) {
		case "fmt ":
			if size < 16 || size > 4096 {
				return nil, fmt.Errorf("%s: fmt chunk is %d bytes", path, size)
			}
			raw := make([]byte, size)
			if _, err := io.ReadFull(r, raw); err != nil {
				return nil, fmt.Errorf("%s: reading fmt chunk: %w", path, err)
			}
			format := binary.LittleEndian.Uint16(raw[0:])
			chans := binary.LittleEndian.Uint16(raw[2:])
			rate := binary.LittleEndian.Uint32(raw[4:])
			bits := binary.LittleEndian.Uint16(raw[14:])
			if format != 1 || chans != 1 || rate != sampleRate || bits != 16 {
				return nil, fmt.Errorf("%s: format %d, %d Hz, %d channel(s), %d-bit; want PCM 16000 Hz mono 16-bit (convert with: sox in.wav -r 16000 -c 1 -b 16 -e signed out.wav)",
					path, format, rate, chans, bits)
			}
			haveFMT = true
		case "data":
			if !haveFMT {
				return nil, fmt.Errorf("%s: data chunk before fmt chunk", path)
			}
			return io.LimitReader(r, size), nil
		default:
			if _, err := io.CopyN(io.Discard, r, size+size%2); err != nil {
				return nil, fmt.Errorf("%s: skipping %q chunk: %w", path, chunk[0:4], err)
			}
			continue
		}
		if size%2 == 1 {
			if _, err := r.Discard(1); err != nil {
				return nil, fmt.Errorf("%s: reading chunk padding: %w", path, err)
			}
		}
	}
}

// wavWriter streams a 16 kHz mono 16-bit WAV and patches the sizes on Close,
// so a recording stopped with Ctrl-C is still a valid file.
type wavWriter struct {
	f       *os.File
	w       *bufio.Writer
	samples int64
}

func createWAV(path string) (*wavWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w := &wavWriter{f: f, w: bufio.NewWriter(f)}
	if _, err := w.w.Write(wavHeader(0)); err != nil {
		f.Close()
		return nil, err
	}
	return w, nil
}

func (w *wavWriter) Write(pcm []byte) error {
	_, err := w.w.Write(pcm)
	w.samples += int64(len(pcm) / 2)
	return err
}

func (w *wavWriter) Close() error {
	err := w.w.Flush()
	if err == nil {
		_, err = w.f.WriteAt(wavHeader(w.samples*2), 0)
	}
	if cerr := w.f.Close(); err == nil {
		err = cerr
	}
	return err
}

func wavHeader(dataBytes int64) []byte {
	h := make([]byte, 44)
	copy(h[0:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], uint32(36+dataBytes))
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1) // PCM
	binary.LittleEndian.PutUint16(h[22:], 1) // mono
	binary.LittleEndian.PutUint32(h[24:], sampleRate)
	binary.LittleEndian.PutUint32(h[28:], sampleRate*2)
	binary.LittleEndian.PutUint16(h[32:], 2)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], uint32(dataBytes))
	return h
}
