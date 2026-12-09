package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// pinCapabilities overrides the ffmpeg feature probes for the duration of a
// test, so graph-shape assertions do not depend on which filters the host's
// ffmpeg build was compiled with. A runner without ffmpeg at all (or a Debian
// build without rubberband/zimg) would otherwise report false and fail tests
// that only care about argv shape.
func pinCapabilities(t *testing.T, rubberband, zscale bool) {
	t.Helper()
	prevFormant, prevZscale := formantCapability, zscaleCapability
	formantCapability, zscaleCapability = &rubberband, &zscale
	t.Cleanup(func() { formantCapability, zscaleCapability = prevFormant, prevZscale })
}

func TestWatermarkDefaultPositionIsTopCenter(t *testing.T) {
	filter := watermarkFilter(options{watermark: "TEST", wmSize: 30, wmOpacity: 0.8})
	if !strings.Contains(filter, ":x=(w-tw)/2:y=h*0.10") || !strings.Contains(filter, "boxborderw=3:") {
		t.Fatalf("default watermark must be centered with tight background, got %s", filter)
	}
	filter = watermarkFilter(options{watermarkX: "br"})
	if !strings.Contains(filter, ":x=w-tw-24:y=h-th-24") {
		t.Fatalf("explicit bottom-right must remain available, got %s", filter)
	}
	filter = watermarkFilter(options{watermarkX: "tr"})
	if !strings.Contains(filter, ":x=w-tw-24:y=h*0.10") {
		t.Fatalf("explicit top-right must remain available, got %s", filter)
	}
}

func TestWatermarkTwoLineLayout(t *testing.T) {
	filter := watermarkFilter(options{watermark: "Watch full dramas free | yourdomain.com"})
	if !strings.Contains(filter, "text='Watch full dramas free\nyourdomain.com'") ||
		!strings.Contains(filter, "text_align=T+C:line_spacing=4") {
		t.Fatalf("domain must be centered on a second line, got %s", filter)
	}
}

func TestWatermarkReplacementAndFailedEncode(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	font := `C:/Windows/Fonts/arialbd.ttf`
	if _, err := os.Stat(font); err != nil {
		t.Skip("Windows watermark font not installed")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "sample.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"color=c=black:s=360x640:r=10:d=1", "-c:v", "libx264", "-preset", "ultrafast", source)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, output)
	}
	out := filepath.Join(dir, "out")
	opts := options{mode: "encode", crf: 23, preset: "ultrafast", codec: "h264", audio: "copy",
		watermark: "FIRST | example.com", watermarkX: "tc", wmSize: 30, wmOpacity: 0.8, wmFont: font, overwrite: true}
	if err := run(source, out, opts); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "sample.mp4")
	first, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture is black. Bright pixels prove actual burned-in text, not tags.
	frame, err := exec.Command("ffmpeg", "-v", "error", "-i", final, "-frames:v", "1",
		"-vf", "crop=320:100:20:60,format=gray", "-f", "rawvideo", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	bright := 0
	for _, pixel := range frame {
		if pixel > 60 {
			bright++
		}
	}
	if bright < 100 {
		t.Fatalf("watermark not visible: %d bright pixels", bright)
	}
	top, err := exec.Command("ffmpeg", "-v", "error", "-i", final, "-frames:v", "1",
		"-vf", "crop=320:45:20:0,format=gray", "-f", "rawvideo", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, pixel := range top {
		if pixel > 60 {
			t.Fatal("watermark stayed at the top edge instead of 10 percent down")
		}
	}
	bottom, err := exec.Command("ffmpeg", "-v", "error", "-i", final, "-frames:v", "1",
		"-vf", "crop=320:100:20:520,format=gray", "-f", "rawvideo", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, pixel := range bottom {
		if pixel > 60 {
			t.Fatal("watermark intrudes into the bottom subtitle region")
		}
	}
	opts.watermark = "SECOND"
	if err := run(source, out, opts); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(final)
	if bytes.Equal(first, second) {
		t.Fatal("changed watermark did not regenerate existing output")
	}
	opts.preset = "invalid-preset-for-regression-test"
	if err := run(source, out, opts); err == nil {
		t.Fatal("expected encode failure")
	}
	afterFailure, _ := os.ReadFile(final)
	if !bytes.Equal(second, afterFailure) {
		t.Fatal("failed encode replaced the previous final output")
	}
	leftovers, _ := filepath.Glob(filepath.Join(out, ".transcode-*.mp4"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files leaked: %v", leftovers)
	}
	opts.preset = "ultrafast"
	if err := run(source, dir, opts); err == nil {
		t.Fatal("expected input/output collision rejection")
	}
}

func TestNVENCEncodingArgs(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4"}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 21, preset: "veryfast", audio: "copy", useNV: true,
	}), " ")
	for _, want := range []string{"h264_nvenc", "-preset p3", "-tune hq", "-cq 21", "-b:v 0"} {
		if !strings.Contains(args, want) {
			t.Fatalf("nvenc args missing %q: %s", want, args)
		}
	}
	if strings.Contains(args, "libx264") || strings.Contains(args, "-crf") {
		t.Fatalf("nvenc path must not use the CPU encoder: %s", args)
	}
}

