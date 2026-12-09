// Package verify checks that a downloaded file is actually playable.
//
// "Downloaded" and "watchable" are different claims, and conflating them hid a
// real defect: DramaBox episodes downloaded fine but every frame failed to
// decode, because the CDN encrypts the mdat payload. A file that exists, has a
// valid container and plausible size can still be unplayable.
//
// This package shells out to ffprobe/ffmpeg when available and degrades to a
// structural check otherwise, so callers never claim more than they verified.
package verify

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Result describes what was established about a file.
type Result struct {
	// Playable is true only when a decode succeeded.
	Playable bool
	// ContainerValid reports whether ftyp/moov parsed.
	ContainerValid bool
	// Duration is the container's declared duration, when known.
	Duration time.Duration
	// Frames is the number of video frames decoded from the sampled prefix.
	// -1 means "not measured".
	Frames int
	// Reason explains a negative result.
	Reason string
	// Method is "ffprobe+ffmpeg", "container" or "none".
	Method string
}

// File verifies one media file.
//
// It prefers ffmpeg because only a real decode proves playability: a valid
// container around encrypted payload still yields a correct duration while
// every frame fails, which is exactly the failure mode this must catch.
func File(ctx context.Context, path string) Result {
	res := Result{Method: "none"}

	// Structural check first: cheap, and catches truncated or mis-framed files.
	//
	// MPEG-TS is not box-structured, so it is recognised by its 188-byte packet
	// sync pattern instead. DramaBox's web CDN serves TS, and calling that
	// "container invalid" would reject genuinely playable media.
	isTS, syncRate := looksLikeTS(path)
	ok, dur, err := containerOK(path)
	if isTS {
		res.ContainerValid = syncRate > 0.9
	} else {
		res.ContainerValid = ok
	}
	res.Duration = dur
	if !res.ContainerValid {
		res.Reason = "container invalid: " + errString(err)
		if isTS {
			res.Reason = fmt.Sprintf("MPEG-TS sync rate too low (%.2f)", syncRate)
		}
		res.Method = "container"
		return res
	}

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		// No decoder available: report container-only, and say so plainly rather
		// than implying the file plays.
		res.Reason = "structurally valid; ffmpeg unavailable so decodability was not proven"
		res.Method = "container"
		return res
	}

	// Decode a short prefix. Enough to catch payload encryption; cheap on CPU.
	//
	// Two signals are required, because ffmpeg exits 0 on a stream it cannot
	// decode (it just emits nothing): error volume AND an actual frame count.
	decodeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	// 1) Count decoded frames. A playable file yields many; encrypted payload
	//    yields zero.
	frameCmd := exec.CommandContext(decodeCtx, "ffmpeg",
		"-v", "error", "-t", "2", "-i", path, "-f", "null", "-")
	frameOut, _ := frameCmd.CombinedOutput()
	res.Method = "ffprobe+ffmpeg"
	errLines := countDecodeErrors(string(frameOut))

	// ffmpeg refuses outright when the container declares no stream at all, which
	// is what a valid-looking moov around encrypted payload produces.
	if strings.Contains(strings.ToLower(string(frameOut)), "does not contain any stream") {
		res.Reason = "container declares no decodable stream — payload is not playable media"
		return res
	}

	// 2) Ask ffprobe how many frames the decoder actually produced.
	//
	// A frame count is the bar. ffmpeg exits 0 while emitting nothing, so a clean
	// exit is not evidence; an encrypted payload produces a valid-looking
	// container, a correct duration and zero frames. -1 means "ffprobe is absent",
	// which is not the same as zero and must not be treated as success.
	frames := probeFrameCount(ctx, path)
	res.Frames = frames
	switch {
	case frames < 0:
		res.Reason = "structurally valid; ffprobe unavailable so a frame count could not be taken"
		res.Method = "container"
		return res
	case frames == 0:
		res.Reason = fmt.Sprintf("payload does not decode (0 frames in first 2s, %d errors) — likely encrypted", errLines)
		return res
	case errLines > 50:
		res.Reason = fmt.Sprintf("payload does not decode cleanly (%d errors in first 2s) — likely encrypted", errLines)
		return res
	}
	res.Playable = true
	return res
}

