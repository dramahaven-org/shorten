// Command fingerprint measures how far a derived video has moved from its
// source, using the same two signals a rights system keys on: a perceptual
// frame hash and a Chromaprint audio fingerprint.
//
// It samples by normalised position, so a constant speed change does not by
// itself look like a difference. The audio comparison searches a stretch/lag
// window for the most favourable alignment before reporting, which is what a
// real matcher does; a high score after that search is the honest answer.
//
//	fingerprint -a combined.mp4 -b final.mp4
//	fingerprint -a combined.mp4 -b final.mp4 -json -samples 32
//	fingerprint -a combined.mp4 -b final.mp4 -min-visual 20 -min-audio 0.35
//
// Scores are "distance from the source", so higher is better: visual is mean
// differing bits out of 64, audio is bit error rate in 0..1. Exit code 3 means
// a requested minimum was not met.
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"strconv"
	"sync"
)

type visualScore struct {
	Samples int     `json:"samples"`
	Mean    float64 `json:"mean_bits"`
	Min     int     `json:"min_bits"`
	Max     int     `json:"max_bits"`
}

type audioScore struct {
	Frames       int     `json:"frames"`
	BestBER      float64 `json:"best_ber"`
	UnshiftedBER float64 `json:"unshifted_ber"`
	Stretch      float64 `json:"stretch"`
	Lag          int     `json:"lag"`
	Measured     bool    `json:"measured"`
	// Method is "chromaprint" when ffmpeg carries the muxer, otherwise
	// "envelope" for the built-in PCM fallback that needs no external libs.
	Method string `json:"method,omitempty"`
}

type report struct {
	Source       string      `json:"source"`
	Derived      string      `json:"derived"`
	Visual       visualScore `json:"visual"`
	Audio        audioScore  `json:"audio"`
	SourceHashes []string    `json:"source_hashes,omitempty"`
	Passed       *bool       `json:"passed,omitempty"`
}

func main() {
	a := flag.String("a", "", "source video")
	b := flag.String("b", "", "derived video")
	samples := flag.Int("samples", 12, "frame samples per file")
	audioWindow := flag.Float64("audio-window", 900, "seconds of audio to fingerprint (0 = whole file)")
	minVisual := flag.Float64("min-visual", 0, "fail below this mean differing-bits score")
	minAudio := flag.Float64("min-audio", 0, "fail below this audio bit error rate")
	asJSON := flag.Bool("json", false, "print a JSON report")
	flag.Parse()
	if *a == "" || *b == "" {
		fmt.Fprintln(os.Stderr, "usage: fingerprint -a source.mp4 -b derived.mp4 [-json] [-samples 12]")
		os.Exit(2)
	}
	if *samples < 4 || *samples > 200 {
		fmt.Fprintln(os.Stderr, "-samples must be 4-200")
		os.Exit(2)
	}
	if *audioWindow < 0 || *audioWindow > 86400 {
		fmt.Fprintln(os.Stderr, "-audio-window must be 0-86400 seconds")
		os.Exit(2)
	}
	rep, err := measure(*a, *b, *samples, *audioWindow)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fingerprint:", err)
		os.Exit(1)
	}
	passed := true
	if *minVisual > 0 && rep.Visual.Mean < *minVisual {
		passed = false
	}
	if *minAudio > 0 && (!rep.Audio.Measured || rep.Audio.BestBER < *minAudio) {
		passed = false
	}
	if *minVisual > 0 || *minAudio > 0 {
		rep.Passed = &passed
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintln(os.Stderr, "fingerprint:", err)
			os.Exit(1)
		}
	} else {
		fmt.Printf("visual %d/%d bits differ (mean %.1f, min %d, max %d)\n",
			int(math.Round(rep.Visual.Mean)), 64, rep.Visual.Mean, rep.Visual.Min, rep.Visual.Max)
		if rep.Audio.Measured {
			fmt.Printf("audio  BER %.3f at stretch %.3f lag %d (%d frames, unshifted %.3f)\n",
				rep.Audio.BestBER, rep.Audio.Stretch, rep.Audio.Lag, rep.Audio.Frames, rep.Audio.UnshiftedBER)
		} else {
			fmt.Println("audio  not measured (chromaprint unavailable)")
		}
	}
	if !passed {
		fmt.Fprintln(os.Stderr, "fingerprint: below the requested minimum distance")
		os.Exit(3)
	}
}

