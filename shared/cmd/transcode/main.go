// Command transcode re-encodes downloaded episodes into smaller MP4s without
// changing the source resolution.
//
// The point is storage, not disguise: a 1080p source stays 1080p. What changes
// is the bitrate (CRF instead of the provider's fixed bitrate), the container
// (MPEG-TS and fMP4 both become plain MP4 with faststart), and the metadata
// block, which is dropped for privacy.
//
//	transcode -in C:\library\show -out C:\library\show-small
//	transcode -in ... -out ... -crf 23 -preset slow -codec h265
//	transcode -in ... -out ... -watermark "site.com" -encoder auto -priority below
//	transcode -in movie.mp4 -out final -speed 1.025 -crop 0.03 -watermark "site.com"
//
// -speed and -crop form a re-upload profile: a small centre crop scaled back to
// the source size, plus a slightly quicker timeline with pitch-preserving
// atempo. Subtitles and chapters are retimed automatically.
//
// A profile can also drift. -grade-drift, -hue-drift and -crop-drift make the
// transform move with time, so the file has no single crop/grade to estimate
// and invert. -blend mixes the previous frame in, -formant moves pitch with
// rubberband, -phaser and -compand reshape the audio envelope, -loudnorm
// re-levels against a jittered target, and -gop/-bframes vary the bitstream.
// The companion command ./cmd/fingerprint measures the result against the
// source so a profile is a measured choice rather than a guess.
//
// Existing outputs are skipped, so the run is resumable. ffmpeg and ffprobe must
// be on PATH. GPU encoding uses NVENC when the build and driver expose it; the
// priority flag keeps a long encode from starving the desktop.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type options struct {
	mode         string
	crf          int
	preset       string
	codec        string
	audio        string
	maxHeight    int
	watermark    string
	watermarkX   string
	wmSize       int
	wmOpacity    float64
	wmFont       string
	overwrite    bool
	encoder      string
	threads      int
	priority     string
	maxrate      string
	bufsize      string
	subtitles    string
	subtitleMux  string
	subtitleLang string
	// burnSubtitles is false when the caller already determined the source
	// picture carries subtitles; the sidecars then stay available for soft
	// muxing but are never drawn into the frames.
	burnSubtitles bool
	useNV         bool
	speed         float64
	crop          float64
	audioShape    bool
	pitch         float64
	fps           string
	scaleJitter   float64
	mirror        bool
	color         bool
	grain         bool
	audioRate     int
	border        float64
	audioRoom     bool
	roomStrong    bool
	rotate        float64
	rotateDrift   float64
	space         bool
	colorStrong   bool
	drop          float64
	scrub         bool
	cutTrim       float64
	cutLead       float64
	cutThreshold  float64
	haas          int
	targetWidth   int
	cutFrames     int
	cutRanges     []cutRange
	music         string
	musicDB       float64
	// Drift knobs move the transform itself over time. A whole-file constant
	// crop, grade or pitch can be estimated and inverted by a matcher; a slow
	// multi-rate drift cannot, because no single value describes the output.
	gradeDrift float64
	hueDrift   float64
	cropDrift  int
	driftPhase float64
	// blend mixes the previous frame into the current one, smearing motion and
	// the per-frame residual a spatial matcher keys on.
	blend float64
	// formant uses rubberband for the pitch shift so the timbre survives a
	// larger shift; phaser smears the spectral envelope; compand reshapes the
	// dynamic envelope; loudnorm re-levels the programme with a jittered target.
	formant  bool
	phaser   float64
	compand  bool
	loudnorm string
	// gop and bframes jitter the encoder structure. Decoded frames are what a
	// perceptual matcher sees, but bitstream-shaped differences still move
	// container and chunk hashes and cost nothing.
	gop     int
	bframes int
	// segments divides the timeline into equal spans with independent grade,
	// hue, crop offset and pitch, so the transform is not stationary across the
	// file. One pass: piecewise expressions for the picture, a segmented
	// filter graph for the audio, no joins in the container.
	segments           int
	progress           bool
	segmentPitchSpread float64
	zoom               float64
	zoomPeriod         float64
	chapterTrimStart   float64
	chapterTrimEnd     float64
	segmentSeed        int64
	// segmentBounds are the cut-aligned span boundaries in source seconds. When
	// empty the spans are equal; run() fills them from detected scene cuts.
	segmentBounds []float64
	// dropRandom drops frames by probability instead of a fixed stride, so the
	// pattern cannot be estimated and inverted.
	dropRandom bool
	// noiseColor is the colour of the room bed: pink, white or brown.
	noiseColor string
	// tonemap converts HDR (PQ/HLG) to SDR before the rest of the chain. "auto"
	// detects it from the source transfer function; "" and "off" disable it.
	tonemap string
	// sidecars holds per-file retimed subtitle copies. subsPrepared tells the
	// argument builder to use them instead of globbing beside the input.
	sidecars     []subtitleFile
	subsPrepared bool
}