func TestCPUEncoderHonoursThreadCap(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4"}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 21, preset: "slow", audio: "copy", threads: 4,
	}), " ")
	if !strings.Contains(args, "libx264") || !strings.Contains(args, "-threads 4") {
		t.Fatalf("cpu args missing thread cap: %s", args)
	}
	if strings.Contains(args, "nvenc") {
		t.Fatalf("cpu path must not use nvenc: %s", args)
	}
}

func TestNVENCHEVCUsesHEVCCodec(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4"}, "out.mp4", options{
		mode: "encode", codec: "h265", crf: 23, preset: "medium", audio: "copy", useNV: true,
	}), " ")
	if !strings.Contains(args, "hevc_nvenc") || strings.Contains(args, "h264_nvenc") {
		t.Fatalf("h265+nvenc must use hevc_nvenc: %s", args)
	}
	if strings.Contains(args, "-profile:v high") {
		t.Fatalf("hevc must not carry the h264 profile: %s", args)
	}
}

func TestNVENCPresetMapping(t *testing.T) {
	cases := map[string]string{"veryfast": "p3", "fast": "p4", "medium": "p5", "slow": "p6", "veryslow": "p7", "unknown": "p5"}
	for in, want := range cases {
		if got := nvencPreset(in); got != want {
			t.Errorf("nvencPreset(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaxrateCapArgs(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4"}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy", useNV: true, maxrate: "3M",
	}), " ")
	if !strings.Contains(args, "-maxrate 3M") || !strings.Contains(args, "-bufsize 6M") {
		t.Fatalf("expected a doubled default buffer, got %s", args)
	}
}

func TestMaxrateUsesExplicitBuffer(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4"}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy", maxrate: "2500k", bufsize: "5000k",
	}), " ")
	if !strings.Contains(args, "-maxrate 2500k") || !strings.Contains(args, "-bufsize 5000k") {
		t.Fatalf("explicit buffer not honoured: %s", args)
	}
}

func TestBufferFor(t *testing.T) {
	cases := map[string]string{"3M": "6M", "2500k": "5000k", "1500": "3000"}
	for in, want := range cases {
		if got := bufferFor(in, ""); got != want {
			t.Errorf("bufferFor(%q) = %q, want %q", in, got, want)
		}
	}
	if got := bufferFor("3M", "8M"); got != "8M" {
		t.Errorf("explicit buffer not returned: %q", got)
	}
}

func TestSubtitlesFilterEscapesWindowsPath(t *testing.T) {
	f := subtitlesFilter(`C:\lib\a b\movie.en.srt`)
	for _, want := range []string{"subtitles=filename='C\\:/lib/a b/movie.en.srt'", "force_style='FontName=Arial"} {
		if !strings.Contains(f, want) {
			t.Fatalf("filter missing %q: %s", want, f)
		}
	}
}

func TestSubtitleSidecarPrefersEnglish(t *testing.T) {
	dir := t.TempDir()
	movie := filepath.Join(dir, "movie.mp4")
	for _, name := range []string{"movie.de.srt", "movie.en.srt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1\n00:00:00,000 --> 00:00:01,000\nx\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := subtitleSidecar(movie); filepath.Base(got) != "movie.en.srt" {
		t.Fatalf("sidecar = %q", got)
	}
	if got := subtitleSidecar(filepath.Join(dir, "other.mp4")); got != "" {
		t.Fatalf("unexpected sidecar: %q", got)
	}
}

func TestISO6392ForSubtitleTracks(t *testing.T) {
	cases := map[string]string{"en": "eng", "de": "deu", "zh": "zho", "in": "ind", "xx": "xx"}
	for in, want := range cases {
		if got := iso6392(in); got != want {
			t.Errorf("iso6392(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRetimeSRTCompressesBothEndpoints(t *testing.T) {
	in := "1\n00:00:10,000 --> 00:01:40,000\nhello\n"
	got := retimeSRT(in, 1.025)
	for _, want := range []string{"00:00:09,756 --> 00:01:37,561"} {
		if !strings.Contains(got, want) {
			t.Fatalf("retimed cues missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "00:01:40,000") {
		t.Fatalf("original timestamp survived: %s", got)
	}
}

func TestSpeedProfileFilterOrderAndAudioShape(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.025, crop: 0.03, audioShape: true,
	}), " ")
	crop := strings.Index(args, "crop=trunc(iw*0.970000/2)*2:trunc(ih*0.970000/2)*2")
	scale := strings.Index(args, "scale=1080:1922")
	setpts := strings.Index(args, "setpts=PTS/1.025000")
	if crop < 0 || scale < 0 || setpts < 0 || !(crop < scale && scale < setpts) {
		t.Fatalf("expected crop -> scale -> setpts order, got %s", args)
	}
	if !strings.Contains(args, "-fps_mode passthrough") {
		t.Fatalf("retimed export must pass timestamps through: %s", args)
	}
	if !strings.Contains(args, "-af atempo=1.025000,highpass=f=60,acompressor=threshold=-18dB:ratio=2.5,apad") {
		t.Fatalf("audio shaping missing or wrong order: %s", args)
	}
	if !strings.Contains(args, "-c:a aac") || strings.Contains(args, "-c:a copy") {
		t.Fatalf("retimed audio cannot stream-copy: %s", args)
	}
	if !strings.Contains(args, "-map_chapters -1") {
		t.Fatalf("source chapters must be deferred to the retimed pass: %s", args)
	}
}

func TestCutRangesChunkedIntoBoundedSelectExpressions(t *testing.T) {
	ranges := make([]cutRange, 300)
	for i := range ranges {
		ranges[i] = cutRange{start: 50 + i*300, end: 58 + i*300}
	}
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1920, fps: 25, duration: 4000}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.05, drop: 0.02, cutRanges: ranges,
	}), " ")

	count := strings.Count(args, "select='not(")
	if count < 2 {
		t.Fatalf("expected the cut list to be split across several select stages, got %d: %s", count, args)
	}
	// ffmpeg's expression parser rejects the whole string once it grows to a few
	// hundred clauses; keep every stage comfortably below that.
	for _, stage := range strings.Split(args, "select='not(")[1:] {
		expr := stage[:strings.Index(stage, ")")]
		if len(expr) > 1600 {
			t.Fatalf("select expression too long (%d chars): %s", len(expr), stage[:120])
		}
	}
	if !strings.Contains(args, "between(t\\,") {
		t.Fatalf("cut ranges must be timestamp-based so chained selects stay aligned: %s", args[:200])
	}
	if !strings.Contains(args, "eq(mod(n\\,") {
		t.Fatalf("the evenly dropped frame must stay frame-number based: %s", args[:200])
	}
}

