package hls

import (
	"net/url"
	"testing"
)

const masterBody = `#EXTM3U

#EXT-X-INDEPENDENT-SEGMENTS

#EXT-X-MEDIA:TYPE=AUDIO,URI="1_02a08fb3_0_1.aac.m3u8",GROUP-ID="default-audio-group",NAME="English",LANGUAGE="en-US",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2"

#EXT-X-STREAM-INF:BANDWIDTH=2261181,AVERAGE-BANDWIDTH=1213894,CODECS="avc1.640033,mp4a.40.2",RESOLUTION=1080x1920,FRAME-RATE=25.000,AUDIO="default-audio-group",CLOSED-CAPTIONS=NONE
1_02a08fb3_0.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1665648,AVERAGE-BANDWIDTH=903540,CODECS="avc1.640032,mp4a.40.2",RESOLUTION=720x1280,FRAME-RATE=25.000,AUDIO="default-audio-group",CLOSED-CAPTIONS=NONE
1_02a08fb3_1.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=458256,AVERAGE-BANDWIDTH=283206,CODECS="avc1.640015,mp4a.40.2",RESOLUTION=240x426,FRAME-RATE=25.000,AUDIO="default-audio-group",CLOSED-CAPTIONS=NONE
1_02a08fb3_5.m3u8
`

const mediaBody = `#EXTM3U
#EXT-X-VERSION:6
#EXT-X-TARGETDURATION:6
#EXT-X-PLAYLIST-TYPE:VOD
#EXT-X-MAP:URI="init.mp4"
#EXTINF:5.000,
seg_1.mp4
#EXTINF:5.000,
seg_2.mp4
#EXT-X-ENDLIST
`

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse base url: %v", err)
	}
	return u
}

func TestIsMaster(t *testing.T) {
	if !IsMaster([]byte(masterBody)) {
		t.Fatal("expected master playlist to be detected")
	}
	if IsMaster([]byte(mediaBody)) {
		t.Fatal("media playlist must not be detected as master")
	}
}

func TestParseMasterVariants(t *testing.T) {
	base := mustURL(t, "https://video-v6.mydramawave.com/vt/30c7bc8f/h264-abc.m3u8")
	m, err := ParseMaster(base, []byte(masterBody))
	if err != nil {
		t.Fatalf("ParseMaster: %v", err)
	}
	if len(m.Variants) != 3 {
		t.Fatalf("variants = %d, want 3", len(m.Variants))
	}

	want := "https://video-v6.mydramawave.com/vt/30c7bc8f/1_02a08fb3_0.m3u8"
	if m.Variants[0].URL != want {
		t.Errorf("variant[0].URL = %q, want %q", m.Variants[0].URL, want)
	}
	if m.Variants[0].Width != 1080 || m.Variants[0].Height != 1920 {
		t.Errorf("variant[0] resolution = %dx%d, want 1080x1920",
			m.Variants[0].Width, m.Variants[0].Height)
	}
	if m.Variants[0].Bandwidth != 2261181 {
		t.Errorf("variant[0].Bandwidth = %d", m.Variants[0].Bandwidth)
	}
	if m.Variants[0].AudioGroup != "default-audio-group" {
		t.Errorf("variant[0].AudioGroup = %q", m.Variants[0].AudioGroup)
	}

	if len(m.Audio) != 1 {
		t.Fatalf("audio tracks = %d, want 1", len(m.Audio))
	}
	if m.Audio[0].Language != "en-US" {
		t.Errorf("audio language = %q, want en-US", m.Audio[0].Language)
	}
	if m.Audio[0].Default {
		t.Error("audio track should not be default")
	}
}

func TestBestVariantPicksHighestResolution(t *testing.T) {
	base := mustURL(t, "https://cdn.example/vt/x/master.m3u8")
	m, err := ParseMaster(base, []byte(masterBody))
	if err != nil {
		t.Fatalf("ParseMaster: %v", err)
	}
	best := m.BestVariant()
	// Portrait 1080x1920 is labelled 1080p, matching DramaBox and the API.
	if got := best.Quality(); got != 1080 {
		t.Errorf("BestVariant quality = %d, want 1080", got)
	}
	if best.Height != 1920 {
		t.Errorf("BestVariant height = %d, want 1920", best.Height)
	}
}
func TestVariantByQuality(t *testing.T) {
	base := mustURL(t, "https://cdn.example/vt/x/master.m3u8")
	m, err := ParseMaster(base, []byte(masterBody))
	if err != nil {
		t.Fatalf("ParseMaster: %v", err)
	}
	// Short-side quality: 1080, 720, 240 are the three renditions.
	cases := []struct{ want, q int }{
		{1080, 1080}, {1080, 900}, {720, 720}, {720, 500}, {240, 100},
	}
	for _, c := range cases {
		if got := m.VariantByQuality(c.q).Quality(); got != c.want {
			t.Errorf("VariantByQuality(%d) = %d, want %d", c.q, got, c.want)
		}
	}
}
func TestParseMedia(t *testing.T) {
	base := mustURL(t, "https://video-v6.mydramawave.com/vt/30c7bc8f/1_02a08fb3_0.m3u8")
	p, err := ParseMedia(base, []byte(mediaBody))
	if err != nil {
		t.Fatalf("ParseMedia: %v", err)
	}
	if p.TargetDuration != 6 {
		t.Errorf("TargetDuration = %d, want 6", p.TargetDuration)
	}
	if p.Encrypted {
		t.Error("playlist has no EXT-X-KEY, must not be reported encrypted")
	}
	wantInit := "https://video-v6.mydramawave.com/vt/30c7bc8f/init.mp4"
	if p.InitSegment != wantInit {
		t.Errorf("InitSegment = %q, want %q", p.InitSegment, wantInit)
	}
	if len(p.Segments) != 2 {
		t.Fatalf("segments = %d, want 2", len(p.Segments))
	}
	if got, want := p.Segments[0], "https://video-v6.mydramawave.com/vt/30c7bc8f/seg_1.mp4"; got != want {
		t.Errorf("segments[0] = %q, want %q", got, want)
	}
}

func TestParseMediaDetectsEncryption(t *testing.T) {
	body := `#EXTM3U
#EXT-X-KEY:METHOD=AES-128,URI="https://example/key.bin"
#EXTINF:5.000,
seg.mp4
`
	p, err := ParseMedia(mustURL(t, "https://example/v/index.m3u8"), []byte(body))
	if err != nil {
		t.Fatalf("ParseMedia: %v", err)
	}
	if !p.Encrypted {
		t.Error("EXT-X-KEY present, playlist must be reported encrypted")
	}
}

func TestParseMediaRejectsEmpty(t *testing.T) {
	_, err := ParseMedia(mustURL(t, "https://example/v/index.m3u8"), []byte("#EXTM3U\n"))
	if err == nil {
		t.Fatal("expected error for playlist with no segments")
	}
}

func TestParseAttrsQuotedCommas(t *testing.T) {
	got := parseAttrs(`CODECS="avc1.640033,mp4a.40.2",RESOLUTION=1080x1920`)
	if got["CODECS"] != "avc1.640033,mp4a.40.2" {
		t.Errorf("CODECS = %q", got["CODECS"])
	}
	if got["RESOLUTION"] != "1080x1920" {
		t.Errorf("RESOLUTION = %q", got["RESOLUTION"])
	}
}