func main() {
	in := flag.String("in", "", "input directory (searched recursively)")
	out := flag.String("out", "", "output directory")
	mode := flag.String("mode", "remux", "remux (copy streams, no quality change) or encode")
	crf := flag.Int("crf", 21, "encode mode only: quality (lower = better; 18-23 is visually transparent)")
	preset := flag.String("preset", "slow", "x264/x265 preset")
	codec := flag.String("codec", "h264", "h264 or h265")
	audio := flag.String("audio", "160k", "AAC bitrate, or 'copy' to keep the source")
	maxHeight := flag.Int("max-height", 0, "downscale only if taller than this (0 = never)")
	maxrate := flag.String("maxrate", "", "VBV bitrate cap for encode mode, e.g. 3M (empty = uncapped constant quality)")
	bufsize := flag.String("bufsize", "", "VBV buffer for encode mode, e.g. 6M (defaults to 2x maxrate)")
	watermark := flag.String("watermark", "", "text to overlay; forces encode mode (a filter cannot stream-copy)")
	wmSize := flag.Int("watermark-size", 34, "watermark font size in pixels (small: 30-44 at 720p height)")
	wmOpacity := flag.Float64("watermark-opacity", 0.6, "watermark opacity, 0-1")
	wmPos := flag.String("watermark-pos", "tc", "tc (default, centered above subtitles), tr, tl, br or bl")
	wmFont := flag.String("watermark-font", `C:/Windows/Fonts/arialbd.ttf`, "font file for the watermark")
	overwrite := flag.Bool("overwrite", false, "replace existing outputs atomically (use when changing the watermark)")
	encoder := flag.String("encoder", "auto", "cpu, nvenc (NVIDIA GPU) or auto (nvenc when available)")
	threads := flag.Int("threads", 0, "CPU encoder threads (0 = ffmpeg default); ignored by nvenc")
	priority := flag.String("priority", "below", "ffmpeg process priority: normal, below or idle")
	subtitles := flag.String("subtitles", "auto", "burn a sidecar SRT (<movie>.<lang>.srt) when present: auto or off")
	burnSubs := flag.Bool("burn-subtitles", true, "draw the burned track into the frames; false keeps sidecars for muxing only (source already hardsubbed)")
	subtitleMux := flag.String("subtitle-mux", "auto", "mux the other sidecar tracks as selectable mov_text: auto or off")
	subtitleLang := flag.String("subtitle-lang", "", "language to burn when several sidecars exist (default: English, else first)")
	speed := flag.Float64("speed", 1, "tempo multiplier (1.02-1.035 is imperceptible); retimes subtitles and chapters")
	crop := flag.Float64("crop", 0, "fraction of the frame to trim, split across both edges, e.g. 0.03; scaled back to source size")
	audioShape := flag.Bool("audio-shape", true, "gentle high-pass and compressor while re-encoding audio")
	pitch := flag.Float64("pitch", 0, "pitch shift fraction without changing duration, e.g. 0.006; inaudible but defeats audio fingerprints")
	fps := flag.String("fps", "", "target frame rate, e.g. 24000/1001 or 25.5 (empty = keep source timing)")
	scaleJitter := flag.Float64("scale-jitter", 0, "fraction to vary output width down and height up, e.g. 0.002; changes aspect hash")
	mirror := flag.Bool("mirror", false, "horizontally flip the picture (subtitles are burned after the flip, so they stay readable)")
	color := flag.Bool("color", false, "subtle contrast/saturation grade")
	grain := flag.Bool("grain", false, "subtle temporal grain")
	audioRate := flag.Int("audio-rate", 0, "resample audio to this rate, e.g. 48000 (0 = keep source)")
	border := flag.Float64("border", 0, "fraction of the frame per side to use as a dark border, e.g. 0.025")
	audioRoom := flag.Bool("audio-room", false, "widen the stereo image and mix a very low pink-noise bed")
	roomStrong := flag.Bool("room-strong", false, "louder room bed and wider stereo for the paranoid profile")
	rotate := flag.Float64("rotate", 0, "rotate the picture by this many degrees, e.g. 0.4")
	rotateDrift := flag.Float64("rotate-drift", 0, "per-segment rotation offset in degrees, e.g. 0.6 (needs -segments)")
	space := flag.Bool("space", false, "add short room reverb and a light chorus to smear the audio envelope")
	colorStrong := flag.Bool("color-strong", false, "stronger contrast/saturation grade")
	drop := flag.Float64("drop", 0, "fraction of frames to drop evenly, e.g. 0.02 (about one frame every two seconds)")
	scrub := flag.Bool("scrub", false, "drop all container metadata")
	music := flag.String("music", "", "looping music bed file, ducked under dialogue")
	musicDB := flag.Float64("music-db", -26, "music bed gain in dB")
	gradeDrift := flag.Float64("grade-drift", 0, "amplitude of continuous contrast/saturation drift, e.g. 0.02 (0 = static grade)")
	hueDrift := flag.Float64("hue-drift", 0, "amplitude of continuous hue drift in degrees, e.g. 2.5")
	cropDrift := flag.Int("crop-drift", 0, "pixels of sinusoidal crop-window drift, e.g. 2 (needs -crop)")
	driftPhase := flag.Float64("drift-phase", 0, "seconds offset for the drift expressions, drawn per job")
	blend := flag.Float64("blend", 0, "weight of the previous frame mixed in, 0-0.4, e.g. 0.15")
	formant := flag.Bool("formant", false, "shift pitch with rubberband so timbre survives a larger shift")
	phaser := flag.Float64("phaser", 0, "aphaser decay 0-0.9; smears the spectral envelope (0 = off)")
	compand := flag.Bool("compand", false, "reshape the audio dynamic envelope")
	loudnorm := flag.String("loudnorm", "", "EBU R128 target as I=-16:TP=-1.5:LRA=11 (empty = off)")
	gop := flag.Int("gop", 0, "encoder GOP length in frames (0 = encoder default)")
	bframes := flag.Int("bframes", -1, "encoder B-frame count (-1 = encoder default)")
	segments := flag.Int("segments", 0, "divide the timeline into N spans with independent grade/hue/crop/pitch (0 or 1 = off)")
	segmentSeed := flag.Int64("segment-seed", 1, "seed for the per-segment values")
	segmentPitchSpread := flag.Float64("segment-pitch-spread", 0.35, "per-span pitch variation around -pitch, 0 = constant, 1 = +/-100%")
	zoom := flag.Float64("zoom", 0, "slow zoom amplitude, e.g. 0.04 for +/-4% (0 = off)")
	zoomPeriod := flag.Float64("zoom-period", 45, "seconds per zoom cycle")
	chapterTrimStart := flag.Float64("chapter-trim-start", 0, "seconds to remove at the start of every chapter (episode) boundary")
	chapterTrimEnd := flag.Float64("chapter-trim-end", 0, "seconds to remove at the end of every chapter (episode) boundary")
	dropRandom := flag.Bool("drop-random", false, "drop frames by probability instead of a fixed stride")
	noiseColor := flag.String("noise-color", "pink", "room bed noise colour: pink, white or brown")
	tonemap := flag.String("tonemap", "", "HDR tonemap: auto, off, hable, reinhard, mobius, clip or linear")
	cutTrim := flag.Float64("cut-trim", 0, "seconds to remove after each detected scene cut, e.g. 0.2")
	cutLead := flag.Float64("cut-lead", 0, "seconds to remove before each detected cut, e.g. 0.12")
	cutThreshold := flag.Float64("cut-threshold", 0.3, "scene score that counts as a cut (0.2-0.6)")
	progress := flag.Bool("progress", false, "relay ffmpeg encode progress to stdout (progress_out_time_ms / progress_end)")
	haas := flag.Int("haas", 0, "delay the left channel by this many ms, e.g. 12, to break mono-sum fingerprints")
	targetWidth := flag.Int("target-width", 0, "output width in pixels; height follows the source aspect (0 = source width)")
	flag.Parse()

	if *in == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: transcode -in <dir> -out <dir> [-mode remux|encode] [-crf 21] [-watermark text]")
		os.Exit(2)
	}
	if *codec != "h264" && *codec != "h265" {
		fmt.Fprintln(os.Stderr, "-codec must be h264 or h265")
		os.Exit(2)
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			fmt.Fprintf(os.Stderr, "%s not found on PATH\n", tool)
			os.Exit(2)
		}
	}

	opts := options{
		mode: *mode, crf: *crf, preset: *preset, codec: *codec, audio: *audio,
		maxHeight: *maxHeight, watermark: *watermark, watermarkX: *wmPos,
		wmSize: *wmSize, wmOpacity: *wmOpacity, wmFont: *wmFont,
		overwrite: *overwrite, encoder: *encoder, threads: *threads, priority: *priority,
		maxrate: *maxrate, bufsize: *bufsize, subtitles: *subtitles, burnSubtitles: *burnSubs, subtitleMux: *subtitleMux, subtitleLang: *subtitleLang,
		speed: *speed, crop: *crop, audioShape: *audioShape, pitch: *pitch, fps: *fps, scaleJitter: *scaleJitter,
		mirror: *mirror, color: *color, grain: *grain, audioRate: *audioRate,
		border: *border, audioRoom: *audioRoom, roomStrong: *roomStrong,
		space: *space, colorStrong: *colorStrong,
		rotate: *rotate, rotateDrift: *rotateDrift,
		drop: *drop, scrub: *scrub, music: *music, musicDB: *musicDB,
		cutTrim: *cutTrim, cutLead: *cutLead, cutThreshold: *cutThreshold, haas: *haas, targetWidth: *targetWidth,
		gradeDrift: *gradeDrift, hueDrift: *hueDrift, cropDrift: *cropDrift, driftPhase: *driftPhase,
		blend: *blend, formant: *formant, phaser: *phaser, compand: *compand, loudnorm: *loudnorm,
		gop: *gop, bframes: *bframes,
		segments: *segments, segmentSeed: *segmentSeed, segmentPitchSpread: *segmentPitchSpread, zoom: *zoom, zoomPeriod: *zoomPeriod, chapterTrimStart: *chapterTrimStart, chapterTrimEnd: *chapterTrimEnd, tonemap: *tonemap,
		dropRandom: *dropRandom, noiseColor: *noiseColor, progress: *progress,
	}
	sceneThreads = opts.threads
	scenePriority = opts.priority
	switch opts.encoder {
	case "cpu", "nvenc", "qsv", "amf", "videotoolbox", "auto":
	default:
		fmt.Fprintln(os.Stderr, "-encoder must be cpu, nvenc, qsv, amf, videotoolbox or auto")
		os.Exit(2)
	}
	opts.encoder = resolveEncoder(opts)
	opts.useNV = opts.encoder == "nvenc"
	if opts.noiseColor != "pink" && opts.noiseColor != "white" && opts.noiseColor != "brown" {
		fmt.Fprintln(os.Stderr, "-noise-color must be pink, white or brown")
		os.Exit(2)
	}
	if opts.threads < 0 || opts.threads > 64 {
		fmt.Fprintln(os.Stderr, "-threads must be between 0 and 64")
		os.Exit(2)
	}
	if opts.priority != "normal" && opts.priority != "below" && opts.priority != "idle" {
		fmt.Fprintln(os.Stderr, "-priority must be normal, below or idle")
		os.Exit(2)
	}
	rateRe := regexp.MustCompile(`^[0-9]+[kKmM]?$`)
	if opts.maxrate != "" && !rateRe.MatchString(opts.maxrate) {
		fmt.Fprintln(os.Stderr, "-maxrate must look like 2500k or 3M")
		os.Exit(2)
	}
	if opts.bufsize != "" && !rateRe.MatchString(opts.bufsize) {
		fmt.Fprintln(os.Stderr, "-bufsize must look like 5000k or 6M")
		os.Exit(2)
	}
	if opts.subtitles != "auto" && opts.subtitles != "off" {
		fmt.Fprintln(os.Stderr, "-subtitles must be auto or off")
		os.Exit(2)
	}
	if opts.subtitleMux != "auto" && opts.subtitleMux != "off" {
		fmt.Fprintln(os.Stderr, "-subtitle-mux must be auto or off")
		os.Exit(2)
	}
	if opts.subtitleLang != "" && !regexp.MustCompile(`^[a-z]{2,3}(?:-[a-z0-9]{2,8})?$`).MatchString(strings.ToLower(opts.subtitleLang)) {
		fmt.Fprintln(os.Stderr, "-subtitle-lang must be a language code")
		os.Exit(2)
	}
	if opts.mode != "remux" && opts.mode != "encode" {
		fmt.Fprintln(os.Stderr, "-mode must be remux or encode")
		os.Exit(2)
	}
	if opts.speed < 1 || opts.speed > 1.3 {
		fmt.Fprintln(os.Stderr, "-speed must be between 1.0 and 1.3")
		os.Exit(2)
	}
	if opts.crop < 0 || opts.crop > 0.2 {
		fmt.Fprintln(os.Stderr, "-crop must be a fraction between 0 and 0.2")
		os.Exit(2)
	}
	if opts.pitch < -0.1 || opts.pitch > 0.1 {
		fmt.Fprintln(os.Stderr, "-pitch must be a fraction between -0.1 and 0.1")
		os.Exit(2)
	}
	if opts.scaleJitter < -0.02 || opts.scaleJitter > 0.02 {
		fmt.Fprintln(os.Stderr, "-scale-jitter must be a fraction between -0.02 and 0.02")
		os.Exit(2)
	}
	if opts.fps != "" && !regexp.MustCompile(`^\d+(?:\.\d+)?(?:/\d+)?$`).MatchString(opts.fps) {
		fmt.Fprintln(os.Stderr, "-fps must look like 25, 23.976 or 24000/1001")
		os.Exit(2)
	}
	if opts.audioRate != 0 && (opts.audioRate < 8000 || opts.audioRate > 192000) {
		fmt.Fprintln(os.Stderr, "-audio-rate must be 0 or 8000-192000")
		os.Exit(2)
	}
	if opts.border < 0 || opts.border > 0.1 {
		fmt.Fprintln(os.Stderr, "-border must be a fraction between 0 and 0.1")
		os.Exit(2)
	}
	if opts.rotate < -5 || opts.rotate > 5 {
		fmt.Fprintln(os.Stderr, "-rotate must be between -5 and 5 degrees")
		os.Exit(2)
	}
	if opts.chapterTrimStart < 0 || opts.chapterTrimStart > 10 || opts.chapterTrimEnd < 0 || opts.chapterTrimEnd > 10 {
		fmt.Fprintln(os.Stderr, "-chapter-trim-start/end must be 0-10 seconds")
		os.Exit(2)
	}
	if opts.zoom < 0 || opts.zoom > 0.15 {
		fmt.Fprintln(os.Stderr, "-zoom must be between 0 and 0.15")
		os.Exit(2)
	}
	if opts.zoomPeriod < 1 || opts.zoomPeriod > 600 {
		fmt.Fprintln(os.Stderr, "-zoom-period must be 1-600 seconds")
		os.Exit(2)
	}
	if opts.segmentPitchSpread < 0 || opts.segmentPitchSpread > 1 {
		fmt.Fprintln(os.Stderr, "-segment-pitch-spread must be between 0 and 1")
		os.Exit(2)
	}
	if opts.rotateDrift < 0 || opts.rotateDrift > 5 {
		fmt.Fprintln(os.Stderr, "-rotate-drift must be between 0 and 5 degrees")
		os.Exit(2)
	}
	if opts.drop < 0 || opts.drop > 0.1 {
		fmt.Fprintln(os.Stderr, "-drop must be a fraction between 0 and 0.1")
		os.Exit(2)
	}
	if opts.musicDB < -40 || opts.musicDB > 0 {
		fmt.Fprintln(os.Stderr, "-music-db must be between -40 and 0")
		os.Exit(2)
	}
	if opts.cutTrim < 0 || opts.cutTrim > 1 {
		fmt.Fprintln(os.Stderr, "-cut-trim must be 0-1 seconds")
		os.Exit(2)
	}
	if opts.cutLead < 0 || opts.cutLead > 1 {
		fmt.Fprintln(os.Stderr, "-cut-lead must be 0-1 seconds")
		os.Exit(2)
	}
	if opts.cutThreshold < 0.1 || opts.cutThreshold > 0.9 {
		fmt.Fprintln(os.Stderr, "-cut-threshold must be between 0.1 and 0.9")
		os.Exit(2)
	}
	if opts.haas < 0 || opts.haas > 40 {
		fmt.Fprintln(os.Stderr, "-haas must be 0-40 ms")
		os.Exit(2)
	}
	if opts.targetWidth != 0 && (opts.targetWidth < 160 || opts.targetWidth > 4096) {
		fmt.Fprintln(os.Stderr, "-target-width must be 0 or 160-4096")
		os.Exit(2)
	}
	if opts.gradeDrift < 0 || opts.gradeDrift > 0.1 {
		fmt.Fprintln(os.Stderr, "-grade-drift must be between 0 and 0.1")
		os.Exit(2)
	}
	if opts.hueDrift < 0 || opts.hueDrift > 15 {
		fmt.Fprintln(os.Stderr, "-hue-drift must be between 0 and 15 degrees")
		os.Exit(2)
	}
	if opts.cropDrift < 0 || opts.cropDrift > 200 {
		fmt.Fprintln(os.Stderr, "-crop-drift must be 0-200 pixels")
		os.Exit(2)
	}
	if opts.driftPhase < 0 || opts.driftPhase > 120 {
		fmt.Fprintln(os.Stderr, "-drift-phase must be 0-120 seconds")
		os.Exit(2)
	}
	if opts.blend < 0 || opts.blend > 0.4 {
		fmt.Fprintln(os.Stderr, "-blend must be between 0 and 0.4")
		os.Exit(2)
	}
	if opts.phaser < 0 || opts.phaser > 0.9 {
		fmt.Fprintln(os.Stderr, "-phaser must be between 0 and 0.9")
		os.Exit(2)
	}
	if opts.loudnorm != "" && !loudnormRe.MatchString(opts.loudnorm) {
		fmt.Fprintln(os.Stderr, "-loudnorm must look like I=-16:TP=-1.5:LRA=11")
		os.Exit(2)
	}
	if opts.gop != 0 && (opts.gop < 8 || opts.gop > 600) {
		fmt.Fprintln(os.Stderr, "-gop must be 0 or 8-600")
		os.Exit(2)
	}
	if opts.bframes != -1 && (opts.bframes < 0 || opts.bframes > 8) {
		fmt.Fprintln(os.Stderr, "-bframes must be -1 or 0-8")
		os.Exit(2)
	}
	if opts.segments < 0 || opts.segments > 240 {
		fmt.Fprintln(os.Stderr, "-segments must be 0-240")
		os.Exit(2)
	}
	switch opts.tonemap {
	case "", "off", "auto", "hable", "reinhard", "mobius", "clip", "linear":
	default:
		fmt.Fprintln(os.Stderr, "-tonemap must be auto, off, hable, reinhard, mobius, clip or linear")
		os.Exit(2)
	}
	if opts.music != "" {
		if st, err := os.Stat(opts.music); err != nil || st.IsDir() {
			fmt.Fprintln(os.Stderr, "-music is not a readable file")
			os.Exit(2)
		}
	}
	// A watermark, tempo change, crop or framerate conversion is a filter, and
	// filters cannot stream-copy. Be explicit instead of silently producing the
	// wrong file.
	if (opts.watermark != "" || opts.speed != 1 || opts.crop > 0 || opts.pitch != 0 || opts.fps != "" || opts.mirror || opts.color || opts.grain || opts.border > 0 || opts.audioRoom || opts.rotate != 0 || opts.space || opts.colorStrong || opts.drop > 0 || opts.music != "" || opts.cutTrim > 0 || opts.cutLead > 0 || opts.haas > 0 || opts.targetWidth > 0 || opts.gradeDrift > 0 || opts.hueDrift > 0 || opts.cropDrift > 0 || opts.blend > 0 || opts.phaser > 0 || opts.compand || opts.loudnorm != "" || opts.segments > 1 || opts.tonemap != "" || opts.rotateDrift > 0 || opts.zoom > 0 || opts.chapterTrimStart > 0 || opts.chapterTrimEnd > 0) && opts.mode == "remux" {
		fmt.Fprintln(os.Stderr, "note: filters require -mode encode; switching")
		opts.mode = "encode"
	}
	if opts.mode != "remux" {
		encoderName := map[string]string{
			"nvenc": "NVENC (GPU)", "qsv": "Intel QSV", "amf": "AMD AMF", "videotoolbox": "VideoToolbox",
		}[opts.encoder]
		if encoderName == "" {
			encoderName = "libx264/libx265 (CPU)"
		}
		fmt.Printf("encode: %s, preset %s, priority %s", encoderName, opts.preset, opts.priority)
		if opts.maxrate != "" {
			fmt.Printf(", cap %s", opts.maxrate)
		}
		fmt.Println()
	}
	if err := run(*in, *out, opts); err != nil {
		fmt.Fprintln(os.Stderr, "transcode:", err)
		os.Exit(1)
	}
}

