// Command concat joins a series' downloaded episodes into one MP4.
//
// The episodes are concatenated with the stream-copy demuxer when their video
// dimensions match. Isolated dimension variants are re-encoded to the modal
// episode size, and episodes whose audio signature (codec, profile, sample
// rate or channel count) differs from the modal one are re-encoded to a plain
// AAC-LC stream at that rate. Without that pass a single HE-AAC episode breaks
// decoding when the concat demuxer switches bitstream configuration mid-stream.
//
//	concat -in "C:\library\Show [123]" -out "C:\library\Show - full.mp4"
//	concat -in ... -out ... -chapters
//
// Files are ordered by episode number parsed from the name (S01E001...), falling
// back to lexical order.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var episodeRe = regexp.MustCompile(`(?i)(?:s\d+)?e(\d+)`)

type clip struct {
	path       string
	concatPath string
	name       string
	duration   float64
	height     int
	width      int
	vcodec     string
	acodec     string
	aprofile   string
	arate      int
	achannels  int
	timescale  int
}

func main() {
	in := flag.String("in", "", "directory holding the episode files")
	out := flag.String("out", "", "output MP4 path")
	chapters := flag.Bool("chapters", false, "add one chapter per episode")
	flag.Parse()

	if *in == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: concat -in <series dir> -out <file.mp4> [-chapters]")
		os.Exit(2)
	}
	if err := run(*in, *out, *chapters); err != nil {
		fmt.Fprintln(os.Stderr, "concat:", err)
		os.Exit(1)
	}
}

