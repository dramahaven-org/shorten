package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func makeTestEpisode(t *testing.T, path string, height int, audioArgs ...string) {
	t.Helper()
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:s=360x" + strconv.Itoa(height) + ":r=10:d=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p",
		"-c:a", "aac"}
	args = append(args, audioArgs...)
	args = append(args, "-shortest", path)
	cmd := exec.Command("ffmpeg", args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create synthetic episode: %v: %s", err, output)
	}
}

func TestRunNormalizesIsolatedResolutionVariant(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is required for the media integration test")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is required for the media integration test")
	}
	root := t.TempDir()
	in := filepath.Join(root, "episodes")
	if err := os.MkdirAll(in, 0o755); err != nil {
		t.Fatal(err)
	}
	makeTestEpisode(t, filepath.Join(in, "S01E001.mp4"), 640)
	makeTestEpisode(t, filepath.Join(in, "S01E002.mp4"), 642)
	makeTestEpisode(t, filepath.Join(in, "S01E003.mp4"), 640)

	out := filepath.Join(root, "combined.mp4")
	if err := run(in, out, true); err != nil {
		t.Fatalf("concat mixed-height episodes: %v", err)
	}
	duration, width, height, video, audio, _, _, _, _ := probe(out)
	if width != 360 || height != 640 || video != "h264" || audio != "aac" {
		t.Fatalf("output stream = %dx%d %s/%s, want 360x640 h264/aac", width, height, video, audio)
	}
	if duration < 2.8 || duration > 3.2 {
		t.Fatalf("output duration %.2f, want about 3 seconds", duration)
	}

	cmd := exec.Command("ffprobe", "-v", "error", "-show_chapters", "-of", "json", out)
	body, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		Chapters []struct{} `json:"chapters"`
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		t.Fatal(err)
	}
	if len(metadata.Chapters) != 3 {
		t.Fatalf("chapters = %d, want 3", len(metadata.Chapters))
	}
}

func TestRunNormalizesAudioSignatureVariant(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is required for the media integration test")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is required for the media integration test")
	}
	root := t.TempDir()
	in := filepath.Join(root, "episodes")
	if err := os.MkdirAll(in, 0o755); err != nil {
		t.Fatal(err)
	}
	// Two stereo 44.1 kHz episodes, one mono 48 kHz episode: the odd encode must
	// be normalized or the concat demuxer switches decoder configuration
	// mid-stream, which aborts the join.
	makeTestEpisode(t, filepath.Join(in, "S01E001.mp4"), 640, "-ac", "2", "-ar", "44100")
	makeTestEpisode(t, filepath.Join(in, "S01E002.mp4"), 640, "-ac", "2", "-ar", "44100")
	makeTestEpisode(t, filepath.Join(in, "S01E003.mp4"), 640, "-ac", "1", "-ar", "48000")

	out := filepath.Join(root, "combined.mp4")
	if err := run(in, out, false); err != nil {
		t.Fatalf("concat mixed-audio episodes: %v", err)
	}
	duration, _, _, _, audio, _, rate, channels, _ := probe(out)
	if audio != "aac" || rate != 44100 || channels != 2 {
		t.Fatalf("output audio = %s %d Hz %d ch, want aac 44100 Hz 2 ch", audio, rate, channels)
	}
	if duration < 2.8 || duration > 3.2 {
		t.Fatalf("output duration %.2f, want about 3 seconds", duration)
	}
}