type media struct {
	path      string
	rel       string
	duration  float64
	width     int
	height    int
	fps       float64
	audioRate int
	size      int64
}

func run(in, out string, opts options) error {
	var files []media
	if info, statErr := os.Stat(in); statErr == nil && !info.IsDir() {
		// A single file is allowed so a pipeline can watermark exactly the
		// finished movie without walking a directory of episodes.
		switch strings.ToLower(filepath.Ext(in)) {
		case ".mp4", ".ts", ".mkv", ".m4v", ".mov":
		default:
			return fmt.Errorf("%s is not a video file", in)
		}
		dur, width, height, fps, audioRate := probe(in)
		files = append(files, media{path: in, rel: filepath.Base(in), duration: dur, width: width, height: height, fps: fps, audioRate: audioRate, size: info.Size()})
	} else {
		err := filepath.WalkDir(in, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			switch strings.ToLower(filepath.Ext(path)) {
			case ".mp4", ".ts", ".mkv", ".m4v", ".mov":
			default:
				return nil
			}
			info, _ := d.Info()
			rel, _ := filepath.Rel(in, path)
			dur, width, height, fps, audioRate := probe(path)
			files = append(files, media{path: path, rel: rel, duration: dur, width: width, height: height, fps: fps, audioRate: audioRate, size: info.Size()})
			return nil
		})
		if err != nil {
			return err
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("no video files under %s", in)
	}

	var inBytes, outBytes int64
	var done, skipped, failed int
	start := time.Now()
	for _, f := range files {
		dest := filepath.Join(out, strings.TrimSuffix(f.rel, filepath.Ext(f.rel))+".mp4")
		if sourceInfo, err := os.Stat(f.path); err == nil {
			if destInfo, err := os.Stat(dest); err == nil && os.SameFile(sourceInfo, destInfo) {
				return fmt.Errorf("input and output must be different files: %s", dest)
			}
		}
		if _, err := os.Stat(dest); err == nil && !opts.overwrite {
			skipped++
			if st, e := os.Stat(dest); e == nil {
				outBytes += st.Size()
			}
			inBytes += f.size
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		// Encode beside the destination; failed/interrupted runs must not leave a
		// partial final file or destroy the previous successfully branded output.
		temp, err := os.CreateTemp(filepath.Dir(dest), ".transcode-*.mp4")
		if err != nil {
			return err
		}
		tempPath := temp.Name()
		if err := temp.Close(); err != nil {
			os.Remove(tempPath)
			return err
		}
		// A tempo change compresses the timeline, so both subtitle cues and
		// chapter marks must be divided by the same factor before muxing. Work on
		// temporary copies so user sidecars are never modified in place.
		fileOpts := opts
		totalFrames := int(f.duration * f.fps)
		if opts.cutTrim > 0 && f.fps > 0 && totalFrames > 0 {
			// Drop a few frames after every real cut. The jump happens where the
			// picture already changes, so it is invisible and cannot be undone by
			// normalising speed alone.
			fileOpts.cutRanges, _ = detectCuts(f.path, f.fps, opts.cutLead, opts.cutTrim, opts.cutThreshold, 300)
		}
		if (opts.chapterTrimStart > 0 || opts.chapterTrimEnd > 0) && f.fps > 0 {
			// Episode boundaries usually repeat the previous episode's last frames.
			// Removing a few frames at each chapter edge deletes the duplicate and
			// shortens every shot, without a second encode.
			if marks, err := readChapters(f.path); err == nil {
				extra, _ := chapterRanges(marks, f.fps, opts.chapterTrimStart, opts.chapterTrimEnd)
				fileOpts.cutRanges = append(fileOpts.cutRanges, extra...)
			}
		}
		fileOpts.cutRanges = mergeRanges(fileOpts.cutRanges)
		fileOpts.cutFrames = rangeFrames(fileOpts.cutRanges)
		if opts.segments > 1 && f.duration > 0 && f.fps > 0 {
			// Put the segment boundaries on real scene changes where possible, so
			// the per-span grade/crop/pitch jumps land on a cut instead of mid-shot.
			cuts := fileOpts.cutRanges
			if len(cuts) == 0 {
				cuts, _ = detectCuts(f.path, f.fps, 0, 1, opts.cutThreshold, 400)
			}
			fileOpts.segmentBounds = snapBounds(f.duration, opts.segments, cuts, f.fps)
		}
		rate := rateFor(fileOpts, totalFrames)
		var subsDir string
		if rate != 1 && opts.subtitles != "off" {
			subsDir, err = os.MkdirTemp(filepath.Dir(dest), ".transcode-subs-*")
			if err != nil {
				os.Remove(tempPath)
				return err
			}
			fileOpts.sidecars, fileOpts.subsPrepared, err = retimedSidecars(f.path, subsDir, rate)
			if err != nil {
				os.Remove(tempPath)
				os.RemoveAll(subsDir)
				failed++
				fmt.Printf("  %-50s FAILED: subtitles: %v\n", f.rel, err)
				continue
			}
		}
		muxCount := muxedSubtitleCountFor(f.path, fileOpts)
		chaptersPath := ""
		if rate != 1 || muxCount > 0 {
			chaptersPath, err = chapterMapFile(f.path, filepath.Dir(dest), rate)
			if err != nil {
				os.Remove(tempPath)
				if subsDir != "" {
					os.RemoveAll(subsDir)
				}
				failed++
				fmt.Printf("  %-50s FAILED: chapters: %v\n", f.rel, err)
				continue
			}
		}
		args := transcodeArgs(f, tempPath, fileOpts)
		if err := runFFmpegProgress(args, opts.priority); err != nil {
			os.Remove(tempPath)
			if chaptersPath != "" {
				os.Remove(chaptersPath)
			}
			if subsDir != "" {
				os.RemoveAll(subsDir)
			}
			failed++
			fmt.Printf("  %-50s FAILED: %v\n", f.rel, err)
			continue
		}
		if muxCount > 0 || chaptersPath != "" {
			// Second pass: copy the encoded streams and attach the (retimed)
			// chapter track. Doing this in one pass produces an invalid chapter
			// reference once subtitle streams are added.
			chaptersOut := tempPath + ".chapters.mp4"
			chapArgs := []string{"-v", "error", "-y", "-i", tempPath}
			if chaptersPath != "" {
				chapArgs = append(chapArgs, "-i", chaptersPath, "-map_metadata", "0", "-map_chapters", "1")
			} else {
				chapArgs = append(chapArgs, "-map_metadata", "0", "-map_chapters", "-1")
			}
			chapArgs = append(chapArgs, "-map", "0", "-c", "copy", "-movflags", "+faststart", chaptersOut)
			if err := runFFmpeg(chapArgs, opts.priority); err != nil {
				os.Remove(chaptersOut)
				os.Remove(tempPath)
				if chaptersPath != "" {
					os.Remove(chaptersPath)
				}
				if subsDir != "" {
					os.RemoveAll(subsDir)
				}
				failed++
				fmt.Printf("  %-50s FAILED: chapters: %v\n", f.rel, err)
				continue
			}
			if chaptersPath != "" {
				os.Remove(chaptersPath)
			}
			if err := os.Remove(tempPath); err != nil {
				os.Remove(chaptersOut)
				if subsDir != "" {
					os.RemoveAll(subsDir)
				}
				failed++
				continue
			}
			if err := os.Rename(chaptersOut, tempPath); err != nil {
				os.Remove(chaptersOut)
				if subsDir != "" {
					os.RemoveAll(subsDir)
				}
				failed++
				continue
			}
		}
		st, statErr := os.Stat(tempPath)
		if statErr != nil || st.Size() == 0 {
			os.Remove(tempPath)
			if subsDir != "" {
				os.RemoveAll(subsDir)
			}
			failed++
			continue
		}
		if err := os.Rename(tempPath, dest); err != nil {
			os.Remove(tempPath)
			if subsDir != "" {
				os.RemoveAll(subsDir)
			}
			return fmt.Errorf("publish output: %w", err)
		}
		if subsDir != "" {
			// Publish the retimed cues beside the output, matching the naming the
			// burn/mux pass already understands.
			for _, sf := range fileOpts.sidecars {
				_ = copyFile(sf.path, sidecarDestination(dest, sf.lang))
			}
			os.RemoveAll(subsDir)
		}
		done++
		inBytes += f.size
		outBytes += st.Size()
		if f.duration > 0 && rate > 0 {
			// The pipeline compares this against the finished duration; drops and
			// cut trims shorten the timeline, so speed alone is not the reference.
			fmt.Printf("expected_seconds=%.6f\n", f.duration/rate)
		}
		delta := (float64(st.Size()) - float64(f.size)) * 100 / float64(f.size)
		fmt.Printf("  %-50s %6.1f MB -> %6.1f MB  (%+.0f%%)\n",
			f.rel, float64(f.size)/(1<<20), float64(st.Size())/(1<<20), delta)
	}

	fmt.Printf("\n%d transcoded, %d skipped, %d failed in %s\n", done, skipped, failed, time.Since(start).Round(time.Second))
	if inBytes > 0 {
		delta := (float64(outBytes) - float64(inBytes)) * 100 / float64(inBytes)
		fmt.Printf("total %.2f GB -> %.2f GB (%+.0f%%)\n",
			float64(inBytes)/(1<<30), float64(outBytes)/(1<<30), delta)
	}
	if failed > 0 {
		return fmt.Errorf("%d file(s) failed", failed)
	}
	return nil
}

func transcodeArgs(f media, dest string, opts options) []string {
	burn := ""
	var mux []subtitleFile
	if opts.subtitles != "off" {
		files := availableSubtitles(f.path, opts)
		// A source that already shows burned-in captions is never drawn on
		// twice; the sidecars still flow into the mux list when the caller
		// asked for switchable tracks.
		if opts.burnSubtitles {
			burn = pickBurn(files, opts.subtitleLang)
		}
		if opts.mode == "encode" && opts.subtitleMux != "off" {
			for _, sf := range files {
				if sf.path != burn {
					mux = append(mux, sf)
				}
			}
		}
	}
	args := []string{"-v", "error", "-y", "-i", f.path}
	for _, sf := range mux {
		args = append(args, "-i", sf.path)
	}
	musicIdx := -1
	if opts.music != "" {
		musicIdx = 1 + len(mux)
		args = append(args, "-stream_loop", "-1", "-i", opts.music)
	}
	// Keep the first video stream; the audio map is added once we know whether
	// the room bed needs a filter graph. Subtitle sidecars are added after.
	args = append(args, "-map", "0:v:0")
	for i := range mux {
		args = append(args, "-map", fmt.Sprintf("%d:0", i+1))
	}
	// Copy chapter markers (the concat stage writes one per episode). When soft
	// subtitles are muxed, or the timeline is retimed, chapters are added in a
	// second pass: ffmpeg's MP4 muxer otherwise writes a chapter track with an
	// invalid duration/stream reference, and source times no longer match.
	chapters := "0"
	if muxedSubtitleCountFor(f.path, opts) > 0 || rateFor(opts, int(f.duration*f.fps)) != 1 {
		chapters = "-1"
	}
	if opts.scrub {
		args = append(args, "-map_metadata", "-1", "-metadata", "creation_time="+time.Now().UTC().Format(time.RFC3339))
	} else {
		args = append(args, "-map_metadata", "0")
	}
	args = append(args, "-map_chapters", chapters)
	if opts.mode == "remux" {
		args = append(args, "-c", "copy", "-movflags", "+faststart", dest)
		return args
	}
	var filters []string
	// A slow zoom changes the framing continuously. Applied to the source before
	// the crop so the final 720p output is still a downscale, not an upscale.
	if opts.zoom > 0 && f.width > 0 && f.height > 0 && f.fps > 0 {
		period := int(math.Round(opts.zoomPeriod * f.fps))
		if period < 2 {
			period = 2
		}
		filters = append(filters, fmt.Sprintf("zoompan=z='1+%.4f*sin(2*PI*on/%d)':x='iw/2-(iw/zoom)/2':y='ih/2-(ih/zoom)/2':d=1:s=%dx%d:fps=%.3f",
			opts.zoom, period, even(f.width), even(f.height), f.fps))
	}
	bounds := segmentBoundsFor(opts, f.duration)
	// HDR must be converted before any geometry or grade work, and the order of
	// the zscale/tonemap/zscale chain matters: linear light in, tone map, 709 out.
	if opts.tonemap != "" && opts.tonemap != "off" {
		algo := opts.tonemap
		if algo == "auto" {
			algo = "hable"
		}
		if opts.tonemap != "auto" || isHDR(f.path) {
			if zscaleAvailable() {
				filters = append(filters, fmt.Sprintf("zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=%s:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p", algo))
			} else {
				fmt.Fprintln(os.Stderr, "note: HDR input but this ffmpeg build has no zscale; tonemap skipped")
			}
		}
	}
	// Order matters: crop, restore size, retime, burn subtitles/watermark, then
	// pad the dark border. Subtitles must render after the geometry filters so
	// their size and position survive the crop; padding last keeps them inside
	// the picture area instead of on the border.
	targetW, targetH := 0, 0
	if opts.crop > 0 {
		keep := 1 - opts.crop
		switch {
		case opts.cropDrift > 0 && len(bounds) > 1:
			x := "(iw-ow)/2" + segmentTerms(float64(opts.cropDrift), bounds, opts.segmentSeed+5)
			y := "(ih-oh)/2" + segmentTerms(float64(opts.cropDrift), bounds, opts.segmentSeed+6)
			filters = append(filters, fmt.Sprintf(
				"crop=trunc(iw*%.6f/2)*2:trunc(ih*%.6f/2)*2:x='%s':y='%s'", keep, keep, x, y))
		case opts.cropDrift > 0:
			// The crop window itself walks: the size is constant (so the encoder
			// is happy) but the registration point drifts, which is what a
			// frame-level matcher normalises against.
			filters = append(filters, fmt.Sprintf(
				"crop=trunc(iw*%.6f/2)*2:trunc(ih*%.6f/2)*2:x='(iw-ow)/2+%d*sin(2*PI*(t+%.3f)/11.3)':y='(ih-oh)/2+%d*cos(2*PI*(t+%.3f)/7.9)'",
				keep, keep, opts.cropDrift, opts.driftPhase, opts.cropDrift, opts.driftPhase))
		default:
			filters = append(filters, fmt.Sprintf("crop=trunc(iw*%.6f/2)*2:trunc(ih*%.6f/2)*2", keep, keep))
		}
		if f.width > 0 && f.height > 0 {
			// Vary the restored width down and height up by a fraction of a
			// percent. The aspect change is invisible but alters the DAR hash.
			w := float64(f.width) * (1 - opts.scaleJitter)
			h := float64(f.height) * (1 + opts.scaleJitter)
			if opts.targetWidth > 0 && f.width > 0 {
				// Land on an off-catalogue width while keeping the source aspect,
				// then derive an even height and apply the small aspect jitter.
				w = float64(opts.targetWidth)
				h = w * float64(f.height) / float64(f.width) * (1 + 2*opts.scaleJitter)
			}
			targetW, targetH = even(int(math.Round(w))), even(int(math.Round(h)))
			if opts.maxHeight > 0 && targetH > opts.maxHeight {
				// The border canvas must follow the ceiling, or the later pad would
				// upscale the picture back to the source height.
				s := float64(opts.maxHeight) / float64(targetH)
				targetW, targetH = even(int(math.Round(float64(targetW)*s))), even(opts.maxHeight)
			}
			innerW, innerH := targetW, targetH
			if opts.border > 0 {
				innerW = even(int(math.Round(float64(targetW) * (1 - 2*opts.border))))
				innerH = even(int(math.Round(float64(targetH) * (1 - 2*opts.border))))
			}
			filters = append(filters, fmt.Sprintf("scale=%d:%d", innerW, innerH))
		}
	}
	if opts.rotate != 0 || opts.rotateDrift > 0 {
		if opts.rotateDrift > 0 && len(bounds) > 1 {
			// Piecewise tilt: the geometry changes between spans, so it is not one
			// constant rotation a matcher can apply back.
			expr := segmentExpr(opts.rotate, opts.rotateDrift, bounds, opts.segmentSeed+7)
			filters = append(filters, fmt.Sprintf("rotate='(%s)*PI/180':fillcolor=0x0b0b0f", expr))
		} else {
			filters = append(filters, fmt.Sprintf("rotate=%.5f*PI/180:fillcolor=0x0b0b0f", opts.rotate))
		}
	}
	if opts.mirror {
		filters = append(filters, "hflip")
	}
	if opts.maxHeight > 0 && f.height > opts.maxHeight && targetW == 0 {
		filters = append(filters, fmt.Sprintf("scale=-2:%d", opts.maxHeight))
	}
	if opts.colorStrong || opts.color || opts.gradeDrift > 0 || len(bounds) > 1 {
		filters = append(filters, gradeFilter(opts, bounds))
	}
	if len(bounds) > 1 {
		filters = append(filters, fmt.Sprintf("hue=h='%s':s='%s'",
			segmentExpr(0, opts.hueDrift, bounds, opts.segmentSeed+3),
			segmentExpr(1, opts.hueDrift*0.01, bounds, opts.segmentSeed+4)))
	} else if opts.hueDrift > 0 {
		filters = append(filters, fmt.Sprintf(
			"hue=h='%.3f*sin(2*PI*(t+%.3f)/29)':s='1+%.4f*sin(2*PI*(t+%.3f)/19)'",
			opts.hueDrift, opts.driftPhase, opts.hueDrift*0.01, opts.driftPhase))
	}
	if opts.grain {
		strength := 2
		if opts.colorStrong {
			strength = 3
		}
		mode := "t"
		if opts.gradeDrift > 0 || opts.hueDrift > 0 {
			mode = "t+u"
		}
		filters = append(filters, fmt.Sprintf("noise=alls=%d:allf=%s", strength, mode))
	}
	if opts.blend > 0 {
		// Mix the previous frame in. Two frames at 85/15 reads as a film look and
		// smears the per-frame residual spatial hashes are built from.
		w := math.Round(opts.blend*1000) / 1000
		filters = append(filters, fmt.Sprintf("tmix=frames=2:weights='%.3f %.3f'", 1-w, w))
	}
	var dropTerms []string
	if opts.drop > 0 {
		if opts.dropRandom {
			// Probability per frame. Unlike a fixed stride this schedule cannot be
			// estimated from the output and reversed.
			dropTerms = append(dropTerms, fmt.Sprintf("lt(random(0),%.6f)", opts.drop))
		} else if stride := int(math.Round(1 / opts.drop)); stride > 1 {
			dropTerms = append(dropTerms, fmt.Sprintf(`eq(mod(n\,%d)\,0)`, stride))
		}
	}
	for _, r := range opts.cutRanges {
		// Timestamps, not frame numbers: select stages are chained and n renumbers
		// on each stage's input while PTS survives, so a t-based range stays valid
		// no matter which chunk it lands in.
		start := float64(r.start) / f.fps
		end := (float64(r.end) + 0.5) / f.fps
		dropTerms = append(dropTerms, fmt.Sprintf(`between(t\,%.6f\,%.6f)`, start, end))
	}
	if len(dropTerms) > 0 {
		// ffmpeg's expression parser rejects a few hundred between() clauses
		// outright, and reports it as "Cannot allocate memory" during filter-graph
		// init, which sends you chasing the wrong problem. Chain one select per
		// chunk instead: each keeps every frame outside its own ranges, so the
		// chained stages drop exactly the union.
		const maxTermsPerSelect = 40
		for start := 0; start < len(dropTerms); start += maxTermsPerSelect {
			end := start + maxTermsPerSelect
			if end > len(dropTerms) {
				end = len(dropTerms)
			}
			filters = append(filters, fmt.Sprintf(`select='not(%s)'`, strings.Join(dropTerms[start:end], "+")))
		}
	}
	rate := rateFor(opts, int(f.duration*f.fps))
	if rate != 1 {
		if opts.drop > 0 {
			// The select stage already removed the dropped frames, so N counts only
			// survivors: the divisor is the plain tempo. Using rate here would apply
			// the drop twice and leave the video shorter than the audio.
			filters = append(filters, fmt.Sprintf("setpts=N/(FRAME_RATE*%.6f)/TB", opts.speed))
		} else {
			// Removed cut frames leave gaps in PTS, which already shorten the
			// timeline; dividing by the plain tempo preserves them.
			filters = append(filters, fmt.Sprintf("setpts=PTS/%.6f", opts.speed))
		}
	}
	if opts.fps != "" {
		filters = append(filters, "fps="+opts.fps)
	}
	if burn != "" {
		filters = append(filters, subtitlesFilter(burn))
	}
	if opts.watermark != "" {
		filters = append(filters, watermarkFilter(opts))
	}
	if opts.border > 0 && targetW > 0 && targetH > 0 {
		filters = append(filters, fmt.Sprintf("pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=0x0b0b0f", targetW, targetH))
	}
	if len(filters) > 0 {
		args = append(args, "-vf", strings.Join(filters, ","))
	}
	// The source may be variable-frame-rate (DramaBox reports odd average rates).
	// Pass timestamps through instead of letting the encoder invent a CFR clock.
	if opts.speed != 1 || opts.fps != "" || opts.drop > 0 {
		args = append(args, "-fps_mode", "passthrough")
	}
	// Decode and the filter graph stay on the CPU even when NVENC handles the
	// encode, so cap their worker count too or the render still saturates every
	// core. -filter_threads applies to the simple -vf graph built above.
	if opts.threads > 0 {
		args = append(args, "-filter_threads", strconv.Itoa(opts.threads))
	}
	args = append(args, encoderVideoArgs(opts)...)
	if !opts.useNV && opts.threads > 0 {
		args = append(args, "-threads", strconv.Itoa(opts.threads))
	}
	if opts.gop > 0 {
		args = append(args, "-g", strconv.Itoa(opts.gop))
	}
	if opts.bframes >= 0 {
		args = append(args, "-bf", strconv.Itoa(opts.bframes))
	}
	if opts.maxrate != "" {
		args = append(args, "-maxrate", opts.maxrate, "-bufsize", bufferFor(opts.maxrate, opts.bufsize))
	}
	outRate := f.audioRate
	if opts.audioRate > 0 {
		outRate = opts.audioRate
	}
	if opts.loudnorm != "" && outRate == 0 {
		// loudnorm resamples to 192 kHz internally; land the programme back on a
		// real delivery rate whether or not the caller asked for one.
		outRate = 48000
	}
	rate = rateFor(opts, int(f.duration*f.fps))
	var audioFilters []string
	ratio := 1 + opts.pitch
	segmentedPitch := len(bounds) > 1 && opts.pitch != 0 && opts.formant && formantAvailable() && f.audioRate > 0
	switch {
	case segmentedPitch:
		// Pitch is applied per span in the graph below; only the global tempo and
		// the delivery rate belong in the tail chain.
		if rate != 1 {
			audioFilters = append(audioFilters, fmt.Sprintf("atempo=%.6f", rate))
		}
		if outRate > 0 && outRate != f.audioRate {
			audioFilters = append(audioFilters, fmt.Sprintf("aresample=%d", outRate))
		}
	case opts.pitch != 0 && opts.formant && formantAvailable():
		// rubberband moves pitch without moving duration and keeps the formants,
		// so a larger shift still sounds like the same speaker. The timeline is
		// then compressed only by the tempo change, exactly like the plain path.
		audioFilters = append(audioFilters, fmt.Sprintf("rubberband=pitch=%.6f", ratio))
		if rate != 1 {
			audioFilters = append(audioFilters, fmt.Sprintf("atempo=%.6f", rate))
		}
		if outRate > 0 && outRate != f.audioRate {
			audioFilters = append(audioFilters, fmt.Sprintf("aresample=%d", outRate))
		}
	case opts.pitch != 0 && f.audioRate > 0:
		// asetrate changes pitch and duration together; aresample restores the
		// container rate and the compensating atempo restores duration. Net
		// duration change is still exactly opts.speed, but the spectral fingerprint
		// moves by opts.pitch.
		audioFilters = append(audioFilters,
			fmt.Sprintf("asetrate=%d", int(math.Round(float64(f.audioRate)*ratio))),
			fmt.Sprintf("aresample=%d", outRate),
			fmt.Sprintf("atempo=%.6f", rate/ratio))
	default:
		if rate != 1 {
			// atempo changes duration without shifting pitch. For TV-style speech
			// the 1.02-1.035 range is essentially undetectable inside the mix.
			audioFilters = append(audioFilters, fmt.Sprintf("atempo=%.6f", rate))
		}
		if outRate > 0 && outRate != f.audioRate {
			audioFilters = append(audioFilters, fmt.Sprintf("aresample=%d", outRate))
		}
	}
	if opts.audioShape {
		audioFilters = append(audioFilters, "highpass=f=60", "acompressor=threshold=-18dB:ratio=2.5")
	}
	if opts.phaser > 0 {
		// A slow allpass sweep moves the spectral envelope while staying under the
		// dialogue. Chromaprint-style hashes key on that envelope.
		audioFilters = append(audioFilters, fmt.Sprintf(
			"aphaser=type=sinusoidal:in_gain=0.5:out_gain=0.7:delay=3:decay=%.3f:speed=0.35", opts.phaser))
	}
	if opts.compand {
		// Reshape dynamics: quiet passages are lifted, peaks are tamed, so the
		// per-second energy curve no longer lines up with the original.
		audioFilters = append(audioFilters, "compand=attacks=0.02:decays=0.22:points=-70/-70|-30/-18|0/-6")
	}
	if opts.audioRoom {
		// A width lift and a pink bed. Neither changes duration: they just move the
		// spectral/stereo cues a fingerprint would key on. The strong variant is
		// around -32 dB, audible as air but still under dialogue.
		bass, treble, width := 2.0, 1.5, 1.18
		if opts.roomStrong {
			bass, treble, width = 3.0, 2.5, 1.35
		}
		audioFilters = append(audioFilters,
			fmt.Sprintf("bass=g=%.1f:f=110", bass),
			fmt.Sprintf("treble=g=%.1f:f=6500", treble),
			fmt.Sprintf("extrastereo=m=%.2f", width))
	}
	if opts.space {
		// A light chorus and two short reflections break the exact envelope while
		// still reading as a normal room rather than an effect.
		audioFilters = append(audioFilters,
			"chorus=0.7:0.9:40|55:0.35|0.28:0.25|0.3:0.35|0.4",
			"aecho=0.8:0.7:18|32:0.22|0.16")
	}
	if opts.haas > 0 {
		// A few ms between channels is inaudible in stereo but comb-filters the
		// mono sum most fingerprints are computed from.
		audioFilters = append(audioFilters, fmt.Sprintf("adelay=%d|0", opts.haas))
	}
	if opts.loudnorm != "" {
		// Re-level the programme against a per-job jittered target. Integrate last
		// so nothing downstream changes the loudness the encoder sees.
		audioFilters = append(audioFilters, "loudnorm="+opts.loudnorm)
		if outRate > 0 {
			audioFilters = append(audioFilters, fmt.Sprintf("aresample=%d", outRate))
		}
	}
	// Extra audio tracks are copied rather than filtered: the programme chain is
	// built for the first track, and a dual-audio source keeps its second language.
	extraAudio := audioTrackCount(f.path) - 1
	if extraAudio < 0 {
		extraAudio = 0
	}
	// A tempo change or an audio filter cannot stream-copy the source audio.
	if opts.audio == "copy" && len(audioFilters) == 0 && musicIdx < 0 {
		args = append(args, "-c:a", "copy", "-map", "0:a:0?")
		for i := 1; i <= extraAudio; i++ {
			args = append(args, "-map", fmt.Sprintf("0:a:%d?", i))
		}
	} else {
		// Pad so the audio is never the stream that ends first, then cap the output at
		// the expected timeline length. A plain -shortest would also stop on a short
		// subtitle stream, so the cap is explicit: it trims loudnorm's residual tail
		// and never depends on which stream ends first.
		if f.duration > 0 && rate > 0 {
			// Cap at the encoded video length, not the container duration: the
			// container can include audio priming past the last frame, and using it
			// would leave the padded audio longer than the picture.
			limit := videoStreamSeconds(f.path)
			if limit <= 0 {
				limit = f.duration
			}
			args = append(args, "-t", strconv.FormatFloat(limit/rate+0.01, 'f', 3, 64))
		}
		bitrate := opts.audio
		if bitrate == "copy" || bitrate == "" {
			bitrate = "160k"
		}
		if extraAudio > 0 {
			args = append(args, "-c:a:0", "aac", "-b:a:0", bitrate, "-ac:a:0", "2")
			if outRate > 0 {
				args = append(args, "-ar:a:0", strconv.Itoa(outRate))
			}
		} else {
			args = append(args, "-c:a", "aac", "-b:a", bitrate, "-ac", "2")
			if outRate > 0 {
				args = append(args, "-ar", strconv.Itoa(outRate))
			}
		}
		if (musicIdx >= 0 || opts.audioRoom || segmentedPitch) && f.audioRate > 0 {
			chain := strings.Join(audioFilters, ",")
			if chain == "" {
				chain = "anull"
			}
			prefix := ""
			programme := "[0:a]"
			if segmentedPitch {
				prefix = segmentPitchGraph(bounds, opts.pitch, opts.segmentSeed, opts.segmentPitchSpread) + ";"
				programme = "[segbase]"
			}
			var graph string
			switch {
			case musicIdx >= 0:
				// Music loops, is ducked by the programme, then mixed underneath.
				// amix duration=first keeps the programme length authoritative.
				graph = fmt.Sprintf("%s%s%s[main];[main]asplit=2[keep][sc];[%d:a]volume=%.1fdB,aresample=%d[bed];[bed][sc]sidechaincompress=threshold=0.03:ratio=8:attack=20:release=300[duck];[keep][duck]amix=inputs=2:duration=first:dropout_transition=0[aout]",
					prefix, programme, chain, musicIdx, opts.musicDB, outRate)
			case opts.audioRoom:
				amplitude := 0.012
				if opts.roomStrong {
					amplitude = 0.024
				}
				color := opts.noiseColor
				if color == "" {
					color = "pink"
				}
				graph = fmt.Sprintf("%s%s%s[a];anoisesrc=color=%s:amplitude=%.3f:sample_rate=%d,lowpass=f=9000[n];[a][n]amix=inputs=2:duration=first:dropout_transition=0[aout]",
					prefix, programme, chain, color, amplitude, outRate)
			default:
				// Segmented pitch with no bed: the concat output is the programme.
				graph = prefix + programme + chain + ",apad[aoutp]"
			}
			if !strings.HasSuffix(graph, "[aoutp]") {
				graph += ";[aout]apad[aoutp]"
			}
			args = append(args, "-filter_complex", graph, "-map", "[aoutp]")
		} else {
			if len(audioFilters) > 0 {
				audioFilters = append(audioFilters, "apad")
				if extraAudio > 0 {
					args = append(args, "-filter:a:0", strings.Join(audioFilters, ","))
				} else {
					args = append(args, "-af", strings.Join(audioFilters, ","))
				}
			}
			args = append(args, "-map", "0:a:0?")
		}
		for i := 1; i <= extraAudio; i++ {
			args = append(args, "-map", fmt.Sprintf("0:a:%d?", i), "-c:a:"+strconv.Itoa(i), "copy")
		}
	}
	if len(mux) > 0 {
		args = append(args, "-c:s", "mov_text")
		for i, sf := range mux {
			args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "language="+iso6392(sf.lang))
		}
	}
	args = append(args, "-movflags", "+faststart", dest)
	return args
}