func measure(a, b string, samples int, audioWindow float64) (report, error) {
	rep := report{Source: a, Derived: b}
	durA, err := duration(a)
	if err != nil {
		return rep, fmt.Errorf("probe %s: %w", a, err)
	}
	durB, err := duration(b)
	if err != nil {
		return rep, fmt.Errorf("probe %s: %w", b, err)
	}
	if durA <= 0 || durB <= 0 {
		return rep, fmt.Errorf("both files need a readable duration")
	}
	// The audio pass decodes both files, so start it before the frame sampling
	// and collect it afterwards. On a feature-length file this is the dominant
	// cost and runs once, not once per sample.
	type audioResult struct {
		a, b   []uint32
		ok     bool
		method string
	}
	audioCh := make(chan audioResult, 1)
	go func() {
		fa, ma, ea := audioSignature(a, audioWindow)
		fb, mb, eb := audioSignature(b, audioWindow)
		ok := ea == nil && eb == nil && len(fa) > 16 && len(fb) > 16
		method := ma
		if mb != ma {
			method = ma + "+" + mb
		}
		audioCh <- audioResult{a: fa, b: fb, ok: ok, method: method}
	}()

	// Six frame decodes at a time. Each sample is an accurate seek, so the
	// processes are independent and this is pure wall-clock saving.
	dists := make([]int, 0, samples)
	got := make([]bool, samples)
	values := make([]int, samples)
	sourceHashes := make([]uint64, samples)
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i := 0; i < samples; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			frac := 0.03
			if samples > 1 {
				frac = 0.03 + 0.92*float64(i)/float64(samples-1)
			}
			ha, err := dhashAt(a, frac*durA)
			if err != nil {
				return
			}
			hb, err := dhashAt(b, frac*durB)
			if err != nil {
				// The derived file is shorter after a retime; a tail sample can
				// land past the last frame. Drop that pair, not the measurement.
				return
			}
			sourceHashes[i] = ha
			values[i] = bits.OnesCount64(ha ^ hb)
			got[i] = true
		}(i)
	}
	wg.Wait()
	for i := 0; i < samples; i++ {
		if got[i] {
			dists = append(dists, values[i])
			rep.SourceHashes = append(rep.SourceHashes, fmt.Sprintf("%016x", sourceHashes[i]))
		}
	}
	if len(dists) < 3 {
		return rep, fmt.Errorf("could not decode enough frame pairs")
	}
	rep.Visual = summarise(dists)

	ar := <-audioCh
	if ar.ok {
		ber, stretch, lag := bestAlignment(ar.a, ar.b)
		rep.Audio = audioScore{
			Frames: len(ar.b), BestBER: ber, UnshiftedBER: alignmentBER(ar.a, ar.b, 1, 0),
			Stretch: stretch, Lag: lag, Measured: true, Method: ar.method,
		}
	}
	return rep, nil
}

func summarise(d []int) visualScore {
	s := visualScore{Samples: len(d), Min: 64, Max: 0}
	if len(d) == 0 {
		return s
	}
	total := 0
	for _, v := range d {
		total += v
		if v < s.Min {
			s.Min = v
		}
		if v > s.Max {
			s.Max = v
		}
	}
	s.Mean = float64(total) / float64(len(d))
	return s
}

func duration(path string) (float64, error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "json", path).Output()
	if err != nil {
		return 0, err
	}
	var v struct {
		Format struct {
			D string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return 0, err
	}
	return strconv.ParseFloat(v.Format.D, 64)
}

// dhashAt decodes one frame at the given time, downscales it to 9x8 luma and
// returns the 64-bit difference hash. Accurate seek is on by default when the
// output is re-encoded, so the sample lands on the requested frame.
func dhashAt(path string, at float64) (uint64, error) {
	if at < 0 {
		at = 0
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		t := at - float64(attempt)*0.75
		if t < 0 {
			t = 0
		}
		cmd := exec.Command("ffmpeg", "-v", "error",
			"-ss", strconv.FormatFloat(t, 'f', 3, 64), "-i", path,
			"-frames:v", "1", "-vf", "scale=9:8:flags=area,format=gray",
			"-f", "rawvideo", "-pix_fmt", "gray", "-")
		out, err := cmd.Output()
		if err == nil && len(out) >= 72 {
			return dhash(out[:72]), nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("decoder returned %d bytes, want 72", len(out))
		}
		if t == 0 {
			break
		}
	}
	return 0, lastErr
}

// dhash turns a 9x8 grayscale frame into 64 bits: one bit per horizontal
// neighbour comparison.
func dhash(g []byte) uint64 {
	var h uint64
	i := 0
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			if g[y*9+x] > g[y*9+x+1] {
				h |= 1 << (63 - i)
			}
			i++
		}
	}
	return h
}

// chromaprint writes the raw 32-bit subfingerprint stream to a temp file and
// reads it back. Raw is little-endian int32, about 2.7 frames per second. The
// window bounds the decode: divergence is uniform, so a sample is enough, and a
// full 90-minute audio decode would dominate the job.
// audioSignature returns a comparable bit stream for one file. Chromaprint is
// preferred because it is what a real rights matcher uses; when the ffmpeg
// build has no libchromaprint the PCM envelope below keeps the audio gate
// meaningful instead of silently reporting "not measured".
func audioSignature(path string, window float64) ([]uint32, string, error) {
	if fp, err := chromaprint(path, window); err == nil && len(fp) > 16 {
		return fp, "chromaprint", nil
	}
	fp, err := pcmSignature(path, window)
	if err != nil {
		return nil, "", err
	}
	return fp, "envelope", nil
}