func TestPitchFramerateAndAspectProfile(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.025, crop: 0.03, pitch: 0.006, fps: "24000/1001", scaleJitter: 0.002, audioShape: true,
	}), " ")
	for _, want := range []string{
		"crop=trunc(iw*0.970000/2)*2",
		"scale=1078:1926",
		"setpts=PTS/1.025000",
		"fps=24000/1001",
		"asetrate=44365",
		"aresample=44100",
		"atempo=1.018887",
		"highpass=f=60",
		"-fps_mode passthrough",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("profile args missing %q: %s", want, args)
		}
	}
	crop, scale := strings.Index(args, "crop="), strings.Index(args, "scale=1078")
	setpts, fps := strings.Index(args, "setpts="), strings.Index(args, "fps=24000")
	if !(crop < scale && scale < setpts && setpts < fps) {
		t.Fatalf("filter order is wrong: %s", args)
	}
}

func TestAggressiveProfileMirrorsGradesAndResamples(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.05, crop: 0.06, pitch: 0.02, scaleJitter: 0.005, mirror: true, color: true, grain: true,
		audioRate: 48000, audioShape: true,
	}), " ")
	for _, want := range []string{
		"hflip",
		"eq=contrast=1.03:saturation=1.06:gamma=1.01",
		"noise=alls=2:allf=t",
		"asetrate=44982",
		"aresample=48000",
		"atempo=1.029412",
		"-ar 48000",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("aggressive args missing %q: %s", want, args)
		}
	}
	crop, scale, flip := strings.Index(args, "crop="), strings.Index(args, "scale="), strings.Index(args, "hflip")
	grade, grain, setpts := strings.Index(args, "eq="), strings.Index(args, "noise="), strings.Index(args, "setpts=")
	if !(crop < scale && scale < flip && flip < grade && grade < grain && grain < setpts) {
		t.Fatalf("aggressive filter order is wrong: %s", args)
	}
}

func TestParanoidTiltAndStrongBed(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.15, crop: 0.13, pitch: 0.06, mirror: true, color: true, colorStrong: true, grain: true,
		border: 0.05, audioRoom: true, roomStrong: true, space: true, rotate: 0.8, audioRate: 32000, audioShape: true,
		watermark: "site.test", wmSize: 30, wmOpacity: 0.5,
	}), " ")
	for _, want := range []string{
		"rotate=0.80000*PI/180",
		"extrastereo=m=1.35",
		"amplitude=0.024",
		"chorus=",
		"aecho=",
		"eq=contrast=1.07:saturation=1.13:gamma=1.03",
		"noise=alls=3",
		"pad=1080:1922",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("paranoid args missing %q: %s", want, args)
		}
	}
	watermark, pad := strings.Index(args, "drawtext="), strings.Index(args, "pad=")
	if pad < 0 || watermark < 0 || pad < watermark {
		t.Fatalf("pad must run after the watermark: %s", args)
	}
}

func TestDropAndMusicArgs(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.05, drop: 0.02, pitch: 0.03, music: "bed.m4a", musicDB: -26, audioShape: true,
	}), " ")
	for _, want := range []string{
		`select='not(eq(mod(n\,50)\,0))'`,
		"setpts=N/(FRAME_RATE*1.050000)/TB",
		"atempo=1.040222",
		"-stream_loop -1 -i bed.m4a",
		"sidechaincompress=",
		"volume=-26.0dB",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("drop/music args missing %q: %s", want, args)
		}
	}
}

func TestCutTrimAndDropCombine(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 320, height: 240, fps: 25, duration: 10}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.05, drop: 0.02, cutRanges: []cutRange{{50, 54}}, audioShape: true,
	}), " ")
	for _, want := range []string{`between(t\,2.000000\,2.180000)`, `eq(mod(n\,50)\,0)`, "setpts=N/(FRAME_RATE*"} {
		if !strings.Contains(args, want) {
			t.Fatalf("cut/drop args missing %q: %s", want, args)
		}
	}
}

