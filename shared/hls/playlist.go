// package hls parses HLS master and media playlists.
//
// DramaWave serves plain (unencrypted) segmented MP4 via HLS, so no key
// handling is required. Playlists use EXT-X-MAP init segments and fMP4 parts.
package hls

import (
	"bufio"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
)

// Variant is one rendition listed in a master playlist.
type Variant struct {
	URL        string
	Bandwidth  int
	AverageBW  int
	Resolution string
	Width      int
	Height     int
	Codecs     string
	AudioGroup string
}

// AudioTrack is an alternate audio rendition.
type AudioTrack struct {
	URL      string
	GroupID  string
	Name     string
	Language string
	Default  bool
}

// MediaPlaylist is a parsed media (variant) playlist.
type MediaPlaylist struct {
	// InitSegment is the EXT-X-MAP URI, empty when absent.
	InitSegment string
	// Segments are resolved absolute URLs in playback order.
	Segments []string
	// TargetDuration is EXT-X-TARGETDURATION in seconds.
	TargetDuration int
	// Encrypted reports whether EXT-X-KEY was present.
	Encrypted bool
}

// Master is a parsed master playlist.
type Master struct {
	Variants []Variant
	Audio    []AudioTrack
}

// IsMaster reports whether the playlist lists variants rather than segments.
func IsMaster(body []byte) bool {
	return strings.Contains(string(body), "#EXT-X-STREAM-INF")
}

// ParseMaster parses a master playlist. Relative URIs are resolved against base.
func ParseMaster(base *url.URL, body []byte) (*Master, error) {
	m := &Master{}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	var pending *Variant
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			v := Variant{}
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			v.Bandwidth = atoi(attrs["BANDWIDTH"])
			v.AverageBW = atoi(attrs["AVERAGE-BANDWIDTH"])
			v.Codecs = attrs["CODECS"]
			v.AudioGroup = attrs["AUDIO"]
			v.Resolution = attrs["RESOLUTION"]
			if w, h, ok := splitRes(v.Resolution); ok {
				v.Width, v.Height = w, h
			}
			pending = &v
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if strings.EqualFold(attrs["TYPE"], "AUDIO") && attrs["URI"] != "" {
				m.Audio = append(m.Audio, AudioTrack{
					URL:      resolve(base, attrs["URI"]),
					GroupID:  attrs["GROUP-ID"],
					Name:     attrs["NAME"],
					Language: attrs["LANGUAGE"],
					Default:  strings.EqualFold(attrs["DEFAULT"], "YES"),
				})
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if pending != nil {
				pending.URL = resolve(base, line)
				m.Variants = append(m.Variants, *pending)
				pending = nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(m.Variants) == 0 {
		return nil, fmt.Errorf("hls: master playlist has no variants")
	}
	return m, nil
}

// ParseMedia parses a media playlist. Relative URIs are resolved against base.
func ParseMedia(base *url.URL, body []byte) (*MediaPlaylist, error) {
	p := &MediaPlaylist{}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			p.TargetDuration = atoi(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"))
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			p.InitSegment = resolve(base, attrs["URI"])
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if !strings.EqualFold(attrs["METHOD"], "NONE") {
				p.Encrypted = true
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			p.Segments = append(p.Segments, resolve(base, line))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(p.Segments) == 0 {
		return nil, fmt.Errorf("hls: media playlist has no segments")
	}
	return p, nil
}

// Quality is the short side in pixels.
//
// DramaWave video is portrait (1080x1920). DramaBox labels files by the short
// side ("1080p"), and the API's trans_resolution uses the same convention, so
// quality is always min(width, height).
func (v Variant) Quality() int {
	if v.Width <= 0 || v.Height <= 0 {
		return 0
	}
	if v.Width < v.Height {
		return v.Width
	}
	return v.Height
}

// BestVariant picks the highest-resolution variant, preferring higher bitrate
// when qualities tie.
func (m *Master) BestVariant() Variant {
	best := m.Variants[0]
	for _, v := range m.Variants[1:] {
		if v.Quality() > best.Quality() {
			best = v
		} else if v.Quality() == best.Quality() && v.Bandwidth > best.Bandwidth {
			best = v
		}
	}
	return best
}

// VariantByQuality returns the variant closest to the requested short side.
func (m *Master) VariantByQuality(q int) Variant {
	best := m.Variants[0]
	bestDelta := abs(best.Quality() - q)
	for _, v := range m.Variants[1:] {
		if d := abs(v.Quality() - q); d < bestDelta {
			best, bestDelta = v, d
		}
	}
	return best
}

func resolve(base *url.URL, ref string) string {
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	if base == nil {
		return u.String()
	}
	return base.ResolveReference(u).String()
}

// parseAttrs splits an HLS attribute list, honouring quoted values.
func parseAttrs(s string) map[string]string {
	out := make(map[string]string)
	var key strings.Builder
	var val strings.Builder
	inVal := false
	inQuote := false
	flush := func() {
		if key.Len() > 0 {
			out[strings.TrimSpace(key.String())] = strings.Trim(val.String(), `"`)
		}
		key.Reset()
		val.Reset()
		inVal = false
	}
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			if inVal {
				val.WriteRune(r)
			}
		case r == '=' && !inQuote && !inVal:
			inVal = true
		case r == ',' && !inQuote:
			flush()
		default:
			if inVal {
				val.WriteRune(r)
			} else {
				key.WriteRune(r)
			}
		}
	}
	flush()
	return out
}

func splitRes(s string) (int, int, bool) {
	parts := strings.SplitN(s, "x", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return w, h, true
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// ReadAll is a small helper for callers that already have an io.Reader.
func ReadAll(r io.Reader) ([]byte, error) { return io.ReadAll(r) }
