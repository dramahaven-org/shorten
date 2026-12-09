package verify

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// writeBox builds a minimal but structurally valid ftyp+moov file.
func writeBoxes(t *testing.T, path string, withMoov bool, mdat []byte) {
	t.Helper()
	var b []byte
	add := func(typ string, payload []byte) {
		h := make([]byte, 8)
		binary.BigEndian.PutUint32(h, uint32(8+len(payload)))
		copy(h[4:], typ)
		b = append(b, h...)
		b = append(b, payload...)
	}
	add("ftyp", []byte("isom\x00\x00\x02\x00isomiso2avc1mp41"))
	if withMoov {
		add("moov", []byte("fake-moov-metadata"))
	}
	if mdat != nil {
		add("mdat", mdat)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestContainerValidFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ok.mp4")
	writeBoxes(t, p, true, []byte("payload"))
	res := File(context.Background(), p)
	if !res.ContainerValid {
		t.Fatalf("expected valid container, reason: %s", res.Reason)
	}
}

func TestMissingMoovDetected(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nomoov.mp4")
	writeBoxes(t, p, false, []byte("payload"))
	res := File(context.Background(), p)
	if res.ContainerValid {
		t.Fatal("expected invalid container without moov")
	}
	if res.Playable {
		t.Fatal("must not claim playable")
	}
}

func TestGarbageRejected(t *testing.T) {
	p := filepath.Join(t.TempDir(), "garbage.bin")
	_ = os.WriteFile(p, []byte("not a video at all, definitely not"), 0o644)
	res := File(context.Background(), p)
	if res.ContainerValid || res.Playable {
		t.Fatalf("garbage must fail, got %+v", res)
	}
	if res.Reason == "" {
		t.Error("failure must carry a reason")
	}
}

// The key regression: a file with a valid container full of non-decodable bytes
// must NOT be reported playable. This is the DramaBox failure mode.
func TestEncryptedPayloadNotPlayable(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed; decodability cannot be proven here")
	}
	p := filepath.Join(t.TempDir(), "encrypted.mp4")
	// High-entropy payload: every byte value appears, like real ciphertext.
	payload := make([]byte, 64*1024)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	writeBoxes(t, p, true, payload)

	res := File(context.Background(), p)
	if !res.ContainerValid {
		t.Fatalf("container should parse, reason: %s", res.Reason)
	}
	if res.Playable {
		t.Fatal("encrypted payload must not be reported playable")
	}
	if res.Reason == "" {
		t.Error("must explain why it is unplayable")
	}
}

func TestCountDecodeErrors(t *testing.T) {
	out := `[h264] Invalid NAL unit size (-27778868 > 55921).
[h264] missing picture in access unit with size 55925
[aac] Number of bands (6) exceeds limit (2).
unrelated line`
	if got := countDecodeErrors(out); got != 3 {
		t.Errorf("countDecodeErrors = %d, want 3", got)
	}
}

// TestLooksLikeTSRejectsBoxFile guards the container sniffing: an MP4 must not be
// mistaken for TS, or the sync-rate branch would reject a valid file.
func TestLooksLikeTSRejectsBoxFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.mp4")
	buf := make([]byte, 188*8)
	copy(buf, []byte{0, 0, 0, 0x20})
	copy(buf[4:], []byte("ftypisom"))
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	if isTS, rate := looksLikeTS(path); isTS {
		t.Errorf("looksLikeTS reported TS for an MP4 (rate %.3f)", rate)
	}
}

// TestLooksLikeTSAcceptsRealStream is the case that matters for DramaBox: its web
// CDN concatenates MPEG-TS segments, so verification must recognise the format
// instead of calling it an invalid container.
func TestLooksLikeTSAcceptsRealStream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.ts")
	buf := make([]byte, 188*8)
	for i := 0; i < 8; i++ {
		buf[i*188] = 0x47
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	isTS, rate := looksLikeTS(path)
	if !isTS {
		t.Fatalf("looksLikeTS rejected a TS stream (rate %.3f)", rate)
	}
	if rate != 1 {
		t.Errorf("sync rate = %.3f, want 1", rate)
	}
}
