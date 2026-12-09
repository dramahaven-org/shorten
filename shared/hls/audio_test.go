package hls

import (
	"net/url"
	"testing"
)

func TestAudioTrackLanguage(t *testing.T) {
	body := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,URI="a.m3u8",GROUP-ID="g",NAME="English",LANGUAGE="en-US",DEFAULT=YES
#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=1080x1920,AUDIO="g"
v.m3u8
`
	u, _ := url.Parse("https://cdn.example/v/master.m3u8")
	m, err := ParseMaster(u, []byte(body))
	if err != nil {
		t.Fatalf("ParseMaster: %v", err)
	}
	if len(m.Audio) != 1 {
		t.Fatalf("audio = %d, want 1", len(m.Audio))
	}
	a := m.Audio[0]
	if a.Language != "en-US" {
		t.Errorf("Language = %q", a.Language)
	}
	if a.Name != "English" {
		t.Errorf("Name = %q", a.Name)
	}
	if !a.Default {
		t.Error("Default should be true")
	}
	if a.URL != "https://cdn.example/v/a.m3u8" {
		t.Errorf("URL = %q", a.URL)
	}
}