func TestDriftBlendAudioShapeAndEncoderStructure(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922, fps: 25, duration: 60, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.06, crop: 0.07, pitch: 0.03, scaleJitter: 0.006, color: true, grain: true,
		gradeDrift: 0.02, hueDrift: 3, cropDrift: 2, driftPhase: 12.5, blend: 0.15,
		phaser: 0.35, compand: true, loudnorm: "I=-16:TP=-1.5:LRA=11",
		gop: 48, bframes: 3, audioShape: true,
	}), " ")
	for _, want := range []string{
		"crop=trunc(iw*0.930000/2)*2:trunc(ih*0.930000/2)*2:x='(iw-ow)/2+2*sin(",
		"y='(ih-oh)/2+2*cos(",
		"eq=contrast='1.030+0.0200*sin(2*PI*(t+12.500)/31.0)'",
		"saturation='1.060+0.0160*sin(2*PI*(t+12.500)/17.0)'",
		"gamma='1.010+0.0080*sin(2*PI*(t+12.500)/47.0)'",
		"hue=h='3.000*sin(2*PI*(t+12.500)/29)'",
		"noise=alls=2:allf=t+u",
		"tmix=frames=2:weights='0.850 0.150'",
		"aphaser=type=sinusoidal",
		"compand=attacks=0.02",
		"loudnorm=I=-16:TP=-1.5:LRA=11",
		"-g 48",
		"-bf 3",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("drift profile missing %q: %s", want, args)
		}
	}
	crop, grade, hue := strings.Index(args, "crop="), strings.Index(args, "eq="), strings.Index(args, "hue=")
	grain, tmix, setpts := strings.Index(args, "noise="), strings.Index(args, "tmix="), strings.Index(args, "setpts=")
	if !(crop < grade && grade < hue && hue < grain && grain < tmix && tmix < setpts) {
		t.Fatalf("drift filter order is wrong: %s", args)
	}
	if !strings.Contains(args, "atempo=1.029126") {
		t.Fatalf("pitch compensation drifted: %s", args)
	}
}

func TestSegmentsProduceOnePassPiecewiseAndConcat(t *testing.T) {
	// The graph only grows a concat/pitch section when ffmpeg has rubberband.
	// Pin the capability so this asserts the graph, not the host's ffmpeg build.
	pinCapabilities(t, true, true)
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1920, fps: 25, duration: 120, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.06, crop: 0.07, pitch: 0.03, formant: true, color: true,
		gradeDrift: 0.02, hueDrift: 2, cropDrift: 2, segments: 6, segmentSeed: 99, audioShape: true,
	}), " ")
	for _, want := range []string{
		"gte(t,0.000)*lt(t,20.000)",
		"gte(t,20.000)*lt(t,40.000)",
		"crop=trunc(iw*0.930000/2)*2:trunc(ih*0.930000/2)*2:x='(iw-ow)/2+gte(t,",
		"hue=h='0.000+gte(t,",
		"atrim=0.000:20.000,asetpts=N/SR/TB,rubberband=pitch=",
		"concat=n=6:v=0:a=1[segbase]",
		"-filter_complex",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("segmented profile missing %q: %s", want, args)
		}
	}
	if strings.Contains(args, "-af ") {
		t.Fatalf("segmented audio must use the graph, not -af: %s", args)
	}
	if n := strings.Count(args, "gte(t,"); n < 6 {
		t.Fatalf("expected at least one gte term per segment, got %d: %s", n, args)
	}
	if !strings.Contains(args, "atempo=1.060000") {
		t.Fatalf("segmented audio must still apply the global tempo: %s", args)
	}
}

func TestTonemapChainRunsBeforeGeometry(t *testing.T) {
	pinCapabilities(t, true, true)
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1920, fps: 25, duration: 60}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1, crop: 0.05, tonemap: "hable",
	}), " ")
	if !strings.Contains(args, "tonemap=tonemap=hable:desat=0") {
		t.Fatalf("tonemap chain missing: %s", args)
	}
	tone, crop := strings.Index(args, "zscale=t=linear"), strings.Index(args, "crop=")
	if tone < 0 || crop < 0 || tone > crop {
		t.Fatalf("tonemap must run before the crop: %s", args)
	}
}

func TestTonemapOffAddsNothing(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1920, fps: 25, duration: 60}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		tonemap: "off",
	}), " ")
	if strings.Contains(args, "zscale") {
		t.Fatalf("off must not add a tonemap: %s", args)
	}
}

func TestFormantPitchPrefersRubberband(t *testing.T) {
	pinCapabilities(t, true, false)
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922, fps: 25, duration: 60, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.06, pitch: 0.03, formant: true, audioShape: true,
	}), " ")
	if !strings.Contains(args, "rubberband=pitch=1.030000") {
		t.Fatalf("formant path must use rubberband: %s", args)
	}
	if strings.Contains(args, "asetrate=") {
		t.Fatalf("formant path must not fall back to asetrate: %s", args)
	}
	if !strings.Contains(args, "atempo=1.060000") {
		t.Fatalf("formant path must still retime by the tempo: %s", args)
	}
}

func TestFormantPitchFallsBackWithoutRubberband(t *testing.T) {
	pinCapabilities(t, false, false)
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922, fps: 25, duration: 60, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.06, pitch: 0.03, formant: true, audioShape: true,
	}), " ")
	if !strings.Contains(args, "asetrate=") {
		t.Fatalf("without rubberband the asetrate path must run: %s", args)
	}
	if strings.Contains(args, "rubberband=") {
		t.Fatalf("the fallback must not reference rubberband: %s", args)
	}
}