// pcmSignature is the chromaprint-free fallback: decode to 16 kHz mono PCM and
// emit one 32-bit frame per 250 ms, each bit marking whether one of 16
// log-spaced spectral bands rose since the previous frame. Because it compares
// consecutive frames, the signature is invariant to level and codec, and still
// has to be re-aligned under a speed change exactly like chromaprint is.
func pcmSignature(path string, window float64) ([]uint32, error) {
	args := []string{"-v", "error", "-i", path, "-vn", "-ac", "1", "-ar", "16000"}
	if window > 0 {
		args = append(args, "-t", strconv.FormatFloat(window, 'f', 1, 64))
	}
	args = append(args, "-f", "s16le", "-")
	out, err := exec.Command("ffmpeg", args...).Output()
	if err != nil {
		return nil, err
	}
	n := len(out) / 2
	if n < 16000 {
		return nil, fmt.Errorf("not enough decoded audio")
	}
	samples := make([]float64, n)
	for i := 0; i < n; i++ {
		samples[i] = float64(int16(binary.LittleEndian.Uint16(out[2*i:]))) / 32768
	}
	const (
		rate      = 16000.0
		frameSize = 4000 // 250 ms
		bands     = 16
	)
	centers := logBands(100, 6000, bands)
	var prev []float64
	frames := make([]uint32, 0, n/frameSize)
	for start := 0; start+frameSize <= n; start += frameSize {
		env := make([]float64, bands)
		for b, f := range centers {
			env[b] = math.Log10(goertzelMagnitude(samples[start:start+frameSize], rate, f) + 1e-9)
		}
		var word uint32
		if prev != nil {
			for b := 0; b < bands; b++ {
				if env[b] > prev[b] {
					word |= 1 << uint(b)
				}
			}
			frames = append(frames, word)
		}
		prev = env
	}
	if len(frames) < 8 {
		return nil, fmt.Errorf("not enough audio frames")
	}
	return frames, nil
}

// logBands returns n centre frequencies spaced logarithmically between lo and hi.
func logBands(lo, hi float64, n int) []float64 {
	out := make([]float64, n)
	ratio := math.Pow(hi/lo, 1/float64(n-1))
	for i := range out {
		out[i] = lo * math.Pow(ratio, float64(i))
	}
	return out
}

// goertzelMagnitude is a single-bin DFT with a Hamming window.
func goertzelMagnitude(x []float64, rate, freq float64) float64 {
	w := 2 * math.Pi * freq / rate
	c, s := math.Cos(w), math.Sin(w)
	var re, im float64
	last := float64(len(x) - 1)
	for i, v := range x {
		win := 0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/last)
		v *= win
		re += v * c
		im -= v * s
	}
	return math.Sqrt(re*re+im*im) / float64(len(x))
}

func chromaprint(path string, window float64) ([]uint32, error) {
	f, err := os.CreateTemp("", ".fp-*.raw")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	f.Close()
	defer os.Remove(name)
	args := []string{"-v", "error", "-y", "-i", path, "-vn"}
	if window > 0 {
		args = append(args, "-t", strconv.FormatFloat(window, 'f', 1, 64))
	}
	args = append(args, "-f", "chromaprint", "-fp_format", "raw", name)
	if err := exec.Command("ffmpeg", args...).Run(); err != nil {
		return nil, err
	}
	body, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	n := len(body) / 4
	out := make([]uint32, n)
	for i := 0; i < n; i++ {
		out[i] = binary.LittleEndian.Uint32(body[i*4:])
	}
	return out, nil
}

// alignmentBER compares b against a at a fixed stretch and lag. b is the
// derived stream, so b[j] should line up with a[(j+lag)*stretch].
func alignmentBER(a, b []uint32, stretch float64, lag int) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 1
	}
	errs, n := 0, 0
	for j := range b {
		si := int(math.Round(float64(j+lag) * stretch))
		if si < 0 || si >= len(a) {
			continue
		}
		errs += bits.OnesCount32(a[si] ^ b[j])
		n++
	}
	if n < len(b)/2 || n == 0 {
		return 1
	}
	return float64(errs) / float64(32*n)
}

// bestAlignment searches the stretch and lag window a matcher would also try,
// and returns the lowest bit error rate it can reach.
func bestAlignment(a, b []uint32) (ber, stretch float64, lag int) {
	ber, stretch, lag = 1, 1, 0
	for s := 0.90; s <= 1.2001; s += 0.0025 {
		for l := -12; l <= 12; l++ {
			v := alignmentBER(a, b, s, l)
			if v < ber-1e-9 {
				ber, stretch, lag = v, s, l
			}
		}
	}
	return ber, math.Round(stretch*10000) / 10000, lag
}