// iso3 maps the provider's two-letter codes onto the ISO 639-2 tags MP4
// subtitle tracks expect.
var iso3 = map[string]string{
	"en": "eng", "de": "deu", "fr": "fra", "es": "spa", "pt": "por",
	"it": "ita", "ja": "jpn", "ko": "kor", "zh": "zho", "tr": "tur",
	"pl": "pol", "vi": "vie", "th": "tha", "in": "ind", "id": "ind",
	"ru": "rus", "ar": "ara", "hi": "hin", "nl": "nld", "sv": "swe",
	"da": "dan", "fi": "fin", "no": "nor", "cs": "ces", "hu": "hun",
	"ro": "ron", "el": "ell", "uk": "ukr", "he": "heb", "fa": "fas",
	"ms": "msa", "tl": "tgl", "fil": "fil",
}

func iso6392(code string) string {
	if v, ok := iso3[strings.ToLower(code)]; ok {
		return v
	}
	return code
}

// availableSubtitles returns the retimed sidecars prepared for this file, or the
// originals beside the movie when the timeline is unchanged.
func availableSubtitles(movie string, opts options) []subtitleFile {
	if opts.subsPrepared {
		return opts.sidecars
	}
	return subtitleFiles(movie)
}

// muxedSubtitleCount is the number of sidecar tracks added as soft streams.
func muxedSubtitleCount(movie string, opts options) int {
	return muxedSubtitleCountFor(movie, opts)
}