func TestStaticGradeStaysByteIdentical(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		color: true,
	}), " ")
	if !strings.Contains(args, "eq=contrast=1.03:saturation=1.06:gamma=1.01") {
		t.Fatalf("static grade changed: %s", args)
	}
	if strings.Contains(args, "tmix=") || strings.Contains(args, "hue=") {
		t.Fatalf("static grade must not gain drift filters: %s", args)
	}
}

func TestBorderFollowsHeightCeiling(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		crop: 0.1, border: 0.03, maxHeight: 720,
	}), " ")
	for _, want := range []string{"scale=380:676", "pad=404:720"} {
		if !strings.Contains(args, want) {
			t.Fatalf("height ceiling missing %q: %s", want, args)
		}
	}
}

func TestTargetWidthDerivesEvenHeight(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1922}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		crop: 0.08, border: 0.03, targetWidth: 1024,
	}), " ")
	if !strings.Contains(args, "pad=1024:1822") {
		t.Fatalf("target width not applied: %s", args)
	}
	if strings.Contains(args, "scale=1080") {
		t.Fatalf("scale should land on the target width: %s", args)
	}
}

func TestChapterMapDividesTimes(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i",
		"color=c=black:s=160x90:r=10:d=4", "-c:v", "libx264", "-preset", "ultrafast", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture video: %v: %s", err, output)
	}
	meta := filepath.Join(dir, "chapters.ffmeta")
	if err := os.WriteFile(meta, []byte(";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=2000\ntitle=Episode 1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=2000\nEND=4000\ntitle=Episode 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withChapters := filepath.Join(dir, "with-chapters.mp4")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", source, "-i", meta,
		"-map", "0", "-map_metadata", "1", "-map_chapters", "1", "-c", "copy", withChapters).CombinedOutput(); err != nil {
		t.Fatalf("fixture chapters: %v: %s", err, output)
	}
	mapped, err := chapterMapFile(withChapters, dir, 1.025)
	if err != nil {
		t.Fatal(err)
	}
	if mapped == "" {
		t.Fatal("no chapter map written")
	}
	defer os.Remove(mapped)
	body, err := os.ReadFile(mapped)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "START=0\nEND=1951") || !strings.Contains(string(body), "START=1951\nEND=3902") {
		t.Fatalf("chapter times not divided by speed: %s", body)
	}
	if !strings.Contains(string(body), "title=Episode 2") {
		t.Fatalf("chapter title lost: %s", body)
	}
}