func run(in, out string, chapters bool) error {
	clips, err := collect(in)
	if err != nil {
		return err
	}
	if len(clips) < 2 {
		return fmt.Errorf("need at least two episodes, found %d", len(clips))
	}
	dir := filepath.Dir(out)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for i := range clips {
		if clips[i].width < 1 || clips[i].height < 1 || clips[i].vcodec == "" {
			return fmt.Errorf("could not read video stream parameters for %s", clips[i].name)
		}
		if clips[i].concatPath == "" {
			clips[i].concatPath = clips[i].path
		}
	}
	for _, c := range clips[1:] {
		if c.vcodec != clips[0].vcodec || c.acodec != clips[0].acodec {
			return fmt.Errorf("mixed codecs: %s is %s/%s, %s is %s/%s",
				clips[0].name, clips[0].vcodec, clips[0].acodec,
				c.name, c.vcodec, c.acodec)
		}
	}
	withAudio := 0
	for _, c := range clips {
		if c.acodec != "" {
			withAudio++
		}
	}
	if withAudio != 0 && withAudio != len(clips) {
		return fmt.Errorf("mixed audio presence: %d of %d episodes carry an audio stream", withAudio, len(clips))
	}

	targetW, targetH := modalDimensions(clips)
	targetRate, targetChannels := modalAudio(clips)
	targetTimescale := modalTimescale(clips)
	var normalizedDir string
	defer func() {
		if normalizedDir != "" {
			_ = os.RemoveAll(normalizedDir)
		}
	}()
	for i := range clips {
		needVideo := clips[i].width != targetW || clips[i].height != targetH
		needAudio := needsAudioNormalization(clips[i], targetRate, targetChannels)
		needScale := clips[i].timescale != targetTimescale
		if !needVideo && !needAudio && !needScale {
			continue
		}
		if normalizedDir == "" {
			normalizedDir, err = os.MkdirTemp(filepath.Dir(out), ".concat-normalize-*")
			if err != nil {
				return fmt.Errorf("create normalization workspace: %w", err)
			}
		}
		normalized := filepath.Join(normalizedDir, fmt.Sprintf("episode-%04d.mp4", i+1))
		if err := normalizeClip(clips[i], normalized, targetW, targetH, targetRate, targetChannels, targetTimescale, needVideo, needAudio); err != nil {
			return err
		}
		clips[i].concatPath = normalized
	}

	listPath, err := writeConcatList(dir, clips)
	if err != nil {
		return err
	}
	defer os.Remove(listPath)

	args := []string{"-v", "error", "-y", "-f", "concat", "-safe", "0", "-i", listPath}
	var metaPath string
	if chapters {
		metaPath, err = writeChapters(dir, clips)
		if err == nil {
			defer os.Remove(metaPath)
			args = append(args, "-i", metaPath)
		}
	}
	if metaPath != "" {
		args = append(args, "-map_metadata", "1", "-map_chapters", "1")
	} else {
		args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	}
	// Video stays copied, but audio is rebuilt. Stream-copied AAC carries encoder
	// priming at every join, which pushes speech progressively later against the
	// frames (about 40 ms per episode). aresample restarts the clock at zero and
	// closes those gaps; -shortest drops trailing AAC padding.
	args = append(args, "-map", "0:v:0", "-map", "0:a:0?",
		"-c:v", "copy", "-c:a", "aac", "-b:a", "160k",
		"-af", "aresample=async=1:first_pts=0",
		"-movflags", "+faststart", out)

	cmd := exec.CommandContext(context.Background(), "ffmpeg", args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	st, err := os.Stat(out)
	if err != nil {
		return err
	}
	if langs, serr := mergeSubtitles(out, clips); serr != nil {
		fmt.Fprintf(os.Stderr, "concat: subtitles: %v\n", serr)
	} else if langs > 0 {
		fmt.Printf("  subtitles: %d language(s) written beside the movie\n", langs)
	}
	var total float64
	for _, c := range clips {
		total += c.duration
	}
	fmt.Printf("joined %d episodes into %s\n", len(clips), out)
	fmt.Printf("  %.1f min, %.2f GB, %dx%d %s/%s%s\n", total/60,
		float64(st.Size())/(1<<30), clips[0].width, clips[0].height,
		clips[0].vcodec, clips[0].acodec, map[bool]string{true: ", with chapters"}[chapters])
	return nil
}

func modalDimensions(clips []clip) (int, int) {
	type dimensions struct{ width, height int }
	counts := make(map[dimensions]int, len(clips))
	best := dimensions{width: clips[0].width, height: clips[0].height}
	bestCount := 0
	for _, c := range clips {
		d := dimensions{width: c.width, height: c.height}
		counts[d]++
		if counts[d] > bestCount {
			best, bestCount = d, counts[d]
		}
	}
	return best.width, best.height
}

// modalAudio picks the most common sample rate/channel pair so one odd encode
// is normalized to the rest of the series instead of the other way round.
func modalAudio(clips []clip) (int, int) {
	type shape struct{ rate, channels int }
	counts := make(map[shape]int, len(clips))
	best := shape{}
	bestCount := 0
	for _, c := range clips {
		if c.acodec == "" {
			continue
		}
		s := shape{c.arate, c.achannels}
		counts[s]++
		if counts[s] > bestCount {
			best, bestCount = s, counts[s]
		}
	}
	return best.rate, best.channels
}

// needsAudioNormalization reports whether one episode's audio would force the
// concat demuxer to switch decoder configuration mid-stream. HE-AAC beside
// AAC-LC is the common case: the LC decoder rejects the SBR frame config.
func needsAudioNormalization(c clip, rate, channels int) bool {
	if c.acodec == "" {
		return false
	}
	return c.acodec != "aac" || !strings.EqualFold(c.aprofile, "LC") || c.arate != rate || c.achannels != channels
}

// modalTimescale picks the most common video track timebase. The concat
// demuxer rescales every packet into the first file's timebase, so an episode
// re-encoded onto a different one (1/11988 beside 1/90000) desyncs the join.
func modalTimescale(clips []clip) int {
	counts := make(map[int]int, len(clips))
	best := 0
	bestCount := 0
	for _, c := range clips {
		if c.timescale <= 0 {
			continue
		}
		counts[c.timescale]++
		if counts[c.timescale] > bestCount {
			best, bestCount = c.timescale, counts[c.timescale]
		}
	}
	return best
}

// normalizeClip rewrites one episode to the series' modal video size, audio
// signature and track timebase. Pinning the timescale keeps the concat demuxer
// from rescaling a re-encoded episode into a different timeline.
func normalizeClip(c clip, out string, width, height, rate, channels, timescale int, video, audio bool) error {
	args := []string{"-v", "error", "-y", "-i", c.path, "-map", "0:v:0", "-map", "0:a:0?"}
	if video {
		filter := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2", width, height, width, height)
		args = append(args, "-vf", filter, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p")
	} else {
		args = append(args, "-c:v", "copy")
	}
	if audio {
		args = append(args, "-c:a", "aac", "-profile:a", "aac_low", "-b:a", "160k")
		if rate > 0 {
			args = append(args, "-ar", strconv.Itoa(rate))
		}
		if channels > 0 {
			args = append(args, "-ac", strconv.Itoa(channels))
		}
	} else {
		args = append(args, "-c:a", "copy")
	}
	args = append(args, "-movflags", "+faststart")
	if timescale > 0 {
		args = append(args, "-video_track_timescale", strconv.Itoa(timescale))
	}
	args = append(args, out)
	cmd := exec.Command("ffmpeg", args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("normalize %s (%dx%d %s/%s %s %d Hz %d ch) to %dx%d aac %d Hz %d ch: %v: %s",
			c.name, c.width, c.height, c.vcodec, c.acodec, c.aprofile, c.arate, c.achannels,
			width, height, rate, channels, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func collect(dir string) ([]clip, error) {
	var clips []clip
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".mp4", ".ts", ".mkv", ".m4v", ".mov":
		default:
			return nil
		}
		c := clip{path: path, name: d.Name()}
		c.duration, c.width, c.height, c.vcodec, c.acodec, c.aprofile, c.arate, c.achannels, c.timescale = probe(path)
		clips = append(clips, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Order by episode number when the names carry one, lexical otherwise.
	sort.SliceStable(clips, func(i, j int) bool {
		ni, nj := episodeNumber(clips[i].name), episodeNumber(clips[j].name)
		if ni != nj {
			return ni < nj
		}
		return clips[i].name < clips[j].name
	})
	return clips, nil
}

func episodeNumber(name string) int {
	if m := episodeRe.FindStringSubmatch(name); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n
		}
	}
	return 1 << 30
}

func writeConcatList(dir string, clips []clip) (string, error) {
	f, err := os.CreateTemp(dir, "concat-*.txt")
	if err != nil {
		return "", err
	}
	w := bufio.NewWriter(f)
	for _, c := range clips {
		// The concat demuxer treats ' as a quote character.
		path := c.concatPath
		if path == "" {
			path = c.path
		}
		p := strings.ReplaceAll(path, "'", `'\''`)
		fmt.Fprintf(w, "file '%s'\n", p)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return "", err
	}
	return f.Name(), f.Close()
}

func writeChapters(dir string, clips []clip) (string, error) {
	f, err := os.CreateTemp(dir, "chapters-*.ffmeta")
	if err != nil {
		return "", err
	}
	w := bufio.NewWriter(f)
	fmt.Fprintln(w, ";FFMETADATA1")
	start := 0.0
	for _, c := range clips {
		end := start + c.duration
		fmt.Fprintln(w, "[CHAPTER]")
		fmt.Fprintln(w, "TIMEBASE=1/1000")
		fmt.Fprintf(w, "START=%d\n", int(start*1000))
		fmt.Fprintf(w, "END=%d\n", int(end*1000))
		title := strings.TrimSuffix(c.name, filepath.Ext(c.name))
		lower := strings.ToLower(c.name)
		if strings.Contains(lower, "intro") {
			title = "Intro"
		} else if strings.Contains(lower, "outro") {
			title = "Outro"
		} else if m := episodeRe.FindStringSubmatch(c.name); m != nil {
			title = "Episode " + m[1]
		}
		fmt.Fprintf(w, "title=%s\n", title)
		start = end
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return "", err
	}
	return f.Name(), f.Close()
}

func probe(path string) (duration float64, width, height int, vcodec, acodec, aprofile string, arate, achannels, timescale int) {
	cmd := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "format=duration:stream=codec_type,codec_name,width,height,profile,sample_rate,channels,time_base",
		"-of", "json", path)
	out, err := cmd.Output()
	if err != nil {
		return
	}
	var v struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType  string `json:"codec_type"`
			CodecName  string `json:"codec_name"`
			Width      int    `json:"width"`
			Height     int    `json:"height"`
			Profile    string `json:"profile"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
			TimeBase   string `json:"time_base"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &v) != nil {
		return
	}
	duration, _ = strconv.ParseFloat(v.Format.Duration, 64)
	for _, s := range v.Streams {
		switch s.CodecType {
		case "video":
			if width == 0 {
				width, height, vcodec = s.Width, s.Height, s.CodecName
				if parts := strings.Split(s.TimeBase, "/"); len(parts) == 2 {
					timescale, _ = strconv.Atoi(parts[1])
				}
			}
		case "audio":
			if acodec == "" {
				acodec = s.CodecName
				aprofile = s.Profile
				arate, _ = strconv.Atoi(s.SampleRate)
				achannels = s.Channels
			}
		}
	}
	return
}

// sidecars maps a language code to the SRT beside one episode. The downloader
// names them "<episode base>.<lang>.srt".
func sidecars(clipPath string) map[string]string {
	dir := filepath.Dir(clipPath)
	base := strings.TrimSuffix(filepath.Base(clipPath), filepath.Ext(clipPath))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, base+".") {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(name), ".srt") {
			continue
		}
		lang := strings.TrimSuffix(strings.TrimPrefix(name, base+"."), filepath.Ext(name))
		if lang != "" {
			out[strings.ToLower(lang)] = filepath.Join(dir, name)
		}
	}
	return out
}