func muxedSubtitleCountFor(movie string, opts options) int {
	if opts.mode != "encode" || opts.subtitles == "off" || opts.subtitleMux == "off" {
		return 0
	}
	files := availableSubtitles(movie, opts)
	burn := ""
	if opts.burnSubtitles {
		burn = pickBurn(files, opts.subtitleLang)
	}
	n := 0
	for _, sf := range files {
		if sf.path != burn {
			n++
		}
	}
	return n
}

// subtitleFile is one SRT beside a movie.
type subtitleFile struct {
	lang string
	path string
}

// subtitleFiles lists every sidecar track, sorted by language.
func subtitleFiles(movie string) []subtitleFile {
	base := strings.TrimSuffix(movie, filepath.Ext(movie))
	matches, _ := filepath.Glob(base + ".*.srt")
	out := make([]subtitleFile, 0, len(matches))
	for _, path := range matches {
		lang := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), filepath.Base(base)+"."), ".srt")
		if lang != "" {
			out = append(out, subtitleFile{lang: strings.ToLower(lang), path: path})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].lang < out[j].lang })
	return out
}

// subtitleSidecarLang picks the requested burn language, falling back to the
// usual English-or-first preference.
func subtitleSidecarLang(movie, lang string) string {
	return pickBurn(subtitleFiles(movie), lang)
}