// probeFrameCount returns the number of video frames ffprobe can read from the
// first two seconds, or 0 when it decodes nothing. -1 means "not measured".
//
// ffprobe prints one line per selected stream, so the output can hold several
// numbers ("49\n49\n") or CRLF pairs. Taking only the first integer is the
// correct reading; treating any non-digit as failure silently turned every
// playable file into a zero.
func probeFrameCount(ctx context.Context, path string) int {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return -1 // unknown, not zero: do not treat absence as failure
	}
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, "ffprobe",
		"-v", "error", "-select_streams", "v:0", "-read_intervals", "%+2",
		"-count_frames", "-show_entries", "stream=nb_read_frames",
		"-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err := cmd.Output()
	if err != nil {
		// A non-zero exit usually means "nothing decodable here"; report zero
		// frames rather than unknown, so the caller sees an honest failure.
		return 0
	}
	for _, field := range strings.Fields(string(out)) {
		n := 0
		ok := true
		for _, r := range field {
			if r < '0' || r > '9' {
				ok = false
				break
			}
			n = n*10 + int(r-'0')
		}
		if ok && field != "" {
			return n
		}
	}
	// No numeric field: ffprobe ran but the decoder produced nothing.
	return 0
}

func countDecodeErrors(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		l := strings.ToLower(line)
		if strings.Contains(l, "invalid nal") ||
			strings.Contains(l, "error while decoding") ||
			strings.Contains(l, "missing picture") ||
			strings.Contains(l, "exceeds limit") ||
			strings.Contains(l, "no frame") {
			n++
		}
	}
	return n
}

// containerOK walks the top-level boxes and confirms ftyp + moov are present and
// the sizes are consistent with the file length.
func containerOK(path string) (bool, time.Duration, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, 0, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return false, 0, err
	}
	size := fi.Size()
	if size < 32 {
		return false, 0, fmt.Errorf("file too small (%d bytes)", size)
	}

	var (
		sawFtyp, sawMoov bool
		off              int64
	)
	hdr := make([]byte, 8)
	for off+8 <= size {
		if _, err := f.ReadAt(hdr, off); err != nil {
			break
		}
		boxLen := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := string(hdr[4:8])
		if boxLen == 1 {
			// 64-bit size follows.
			ext := make([]byte, 8)
			if _, err := f.ReadAt(ext, off+8); err != nil {
				break
			}
			boxLen = int64(binary.BigEndian.Uint64(ext))
		}
		if boxLen < 8 {
			break
		}
		switch typ {
		case "ftyp":
			sawFtyp = true
		case "moov":
			sawMoov = true
		}
		off += boxLen
	}
	if !sawFtyp {
		return false, 0, fmt.Errorf("no ftyp box")
	}
	if !sawMoov {
		return false, 0, fmt.Errorf("no moov box")
	}
	// The box walk must land at or before EOF; a wild overshoot means truncation.
	if off > size {
		return false, 0, fmt.Errorf("box walk overran file (%d > %d)", off, size)
	}
	return true, 0, nil
}

func errString(err error) string {
	if err == nil {
		return "unknown"
	}
	return err.Error()
}

// Manifest is the per-series record written next to the media, so a reviewer can
// see what was claimed versus what was proven.
type Manifest struct {
	Provider     string    `json:"provider"`
	SeriesID     string    `json:"seriesId"`
	Title        string    `json:"title"`
	Language     string    `json:"language"`
	VerifiedAt   time.Time `json:"verifiedAt"`
	Episodes     []EpEntry `json:"episodes"`
	Playable     int       `json:"playable"`
	Unplayable   int       `json:"unplayable"`
	Unverified   int       `json:"unverified"`
	VerifyMethod string    `json:"verifyMethod"`
}

// EpEntry is one episode's verdict.
type EpEntry struct {
	Number   int    `json:"number"`
	File     string `json:"file"`
	Bytes    int64  `json:"bytes"`
	Playable bool   `json:"playable"`
	Reason   string `json:"reason,omitempty"`
	Method   string `json:"method"`
}