type cue struct {
	start, end float64
	text       string
}

func parseSRT(path string) ([]cue, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.ReplaceAll(string(body), "\r\n", "\n")
	text = strings.TrimPrefix(text, "\ufeff")
	var cues []cue
	for _, block := range strings.Split(strings.TrimSpace(text), "\n\n") {
		lines := strings.Split(block, "\n")
		timing := -1
		for i, line := range lines {
			if strings.Contains(line, "-->") {
				timing = i
				break
			}
		}
		if timing < 0 {
			continue
		}
		parts := strings.Split(lines[timing], "-->")
		if len(parts) < 2 {
			continue
		}
		start, err1 := parseSRTTime(strings.TrimSpace(parts[0]))
		endRaw := strings.TrimSpace(parts[1])
		if i := strings.IndexAny(endRaw, " \t"); i >= 0 {
			endRaw = endRaw[:i]
		}
		end, err2 := parseSRTTime(endRaw)
		content := strings.TrimSpace(strings.Join(lines[timing+1:], "\n"))
		if err1 != nil || err2 != nil || content == "" || end <= start {
			continue
		}
		cues = append(cues, cue{start: start, end: end, text: content})
	}
	return cues, nil
}

func parseSRTTime(raw string) (float64, error) {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), ",", ".")
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return 0, fmt.Errorf("bad subtitle time %q", raw)
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	s, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, fmt.Errorf("bad subtitle time %q", raw)
	}
	return float64(h*3600+m*60) + s, nil
}

func formatSRTTime(t float64) string {
	if t < 0 {
		t = 0
	}
	ms := int64(math.Round(t * 1000))
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, ms)
}

// mergeSubtitles shifts each episode's cues by the summed duration of the
// preceding episodes and writes <movie>.<lang>.srt.
func mergeSubtitles(out string, clips []clip) (int, error) {
	perClip := make([]map[string]string, len(clips))
	languages := map[string]bool{}
	for i, c := range clips {
		perClip[i] = sidecars(c.path)
		for lang := range perClip[i] {
			languages[lang] = true
		}
	}
	written := 0
	for lang := range languages {
		var b strings.Builder
		index := 1
		offset := 0.0
		for i, c := range clips {
			if path := perClip[i][lang]; path != "" {
				cues, err := parseSRT(path)
				if err == nil {
					for _, cu := range cues {
						fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", index,
							formatSRTTime(cu.start+offset), formatSRTTime(cu.end+offset), cu.text)
						index++
					}
				}
			}
			offset += c.duration
		}
		if index == 1 {
			continue
		}
		dest := strings.TrimSuffix(out, filepath.Ext(out)) + "." + lang + ".srt"
		if err := os.WriteFile(dest, []byte(b.String()), 0o644); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}