func pickBurn(files []subtitleFile, lang string) string {
	if lang != "" {
		for _, sf := range files {
			if sf.lang == strings.ToLower(lang) {
				return sf.path
			}
		}
	}
	for _, sf := range files {
		if sf.lang == "en" {
			return sf.path
		}
	}
	if len(files) > 0 {
		return files[0].path
	}
	return ""
}

// subtitleSidecar finds the SRT to burn, preferring English.
func subtitleSidecar(path string) string {
	files := subtitleFiles(path)
	for _, sf := range files {
		if sf.lang == "en" {
			return sf.path
		}
	}
	if len(files) > 0 {
		return files[0].path
	}
	return ""
}

// srtClock matches SRT timestamps, including stamps beyond 99 hours.
var srtClock = regexp.MustCompile(`(\d{2,}):(\d{2}):(\d{2})[,.](\d{3})`)

// retimedSidecars writes speed-adjusted copies of every sidecar into dir. SRT
// cues are muxed against the compressed video timeline, so they must be divided
// by the same factor as setpts; otherwise every cue drifts forward.
func retimedSidecars(movie, dir string, speed float64) ([]subtitleFile, bool, error) {
	files := subtitleFiles(movie)
	if len(files) == 0 {
		return nil, true, nil
	}
	out := make([]subtitleFile, 0, len(files))
	for _, sf := range files {
		body, err := os.ReadFile(sf.path)
		if err != nil {
			return nil, true, err
		}
		dest := filepath.Join(dir, filepath.Base(sf.path))
		if err := os.WriteFile(dest, []byte(retimeSRT(string(body), speed)), 0o644); err != nil {
			return nil, true, err
		}
		out = append(out, subtitleFile{lang: sf.lang, path: dest})
	}
	return out, true, nil
}

func retimeSRT(text string, speed float64) string {
	return srtClock.ReplaceAllStringFunc(text, func(stamp string) string {
		parts := srtClock.FindStringSubmatch(stamp)
		h, _ := strconv.Atoi(parts[1])
		m, _ := strconv.Atoi(parts[2])
		s, _ := strconv.Atoi(parts[3])
		ms, _ := strconv.Atoi(parts[4])
		total := float64(h*3600+m*60+s) + float64(ms)/1000
		return formatSRTTime(total / speed)
	})
}

func formatSRTTime(seconds float64) string {
	if seconds < 0 {
		seconds = 0
	}
	ms := int64(math.Round(seconds * 1000))
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, ms)
}

func sidecarDestination(movie, lang string) string {
	return strings.TrimSuffix(movie, filepath.Ext(movie)) + "." + lang + ".srt"
}

func copyFile(src, dest string) error {
	body, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, body, 0o644)
}

func even(n int) int {
	if n%2 != 0 {
		return n - 1
	}
	return n
}

type cutRange struct{ start, end int }

// rateFor is the total timeline compression: dropped frames remove duration
// before setpts divides it. Audio and subtitles use the same rate.
func rateFor(opts options, totalFrames int) float64 {
	dropped := opts.drop
	if totalFrames > 0 {
		dropped += float64(opts.cutFrames) / float64(totalFrames)
	}
	if dropped >= 0.5 {
		dropped = 0.5
	}
	return opts.speed / (1 - dropped)
}

var cutTimeRe = regexp.MustCompile(`pts_time:([0-9.]+)`)

// loudnormRe validates the I=..:TP=..:LRA=.. form the job passes.
var loudnormRe = regexp.MustCompile(`^I=-?[0-9]+(?:\.[0-9]+)?:TP=-?[0-9]+(?:\.[0-9]+)?:LRA=[0-9]+(?:\.[0-9]+)?$`)

// detectCuts returns frame ranges to remove after scene cuts. One ffmpeg decode
// pass locates the cuts; the ranges are then removed in the encode pass.
// sceneThreads bounds the scene-detection pass too; it is the one ffmpeg call
// that would otherwise use every core before the encode starts.
var sceneThreads int

// scenePriority keeps the detection pass out of the foreground too.
var scenePriority = "idle"

