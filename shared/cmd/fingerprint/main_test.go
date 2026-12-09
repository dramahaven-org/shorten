package main

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDHashSeparatesUnrelatedFrames(t *testing.T) {
	g := make([]byte, 72)
	for i := range g {
		g[i] = byte(i * 3)
	}
	inv := make([]byte, 72)
	for i := range inv {
		inv[i] = 255 - g[i]
	}
	if d := dhash(g) ^ dhash(g); d != 0 {
		t.Fatalf("identical frames must hash identically, got %d", d)
	}
	if d := dhash(g) ^ dhash(inv); d == 0 {
		t.Fatal("inverted frame must not produce the same hash")
	}
}

func TestBestAlignmentRecoversStretch(t *testing.T) {
	const n = 1200
	src := make([]uint32, n)
	x := uint32(2463534242)
	for i := range src {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		src[i] = x
	}
	speed := 1.06
	derived := make([]uint32, int(float64(n)/speed)-2)
	for j := range derived {
		derived[j] = src[int(math.Round(float64(j)*speed))] ^ 0x000007FF
	}
	ber, stretch, lag := bestAlignment(src, derived)
	if math.Abs(stretch-speed) > 0.01 {
		t.Fatalf("stretch %.4f, want about %.2f (lag %d)", stretch, speed, lag)
	}
	if math.Abs(ber-11.0/32.0) > 0.01 {
		t.Fatalf("BER %.4f, want about %.4f", ber, 11.0/32.0)
	}
	if lag != 0 {
		t.Fatalf("lag %d, want 0", lag)
	}
}

func TestAlignmentBERUnshiftedAndEmpty(t *testing.T) {
	src := []uint32{1, 2, 3, 4, 5, 6, 7, 8}
	if v := alignmentBER(src, src, 1, 0); v != 0 {
		t.Fatalf("identical streams must score 0, got %v", v)
	}
	if v := alignmentBER(nil, src, 1, 0); v != 1 {
		t.Fatalf("empty source must score 1, got %v", v)
	}
}

func TestMeasureEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	dir := t.TempDir()
	sample := filepath.Join(dir, "s.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=3",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=3",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", sample)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v %s", err, out)
	}
	rep, err := measure(sample, sample, 6, 60)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Visual.Samples != 6 || rep.Visual.Mean != 0 {
		t.Fatalf("self-comparison must be identical, got %+v", rep.Visual)
	}
	if rep.Audio.Measured && rep.Audio.BestBER > 0.01 {
		t.Fatalf("self-comparison audio BER %.4f", rep.Audio.BestBER)
	}
	if _, err := os.Stat(sample); err != nil {
		t.Fatal(err)
	}
}
