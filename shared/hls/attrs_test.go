package hls

import "testing"

func TestAttrsMediaLine(t *testing.T) {
	line := `TYPE=AUDIO,URI="1_0.aac.m3u8",GROUP-ID="default-audio-group",NAME="en-US",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2"`
	got := parseAttrs(line)
	for _, k := range []string{"TYPE", "URI", "GROUP-ID", "NAME", "DEFAULT", "AUTOSELECT", "CHANNELS"} {
		t.Logf("%-12s = %q", k, got[k])
	}
	if got["TYPE"] != "AUDIO" {
		t.Errorf("TYPE = %q", got["TYPE"])
	}
	if got["URI"] != "1_0.aac.m3u8" {
		t.Errorf("URI = %q", got["URI"])
	}
	if got["GROUP-ID"] != "default-audio-group" {
		t.Errorf("GROUP-ID = %q", got["GROUP-ID"])
	}
	if got["NAME"] != "en-US" {
		t.Errorf("NAME = %q", got["NAME"])
	}
	if got["DEFAULT"] != "NO" {
		t.Errorf("DEFAULT = %q", got["DEFAULT"])
	}
}