func detectCuts(path string, fps, lead, trim, threshold float64, maxCuts int) ([]cutRange, error) {
	// Thread count has to precede -i or it only affects the null muxer, and the
	// process priority has to be set after start so detection yields to the user
	// exactly like the encode does.
	args := []string{"-hide_banner", "-nostats"}
	if sceneThreads > 0 {
		args = append(args, "-threads", strconv.Itoa(sceneThreads))
	}
	args = append(args, "-i", path, "-an", "-vf", fmt.Sprintf("select='gt(scene,%.3f)',showinfo", threshold), "-f", "null", "-")
	cmd := exec.Command("ffmpeg", args...)
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	setProcessPriority(cmd.Process.Pid, scenePriority)
	err := cmd.Wait()
	body := logBuf.Bytes()
	if err != nil {
		return nil, err
	}
	seen := map[int]bool{}
	var frames []int
	for _, m := range cutTimeRe.FindAllSubmatch(body, -1) {
		t, _ := strconv.ParseFloat(string(m[1]), 64)
		frame := int(math.Round(t * fps))
		if frame > 2 && !seen[frame] {
			seen[frame] = true
			frames = append(frames, frame)
		}
	}
	sort.Ints(frames)
	if len(frames) > maxCuts && maxCuts > 0 {
		step := float64(len(frames)) / float64(maxCuts)
		kept := make([]int, 0, maxCuts)
		for i := 0; i < maxCuts; i++ {
			kept = append(kept, frames[int(float64(i)*step)])
		}
		frames = kept
	}
	before := int(math.Round(lead * fps))
	after := int(math.Round(trim * fps))
	if before < 0 {
		before = 0
	}
	if after < 1 {
		after = 1
	}
	raw := make([]cutRange, 0, len(frames)*2)
	for _, frame := range frames {
		if before > 0 && frame-before > 2 {
			raw = append(raw, cutRange{start: frame - before, end: frame - 1})
		}
		raw = append(raw, cutRange{start: frame, end: frame + after - 1})
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].start < raw[j].start })
	out := raw[:0]
	for _, r := range raw {
		if len(out) > 0 && r.start <= out[len(out)-1].end+1 {
			if r.end > out[len(out)-1].end {
				out[len(out)-1].end = r.end
			}
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// snapBounds returns n+1 span boundaries, each snapped to the nearest detected
// cut within 35% of a span. With no usable cut the equal division is kept.
func snapBounds(dur float64, n int, cuts []cutRange, fps float64) []float64 {
	if n < 2 || dur <= 0 {
		return nil
	}
	span := dur / float64(n)
	b := make([]float64, n+1)
	for i := range b {
		b[i] = float64(i) * span
	}
	times := make([]float64, 0, len(cuts))
	if fps > 0 {
		for _, r := range cuts {
			t := float64(r.start) / fps
			if t > 0.1 && t < dur-0.1 {
				times = append(times, t)
			}
		}
	}
	for k := 1; k < n; k++ {
		target := float64(k) * span
		best, bestD := target, span*0.35
		for _, t := range times {
			if d := math.Abs(t - target); d < bestD {
				best, bestD = t, d
			}
		}
		b[k] = best
	}
	for k := 1; k <= n; k++ {
		if b[k] < b[k-1]+0.05 {
			b[k] = b[k-1] + 0.05
		}
	}
	b[n] = dur
	return b
}

// segmentBoundsFor returns the span boundaries for this file: the cut-aligned
// ones from run() when present, otherwise an equal division.
func segmentBoundsFor(opts options, dur float64) []float64 {
	n := opts.segments
	if n < 2 || dur <= 0 {
		return nil
	}
	if len(opts.segmentBounds) == n+1 {
		return opts.segmentBounds
	}
	b := make([]float64, n+1)
	for i := range b {
		b[i] = dur * float64(i) / float64(n)
	}
	return b
}

// mergeRanges sorts and coalesces overlapping frame ranges.
func mergeRanges(in []cutRange) []cutRange {
	if len(in) == 0 {
		return nil
	}
	sort.Slice(in, func(i, j int) bool { return in[i].start < in[j].start })
	out := in[:0]
	for _, r := range in {
		if r.end < r.start {
			continue
		}
		if len(out) > 0 && r.start <= out[len(out)-1].end+1 {
			if r.end > out[len(out)-1].end {
				out[len(out)-1].end = r.end
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func rangeFrames(in []cutRange) int {
	total := 0
	for _, r := range in {
		if r.end >= r.start {
			total += r.end - r.start + 1
		}
	}
	return total
}

// chapterRanges removes n frames at the start and end of every chapter. Episode
// boundaries usually repeat the previous episode's last frames, so this deletes
// the duplicate and shortens each shot without a second encode.
func chapterRanges(marks []chapterMark, fps, startSec, endSec float64) ([]cutRange, int) {
	if fps <= 0 {
		return nil, 0
	}
	ns := int(math.Round(startSec * fps))
	ne := int(math.Round(endSec * fps))
	if ns < 0 {
		ns = 0
	}
	if ne < 0 {
		ne = 0
	}
	if ns == 0 && ne == 0 {
		return nil, 0
	}
	var raw []cutRange
	for _, m := range marks {
		start := int(math.Round(m.start * fps))
		end := int(math.Round(m.end * fps))
		if end-start <= ns+ne+2 {
			continue
		}
		if ns > 0 {
			raw = append(raw, cutRange{start: start, end: start + ns - 1})
		}
		if ne > 0 {
			raw = append(raw, cutRange{start: end - ne, end: end - 1})
		}
	}
	merged := mergeRanges(raw)
	return merged, rangeFrames(merged)
}

// chapterMark is one source chapter, in source-timeline seconds.
type chapterMark struct {
	start, end float64
	title      string
}

// chapterMapFile writes an ffmetadata file whose times are divided by speed, so
// chapter markers keep pointing at the same episode boundaries after retiming.
// An empty path with a nil error means the input has no chapters.
func chapterMapFile(movie, dir string, speed float64) (string, error) {
	marks, err := readChapters(movie)
	if err != nil || len(marks) == 0 {
		return "", err
	}
	var b strings.Builder
	b.WriteString(";FFMETADATA1\n")
	for _, c := range marks {
		start := int(math.Round(c.start * 1000 / speed))
		end := int(math.Round(c.end * 1000 / speed))
		if end <= start {
			end = start + 1
		}
		fmt.Fprintf(&b, "[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=%s\n", start, end, ffmetaEscape(c.title))
	}
	f, err := os.CreateTemp(dir, ".transcode-chapters-*.ffmeta")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	return name, f.Close()
}

func readChapters(movie string) ([]chapterMark, error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_chapters", "-of", "json", movie).Output()
	if err != nil {
		return nil, err
	}
	var v struct {
		Chapters []struct {
			Start string `json:"start_time"`
			End   string `json:"end_time"`
			Tags  struct {
				Title string `json:"title"`
			} `json:"tags"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, err
	}
	marks := make([]chapterMark, 0, len(v.Chapters))
	for _, c := range v.Chapters {
		start, err1 := strconv.ParseFloat(c.Start, 64)
		end, err2 := strconv.ParseFloat(c.End, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		marks = append(marks, chapterMark{start: start, end: end, title: c.Tags.Title})
	}
	return marks, nil
}

// ffmetaEscape applies the escaping ffmpeg's ffmetadata reader expects.
func ffmetaEscape(value string) string {
	return strings.NewReplacer(
		`\`, `\\`, `=`, `\=`, `;`, `\;`, `#`, `\#`, "\n", `\n`, "\r", "",
	).Replace(value)
}

// subtitlesFilter burns a sidecar SRT with a readable default style. Colons in
// the Windows path must be escaped for ffmpeg's filter parser.
func subtitlesFilter(path string) string {
	// Normalize both host-native paths and Windows paths supplied to a Linux
	// worker (filepath.ToSlash only handles the current OS separator).
	clean := strings.ReplaceAll(filepath.ToSlash(path), `\`, "/")
	clean = strings.ReplaceAll(clean, ":", `\:`)
	clean = strings.ReplaceAll(clean, "'", `\'`)
	style := "FontName=Arial,FontSize=18,PrimaryColour=&H00FFFFFF,OutlineColour=&H00000000,BorderStyle=1,Outline=1,Shadow=1,MarginV=28"
	return fmt.Sprintf("subtitles=filename='%s':force_style='%s'", clean, style)
}

// watermarkFilter builds a small drawtext overlay. The text sits on a
// translucent plate so it survives light scenes; the default corner is
// top-center at 10% of frame height, clear of the usual bottom subtitle region.
// "Caption | domain" renders as two centered lines; literal newlines also work.
func watermarkFilter(opts options) string {
	caption := strings.ReplaceAll(opts.watermark, "\r\n", "\n")
	caption = strings.Replace(caption, " | ", "\n", 1)
	text := strings.NewReplacer(
		`\`, `\\`, `:`, `\:`, `'`, `\'`, `%`, `\%`,
	).Replace(caption)
	font := strings.ReplaceAll(opts.wmFont, `\`, `/`)
	font = strings.ReplaceAll(font, ":", `\:`)

	var x, y string
	switch opts.watermarkX {
	case "tl":
		x, y = "24", "h*0.10"
	case "bl":
		x, y = "24", "h-th-24"
	case "br":
		x, y = "w-tw-24", "h-th-24"
	case "tr":
		x, y = "w-tw-24", "h*0.10"
	default: // tc
		x, y = "(w-tw)/2", "h*0.10"
	}
	return fmt.Sprintf(
		"drawtext=fontfile='%s':text='%s':fontcolor=white@%.2f:fontsize=%d:text_align=T+C:line_spacing=4:box=1:boxcolor=black@0.28:boxborderw=3:x=%s:y=%s",
		font, text, opts.wmOpacity, opts.wmSize, x, y)
}

// driftExpr renders base+amp*sin(...) as an ffmpeg expression. With amp 0 it is
// a plain constant so the older static profiles keep their exact arguments.
func driftExpr(base, amp, period, phase float64) string {
	if amp == 0 {
		return strconv.FormatFloat(base, 'f', 3, 64)
	}
	return fmt.Sprintf("%.3f+%.4f*sin(2*PI*(t+%.3f)/%.1f)", base, amp, phase, period)
}

// gradeFilter builds the eq stage. Static grades stay exactly as they were; a
// drift makes contrast, saturation and gamma ride three different periods, so
// no constant grade describes the file and a fitted transform cannot be undone.
func gradeFilter(opts options, bounds []float64) string {
	contrast, sat, gamma := 1.0, 1.0, 1.0
	if opts.colorStrong {
		contrast, sat, gamma = 1.07, 1.13, 1.03
	} else if opts.color {
		contrast, sat, gamma = 1.03, 1.06, 1.01
	}
	if len(bounds) > 1 {
		// One value per span, selected with gte/lt so the boundaries never
		// overlap. No re-encode, no joins: the whole file is one filter graph.
		return fmt.Sprintf("eq=contrast='%s':saturation='%s':gamma='%s'",
			segmentExpr(contrast, opts.gradeDrift, bounds, opts.segmentSeed),
			segmentExpr(sat, opts.gradeDrift*0.8, bounds, opts.segmentSeed+1),
			segmentExpr(gamma, opts.gradeDrift*0.4, bounds, opts.segmentSeed+2))
	}
	if opts.gradeDrift == 0 {
		return fmt.Sprintf("eq=contrast=%.2f:saturation=%.2f:gamma=%.2f", contrast, sat, gamma)
	}
	return fmt.Sprintf("eq=contrast='%s':saturation='%s':gamma='%s'",
		driftExpr(contrast, opts.gradeDrift, 31, opts.driftPhase),
		driftExpr(sat, opts.gradeDrift*0.8, 17, opts.driftPhase),
		driftExpr(gamma, opts.gradeDrift*0.4, 47, opts.driftPhase))
}

// segmentExpr returns base plus one pseudo-random offset per span, selected
// with gte(t,a)*lt(t,b). The product is 1 inside exactly one span, so the
// expression is piecewise constant and never double-counts a boundary.
func segmentExpr(base, amp float64, bounds []float64, seed int64) string {
	if len(bounds) < 2 || amp == 0 {
		return strconv.FormatFloat(base, 'f', 3, 64)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%.3f", base)
	fmt.Fprint(&b, segmentTerms(amp, bounds, seed))
	return b.String()
}

// segmentTerms builds only the offsets, for expressions that already have a
// base (a crop x/y origin, for example).
func segmentTerms(amp float64, bounds []float64, seed int64) string {
	if len(bounds) < 2 || amp == 0 {
		return ""
	}
	r := rand.New(rand.NewSource(seed))
	var b strings.Builder
	for i := 0; i < len(bounds)-1; i++ {
		v := (r.Float64()*2 - 1) * amp
		fmt.Fprintf(&b, "+gte(t,%.3f)*lt(t,%.3f)*%.4f", bounds[i], bounds[i+1], v)
	}
	return b.String()
}

// segmentPitchGraph splits the programme at the given boundaries, shifts each
// span by its own pitch ratio and concatenates them inside one filter graph.
// concat is sample-accurate, so there is no container priming at the joins.
func segmentPitchGraph(bounds []float64, pitch float64, seed int64, spread float64) string {
	r := rand.New(rand.NewSource(seed))
	var b strings.Builder
	for i := 0; i < len(bounds)-1; i++ {
		p := pitch * (1 + (r.Float64()*2-1)*spread)
		if p > 0.09 {
			p = 0.09
		}
		if p < -0.09 {
			p = -0.09
		}
		fmt.Fprintf(&b, "[0:a]atrim=%.3f:%.3f,asetpts=N/SR/TB,rubberband=pitch=%.6f[a%d];",
			bounds[i], bounds[i+1], 1+p, i)
	}
	for i := 0; i < len(bounds)-1; i++ {
		fmt.Fprintf(&b, "[a%d]", i)
	}
	fmt.Fprintf(&b, "concat=n=%d:v=0:a=1[segbase]", len(bounds)-1)
	return b.String()
}

// runFFmpeg starts ffmpeg at the requested priority. Lowering the priority is
// how a long encode stays in the background instead of starving the desktop.
// runFFmpeg runs ffmpeg with priority applied after start.
func runFFmpeg(args []string, priority string) error {
	cmd := exec.Command("ffmpeg", args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	setProcessPriority(cmd.Process.Pid, priority)
	return cmd.Wait()
}

// runFFmpegProgress runs ffmpeg with -progress pipe:1 and relays the
// out_time_ms lines (throttled to one per second) to stdout as
// "progress_out_time_ms=<us>". The supervising process knows the source
// duration and turns that into a percentage; transcode itself never guesses.
// A final "progress_end=1" line marks the encode finishing.
func runFFmpegProgress(args []string, priority string) error {
	cmd := exec.Command("ffmpeg", append([]string{"-progress", "pipe:1", "-nostats"}, args...)...)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	setProcessPriority(cmd.Process.Pid, priority)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := stdout.Read(buf)
			if n > 0 {
				for _, line := range strings.Split(string(buf[:n]), "\n") {
					line = strings.TrimSpace(line)
					if !strings.HasPrefix(line, "out_time_ms=") && line != "progress=end" {
						continue
					}
					if strings.HasPrefix(line, "out_time_ms=") {
						if v, perr := strconv.ParseInt(strings.TrimPrefix(line, "out_time_ms="), 10, 64); perr == nil && v >= 0 {
							fmt.Printf("progress_out_time_ms=%d\n", v)
						}
					} else {
						fmt.Printf("progress_end=1\n")
					}
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	return cmd.Wait()
}

var (
	nvencOnce sync.Once
	nvencOK   bool
)

// encoderVideoArgs returns the codec-specific encode options. Both the real
// encode and the capability probe use this one function, so a candidate that
// passes the probe is guaranteed to accept the same options at run time.
func encoderVideoArgs(opts options) []string {
	h265 := opts.codec == "h265"
	name := opts.encoder
	if name == "" {
		if opts.useNV {
			name = "nvenc"
		} else {
			name = "cpu"
		}
	}
	switch name {
	case "nvenc":
		codec := "h264_nvenc"
		if h265 {
			codec = "hevc_nvenc"
		}
		args := []string{"-c:v", codec, "-preset", nvencPreset(opts.preset),
			"-tune", "hq", "-rc", "vbr", "-cq", strconv.Itoa(opts.crf), "-b:v", "0",
			"-pix_fmt", "yuv420p"}
		if !h265 {
			args = append(args, "-profile:v", "high")
		}
		return args
	case "qsv":
		codec := "h264_qsv"
		if h265 {
			codec = "hevc_qsv"
		}
		return []string{"-c:v", codec, "-preset", qsvPreset(opts.preset),
			"-global_quality", strconv.Itoa(opts.crf), "-look_ahead", "0", "-pix_fmt", "yuv420p"}
	case "amf":
		codec := "h264_amf"
		if h265 {
			codec = "hevc_amf"
		}
		return []string{"-c:v", codec, "-quality", "balanced", "-rc", "cqp",
			"-qp_i", strconv.Itoa(opts.crf), "-qp_p", strconv.Itoa(opts.crf), "-pix_fmt", "yuv420p"}
	case "videotoolbox":
		codec := "h264_videotoolbox"
		if h265 {
			codec = "hevc_videotoolbox"
		}
		return []string{"-c:v", codec, "-q:v", strconv.Itoa(vtQuality(opts.crf)), "-pix_fmt", "yuv420p"}
	}
	if h265 {
		return []string{"-c:v", "libx265", "-preset", opts.preset, "-crf", strconv.Itoa(opts.crf + 2),
			"-tag:v", "hvc1", "-x265-params", "log-level=error"}
	}
	return []string{"-c:v", "libx264", "-preset", opts.preset, "-crf", strconv.Itoa(opts.crf),
		"-pix_fmt", "yuv420p", "-profile:v", "high", "-level", "4.2"}
}

var (
	encoderMu    sync.Mutex
	encoderCache = map[string]bool{}
)

// encoderWorks runs a short real encode with the same options the job will use.
// Presence in `ffmpeg -encoders` is not enough: missing drivers and unsupported
// options only show up when the encoder actually runs.
func encoderWorks(name string, opts options) bool {
	if name == "cpu" {
		return true
	}
	key := name + "|" + opts.codec + "|" + strconv.Itoa(opts.crf) + "|" + opts.preset
	encoderMu.Lock()
	if v, ok := encoderCache[key]; ok {
		encoderMu.Unlock()
		return v
	}
	encoderMu.Unlock()
	probe := opts
	probe.encoder = name
	args := []string{"-v", "error", "-f", "lavfi", "-i", "color=c=black:s=256x144:r=25:d=0.2"}
	args = append(args, encoderVideoArgs(probe)...)
	args = append(args, "-f", "null", "-")
	ok := exec.Command("ffmpeg", args...).Run() == nil
	encoderMu.Lock()
	encoderCache[key] = ok
	encoderMu.Unlock()
	return ok
}

// resolveEncoder picks the hardware encoder that actually works with the args
// this job will use, falling back to the CPU.
func resolveEncoder(opts options) string {
	if opts.encoder != "auto" {
		if opts.encoder == "cpu" || encoderWorks(opts.encoder, opts) {
			return opts.encoder
		}
		fmt.Fprintf(os.Stderr, "note: %s failed its encode probe; using the CPU encoder\n", opts.encoder)
		return "cpu"
	}
	for _, name := range []string{"nvenc", "qsv", "videotoolbox", "amf"} {
		if encoderWorks(name, opts) {
			return name
		}
	}
	return "cpu"
}

func qsvPreset(p string) string {
	switch p {
	case "ultrafast", "superfast", "veryfast", "faster":
		return "veryfast"
	case "fast":
		return "fast"
	case "medium":
		return "medium"
	}
	return "slow"
}

// vtQuality maps the CRF ladder onto VideoToolbox's 0-100 quality scale.
func vtQuality(crf int) int {
	q := 100 - (crf-16)*3
	if q > 90 {
		q = 90
	}
	if q < 30 {
		q = 30
	}
	return q
}

// nvencAvailable reports whether this ffmpeg build and driver expose NVENC.
func nvencAvailable() bool {
	nvencOnce.Do(func() {
		out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
		nvencOK = err == nil && strings.Contains(string(out), "h264_nvenc")
	})
	return nvencOK
}

var (
	formantOnce sync.Once
	formantOK   bool
	// formantCapability, when non-nil, replaces the ffmpeg probe. Tests that
	// assert graph shape set it so the result does not depend on the ffmpeg
	// build the host happens to have.
	formantCapability *bool
)

// formantAvailable reports whether this ffmpeg build exposes rubberband. When
// it does not, the pitch path falls back to the asetrate/atempo pair.
func formantAvailable() bool {
	if formantCapability != nil {
		return *formantCapability
	}
	formantOnce.Do(func() {
		out, err := exec.Command("ffmpeg", "-hide_banner", "-filters").Output()
		formantOK = err == nil && strings.Contains(string(out), " rubberband ")
	})
	return formantOK
}

var (
	zscaleOnce sync.Once
	zscaleOK   bool
	// zscaleCapability is the tonemap equivalent of formantCapability.
	zscaleCapability *bool
)

// zscaleAvailable reports whether this ffmpeg build can do the linear-light
// HDR conversion. Without it a tonemap request is skipped rather than failing
// the whole job.
func zscaleAvailable() bool {
	if zscaleCapability != nil {
		return *zscaleCapability
	}
	zscaleOnce.Do(func() {
		out, err := exec.Command("ffmpeg", "-hide_banner", "-filters").Output()
		zscaleOK = err == nil && strings.Contains(string(out), " zscale ")
	})
	return zscaleOK
}

// isHDR reports whether the first video stream uses a PQ or HLG transfer.
func isHDR(path string) bool {
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return false
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=color_transfer", "-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(string(out))) {
	case "smpte2084", "arib-std-b67":
		return true
	}
	return false
}

// videoStreamSeconds is the video stream's own duration. Unlike the container
// duration it does not include trailing audio priming, so it is the right
// reference for capping a padded audio track.
func videoStreamSeconds(path string) float64 {
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return 0
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=duration", "-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return v
}

// audioTrackCount counts the source audio streams. The first track goes through
// the filter chain; the rest are copied so a dual-audio source keeps both.
func audioTrackCount(path string) int {
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return 1
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a",
		"-show_entries", "stream=index", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 1
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	if n < 1 {
		return 1
	}
	return n
}

// bufferFor returns the configured buffer, or twice the cap when only maxrate
// was given (ffmpeg's VBV wants both).
func bufferFor(maxrate, bufsize string) string {
	if bufsize != "" {
		return bufsize
	}
	suffix := ""
	num := maxrate
	if n := len(num); n > 0 {
		switch num[n-1] {
		case 'k', 'K', 'm', 'M':
			suffix = num[n-1:]
			num = num[:n-1]
		}
	}
	v, err := strconv.Atoi(num)
	if err != nil {
		return maxrate
	}
	return strconv.Itoa(v*2) + suffix
}

// nvencPreset maps the x264 preset names onto NVENC's p1..p7 ladder.
func nvencPreset(p string) string {
	switch p {
	case "ultrafast", "superfast", "veryfast":
		return "p3"
	case "faster", "fast":
		return "p4"
	case "medium":
		return "p5"
	case "slow":
		return "p6"
	case "slower", "veryslow":
		return "p7"
	}
	return "p5"
}

// probe returns duration, frame dimensions and the first audio sample rate;
// failures are non-fatal (0 values). Width is needed to scale a cropped frame
// back to its source size; the rate is needed for a pitch shift.
func probe(path string) (float64, int, int, float64, int) {
	cmd := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "format=duration:stream=width,height,r_frame_rate,sample_rate,codec_type",
		"-of", "json", path)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, 0, 0, 0
	}
	var v struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Width      int    `json:"width"`
			Height     int    `json:"height"`
			FrameRate  string `json:"r_frame_rate"`
			SampleRate string `json:"sample_rate"`
			CodecType  string `json:"codec_type"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &v) != nil {
		return 0, 0, 0, 0, 0
	}
	d, _ := strconv.ParseFloat(v.Format.Duration, 64)
	w, h, fps, rate := 0, 0, 0.0, 0
	for _, s := range v.Streams {
		if s.CodecType == "video" && s.Width > w && s.Height > h {
			w, h = s.Width, s.Height
			parts := strings.SplitN(s.FrameRate, "/", 2)
			if len(parts) == 2 {
				a, _ := strconv.ParseFloat(parts[0], 64)
				b, _ := strconv.ParseFloat(parts[1], 64)
				if b > 0 {
					fps = a / b
				}
			}
		}
		if s.CodecType == "audio" && rate == 0 {
			rate, _ = strconv.Atoi(s.SampleRate)
		}
	}
	return d, w, h, fps, rate
}