func TestRunRetimesVideoAndPublishesRetimedSRT(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "sample.mp4")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:s=320x240:r=10:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.en.srt"), []byte("1\n00:00:00,500 --> 00:00:01,500\ntext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	err := run(source, out, options{
		mode: "encode", crf: 28, preset: "ultrafast", codec: "h264", audio: "copy",
		speed: 1.05, crop: 0.02, pitch: 0.008, audioShape: true, subtitles: "auto", burnSubtitles: true, subtitleMux: "off", overwrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "sample.mp4")
	probeOut, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,width,height,duration,start_time", "-of", "json", final).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			Duration  string `json:"duration"`
			StartTime string `json:"start_time"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probeOut, &info); err != nil {
		t.Fatal(err)
	}
	duration, _ := strconv.ParseFloat(info.Format.Duration, 64)
	if duration < 1.75 || duration > 2.05 {
		t.Fatalf("retimed duration = %.2f, want about 1.9", duration)
	}
	var videoDuration, audioDuration float64
	for _, s := range info.Streams {
		switch s.CodecType {
		case "video":
			videoDuration, _ = strconv.ParseFloat(s.Duration, 64)
			if s.Width != 320 || s.Height != 240 {
				t.Fatalf("crop was not scaled back: %dx%d", s.Width, s.Height)
			}
		case "audio":
			audioDuration, _ = strconv.ParseFloat(s.Duration, 64)
		}
	}
	// Pitch compensation must not move the audio clock: both streams have to
	// shrink by the same speed factor, or speech drifts away from the frames.
	if videoDuration == 0 || audioDuration == 0 {
		t.Fatalf("missing stream durations: video %.3f audio %.3f", videoDuration, audioDuration)
	}
	if drift := math.Abs(videoDuration - audioDuration); drift > 0.12 {
		t.Fatalf("audio/video drift %.3fs (video %.3f, audio %.3f)", drift, videoDuration, audioDuration)
	}
	if math.Abs(videoDuration-1.905) > 0.15 {
		t.Fatalf("video duration %.3f, want about 1.905", videoDuration)
	}
	for _, s := range info.Streams {
		if s.StartTime != "" && s.StartTime != "0.000000" && s.StartTime != "0.000" {
			t.Fatalf("%s stream starts at %s instead of zero", s.CodecType, s.StartTime)
		}
	}
	sidecar, err := os.ReadFile(filepath.Join(out, "sample.en.srt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sidecar), "00:00:00,476 --> 00:00:01,429") {
		t.Fatalf("published sidecar not retimed: %s", sidecar)
	}
}

func TestMaximumProfileKeepsSyncWithBorderAndRoom(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "sample.mp4")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.en.srt"), []byte("1\n00:00:00,500 --> 00:00:01,500\ntext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	err := run(source, out, options{
		mode: "encode", crf: 28, preset: "ultrafast", codec: "h264", audio: "copy",
		speed: 1.08, crop: 0.08, pitch: 0.03,
		mirror: true, color: true, grain: true, border: 0.025, audioRoom: true,
		audioRate: 48000, audioShape: true, subtitles: "auto", burnSubtitles: true, subtitleMux: "off", overwrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "sample.mp4")
	probeOut, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,width,height,duration", "-of", "json", final).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			Duration  string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probeOut, &info); err != nil {
		t.Fatal(err)
	}
	duration, _ := strconv.ParseFloat(info.Format.Duration, 64)
	if duration < 1.6 || duration > 2.0 {
		t.Fatalf("duration = %.2f, want about 1.85", duration)
	}
	var videoDuration, audioDuration float64
	for _, s := range info.Streams {
		switch s.CodecType {
		case "video":
			videoDuration, _ = strconv.ParseFloat(s.Duration, 64)
			if s.Width != 320 || s.Height != 240 {
				t.Fatalf("canvas = %dx%d, want 320x240", s.Width, s.Height)
			}
		case "audio":
			audioDuration, _ = strconv.ParseFloat(s.Duration, 64)
		}
	}
	if drift := math.Abs(videoDuration - audioDuration); drift > 0.12 {
		t.Fatalf("audio/video drift %.3fs", drift)
	}
	// The outer 6 px must be the dark border, while the centre still has picture.
	borderPixel, err := exec.Command("ffmpeg", "-v", "error", "-i", final, "-frames:v", "1",
		"-vf", "crop=4:4:1:1,format=gray", "-f", "rawvideo", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	centerPixel, err := exec.Command("ffmpeg", "-v", "error", "-i", final, "-frames:v", "1",
		"-vf", "crop=4:4:158:118,format=gray", "-f", "rawvideo", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, pixel := range borderPixel {
		if pixel > 30 {
			t.Fatalf("outer pixels are not the dark border: %v", borderPixel)
		}
	}
	if bytes.Equal(borderPixel, centerPixel) {
		t.Fatal("border and picture are identical; pad did not run")
	}
}

func TestDropAndMusicKeepSync(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "sample.mp4")
	music := filepath.Join(dir, "bed.wav")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi",
		"-i", "sine=frequency=220:duration=1", "-c:a", "pcm_s16le", music).CombinedOutput(); err != nil {
		t.Fatalf("music: %v: %s", err, output)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.en.srt"), []byte("1\n00:00:00,500 --> 00:00:01,500\ntext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	err := run(source, out, options{
		mode: "encode", crf: 28, preset: "ultrafast", codec: "h264", audio: "copy",
		speed: 1.05, drop: 0.02, pitch: 0.03, music: music, musicDB: -26,
		audioShape: true, subtitles: "auto", burnSubtitles: true, subtitleMux: "off", overwrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "sample.mp4")
	probeOut, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,duration", "-of", "json", final).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Duration  string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probeOut, &info); err != nil {
		t.Fatal(err)
	}
	duration, _ := strconv.ParseFloat(info.Format.Duration, 64)
	if duration < 1.7 || duration > 2.0 {
		t.Fatalf("duration %.2f, want about 1.87", duration)
	}
	var vd, ad float64
	for _, s := range info.Streams {
		if s.CodecType == "video" {
			vd, _ = strconv.ParseFloat(s.Duration, 64)
		}
		if s.CodecType == "audio" {
			ad, _ = strconv.ParseFloat(s.Duration, 64)
		}
	}
	if drift := math.Abs(vd - ad); drift > 0.12 {
		t.Fatalf("audio/video drift %.3fs", drift)
	}
	sidecar, err := os.ReadFile(filepath.Join(out, "sample.en.srt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sidecar), "00:00:00,467 --> 00:00:01,400") {
		t.Fatalf("cue not retimed for drop: %s", sidecar)
	}
}

func TestCutTrimDetectsCutsAndKeepsSync(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	var parts []string
	for i, color := range []string{"red", "green", "blue"} {
		part := filepath.Join(dir, fmt.Sprintf("p%d.mp4", i))
		if output, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi",
			"-i", "color=c="+color+":s=320x240:r=25:d=1", "-f", "lavfi", "-i", "sine=frequency=440:duration=1",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", part).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v: %s", err, output)
		}
		parts = append(parts, part)
	}
	list := filepath.Join(dir, "list.txt")
	var lines []string
	for _, p := range parts {
		lines = append(lines, "file '"+strings.ReplaceAll(p, "'", `'\''`)+"'")
	}
	if err := os.WriteFile(list, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "sample.mp4")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "concat", "-safe", "0", "-i", list, "-c", "copy", source).CombinedOutput(); err != nil {
		t.Fatalf("concat: %v: %s", err, output)
	}
	cuts, err := detectCuts(source, 25, 0.1, 0.2, 0.15, 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(cuts) < 1 {
		t.Fatalf("detected %d cuts, want at least 1", len(cuts))
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.en.srt"), []byte("1\n00:00:00,500 --> 00:00:01,500\ntext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	err = run(source, out, options{
		mode: "encode", crf: 28, preset: "ultrafast", codec: "h264", audio: "copy",
		speed: 1.05, cutTrim: 0.2, cutLead: 0.1, cutThreshold: 0.15, audioShape: true, subtitles: "auto", burnSubtitles: true, subtitleMux: "off", overwrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "sample.mp4")
	probeOut, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,duration", "-of", "json", final).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Duration  string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probeOut, &info); err != nil {
		t.Fatal(err)
	}
	duration, _ := strconv.ParseFloat(info.Format.Duration, 64)
	if duration < 2.3 || duration > 2.9 {
		t.Fatalf("duration %.2f, want about 2.5 minus cuts", duration)
	}
	var vd, ad float64
	for _, s := range info.Streams {
		if s.CodecType == "video" {
			vd, _ = strconv.ParseFloat(s.Duration, 64)
		}
		if s.CodecType == "audio" {
			ad, _ = strconv.ParseFloat(s.Duration, 64)
		}
	}
	if drift := math.Abs(vd - ad); drift > 0.15 {
		t.Fatalf("audio/video drift %.3fs", drift)
	}
	sidecar, err := os.ReadFile(filepath.Join(out, "sample.en.srt"))
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, r := range cuts {
		removed += r.end - r.start + 1
	}
	rate := 1.05 / (1 - float64(removed)/75)
	if !strings.Contains(string(sidecar), formatSRTTime(0.5/rate)) {
		t.Fatalf("cue not retimed for cuts: %s", sidecar)
	}
}

func TestMuxedSubtitleCount(t *testing.T) {
	dir := t.TempDir()
	movie := filepath.Join(dir, "movie.mp4")
	for _, name := range []string{"movie.en.srt", "movie.de.srt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1\n00:00:00,000 --> 00:00:01,000\nx\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := muxedSubtitleCount(movie, options{mode: "encode", subtitles: "auto", burnSubtitles: true, subtitleMux: "auto"}); got != 1 {
		t.Fatalf("expected one muxed track (en is burned), got %d", got)
	}
	if got := muxedSubtitleCount(movie, options{mode: "encode", subtitles: "auto", subtitleMux: "off"}); got != 0 {
		t.Fatalf("mux off should add no tracks, got %d", got)
	}
}

// A source that already shows burned-in captions keeps every sidecar muxable
// and nothing is drawn into the frames.
func TestMuxedSubtitleCountWithoutBurn(t *testing.T) {
	dir := t.TempDir()
	movie := filepath.Join(dir, "movie.mp4")
	for _, name := range []string{"movie.en.srt", "movie.de.srt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1\n00:00:00,000 --> 00:00:01,000\nx\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	opts := options{mode: "encode", subtitles: "auto", burnSubtitles: false, subtitleMux: "auto"}
	if got := muxedSubtitleCount(movie, opts); got != 2 {
		t.Fatalf("expected both sidecars muxed when nothing is burned, got %d", got)
	}
	args := strings.Join(transcodeArgs(media{path: movie}, filepath.Join(dir, "out.mp4"), opts), " ")
	if strings.Contains(args, "subtitles=filename=") {
		t.Fatal("nothing may be burned when the source already carries subtitles")
	}
	if !strings.Contains(args, "-map 1:0") || !strings.Contains(args, "-map 2:0") {
		t.Fatalf("both sidecars should be mapped as soft tracks: %s", args)
	}
}

func TestSegmentedPitchKeepsSync(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	if !formantAvailable() {
		t.Skip("rubberband not available")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "sample.mp4")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	out := filepath.Join(dir, "out")
	err := run(source, out, options{
		mode: "encode", crf: 30, preset: "ultrafast", codec: "h264", audio: "copy",
		speed: 1.05, drop: 0.02, pitch: 0.03, formant: true, segments: 3, segmentSeed: 7,
		gradeDrift: 0.02, hueDrift: 2, crop: 0.05, cropDrift: 2, color: true, audioShape: true,
		subtitles: "off", subtitleMux: "off", overwrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "sample.mp4")
	body, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "stream=codec_type,duration", "-of", "json", final).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Duration  string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatal(err)
	}
	var vd, ad float64
	for _, s := range info.Streams {
		if s.CodecType == "video" {
			vd, _ = strconv.ParseFloat(s.Duration, 64)
		}
		if s.CodecType == "audio" {
			ad, _ = strconv.ParseFloat(s.Duration, 64)
		}
	}
	if vd <= 0 || ad <= 0 {
		t.Fatalf("missing stream durations: %+v", info.Streams)
	}
	if drift := math.Abs(vd - ad); drift > 0.12 {
		t.Fatalf("segmented audio/video drift %.3fs (video %.3f audio %.3f)", drift, vd, ad)
	}
}

func TestRandomDropAndNoiseColour(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1920, fps: 25, duration: 60, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		speed: 1.05, drop: 0.03, dropRandom: true, audioRoom: true, roomStrong: true,
		noiseColor: "brown", audioShape: true,
	}), " ")
	if !strings.Contains(args, "lt(random(0),0.030000)") {
		t.Fatalf("random drop missing: %s", args)
	}
	if strings.Contains(args, "eq(mod(n") {
		t.Fatalf("random drop must not use a fixed stride: %s", args)
	}
	if !strings.Contains(args, "anoisesrc=color=brown") {
		t.Fatalf("noise colour not applied: %s", args)
	}
}

func TestCutAlignedBoundsSnapToCuts(t *testing.T) {
	// 60s in six spans, targets at 10/20/.../50. Cuts at 9.6s and 20s.
	bounds := snapBounds(60, 6, []cutRange{{start: 240, end: 241}, {start: 500, end: 501}}, 25)
	if len(bounds) != 7 {
		t.Fatalf("expected 7 boundaries, got %v", bounds)
	}
	if math.Abs(bounds[1]-9.6) > 0.01 {
		t.Fatalf("first boundary should snap to the 9.6s cut, got %v", bounds)
	}
	if math.Abs(bounds[2]-20) > 0.01 {
		t.Fatalf("second boundary should snap to the 20s cut, got %v", bounds)
	}
	if bounds[6] != 60 {
		t.Fatalf("last boundary must be the duration, got %v", bounds)
	}
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1920, fps: 25, duration: 60, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		segments: 6, segmentBounds: bounds, color: true, gradeDrift: 0.02, hueDrift: 2,
		crop: 0.05, cropDrift: 1, audioShape: true,
	}), " ")
	if !strings.Contains(args, "gte(t,0.000)*lt(t,9.600)") {
		t.Fatalf("cut-aligned span not used: %s", args)
	}
}

func TestHardwareEncoderArgs(t *testing.T) {
	cases := map[string]string{"qsv": "h264_qsv", "amf": "h264_amf", "videotoolbox": "h264_videotoolbox"}
	for name, codec := range cases {
		args := strings.Join(encoderVideoArgs(options{encoder: name, codec: "h264", crf: 23, preset: "slow"}), " ")
		if !strings.Contains(args, "-c:v "+codec) {
			t.Fatalf("%s args missing %s: %s", name, codec, args)
		}
	}
	hevc := strings.Join(encoderVideoArgs(options{encoder: "qsv", codec: "h265", crf: 23, preset: "slow"}), " ")
	if !strings.Contains(hevc, "hevc_qsv") {
		t.Fatalf("qsv h265 must use hevc_qsv: %s", hevc)
	}
}

func TestMultipleAudioTracksAreCopied(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "dual.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", source)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	if n := audioTrackCount(source); n != 2 {
		t.Fatalf("fixture should have two audio tracks, got %d", n)
	}
	out := filepath.Join(dir, "out")
	if err := run(source, out, options{
		mode: "encode", crf: 30, preset: "ultrafast", codec: "h264", audio: "copy",
		speed: 1.05, audioShape: true, subtitles: "off", subtitleMux: "off", overwrite: true,
	}); err != nil {
		t.Fatal(err)
	}
	body, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a",
		"-show_entries", "stream=index", "-of", "csv=p=0", filepath.Join(out, "dual.mp4")).Output()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(strings.Fields(string(body))); n != 2 {
		t.Fatalf("output should keep both audio tracks, got %d: %q", n, body)
	}
}

func TestZoomAndWidePan(t *testing.T) {
	args := strings.Join(transcodeArgs(media{path: "in.mp4", width: 1080, height: 1920, fps: 25, duration: 60, audioRate: 44100}, "out.mp4", options{
		mode: "encode", codec: "h264", crf: 23, preset: "slow", audio: "copy",
		zoom: 0.04, zoomPeriod: 45, crop: 0.18, cropDrift: 60, segments: 24, segmentSeed: 7,
		color: true, gradeDrift: 0.05, hueDrift: 5, audioShape: true,
	}), " ")
	for _, want := range []string{
		"zoompan=z='1+0.0400*sin(2*PI*on/1125)'",
		"s=1080x1920",
		"crop=trunc(iw*0.820000/2)*2:trunc(ih*0.820000/2)*2:x='(iw-ow)/2+gte(t,",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("zoom/pan args missing %q: %s", want, args)
		}
	}
	zoom, crop := strings.Index(args, "zoompan="), strings.Index(args, "crop=")
	if zoom < 0 || crop < 0 || zoom > crop {
		t.Fatalf("zoom must run before the crop: %s", args)
	}
}

func TestChapterRangesRemoveBoundaryFrames(t *testing.T) {
	marks := []chapterMark{{start: 0, end: 2}, {start: 3, end: 5}}
	ranges, total := chapterRanges(marks, 25, 0.12, 0.12)
	if len(ranges) != 4 || total != 12 {
		t.Fatalf("expected 4 ranges / 12 frames, got %d / %d: %v", len(ranges), total, ranges)
	}
	if ranges[0].start != 0 || ranges[0].end != 2 {
		t.Fatalf("first chapter start not trimmed: %v", ranges[0])
	}
	if ranges[3].start != 122 || ranges[3].end != 124 {
		t.Fatalf("last chapter end not trimmed: %v", ranges[3])
	}
}

func TestChapterRangesMergeAdjacentBoundaries(t *testing.T) {
	// Two chapters meet at 1s: the end of the first and the start of the second
	// are adjacent, so the merged set is smaller than 2*n per boundary pair.
	marks := []chapterMark{{start: 0, end: 1}, {start: 1, end: 3}}
	ranges, total := chapterRanges(marks, 25, 0.12, 0.12)
	if total >= 18 {
		t.Fatalf("adjacent boundaries should merge, total %d: %v", total, ranges)
	}
	for i := 1; i < len(ranges); i++ {
		if ranges[i].start <= ranges[i-1].end {
			t.Fatalf("ranges overlap: %v", ranges)
		}
	}
}
