package hlsdl

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewRequiresRoot(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("expected error for empty root")
	}
}

func TestDramaDirLayoutMatchesProviders(t *testing.T) {
	d, err := New(Options{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	dir := d.DramaDir(Drama{
		ID: "6ab397e13282a14d03058cf7", Title: "The Alpha's Forbidden Bunny",
		Language: "English", Edition: Subbed,
	})
	want := filepath.Join("English", "Subbed", "The Alpha's Forbidden Bunny [6ab397e13282a14d03058cf7]")
	if !strings.HasSuffix(dir, want) {
		t.Errorf("dir = %s\n want suffix %s", dir, want)
	}
}

func TestDramaDirDefaults(t *testing.T) {
	d, _ := New(Options{Root: t.TempDir()})
	dir := d.DramaDir(Drama{ID: "x"})
	if !strings.Contains(dir, filepath.Join("English", "Subbed")) {
		t.Errorf("default dir = %s", dir)
	}
	if !strings.HasSuffix(dir, "[x]") {
		t.Errorf("must end with the id: %s", dir)
	}
}

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		`Don't Ask: "Why?"`: "Don't Ask_ _Why__",
		"a/b\\c|d?e*f<g>h":  "a_b_c_d_e_f_g_h",
		"trailing dots...":  "trailing dots",
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEpisodeAndSubtitleNames(t *testing.T) {
	if got := episodeFile(7, 1080, ".mp4"); got != "S01E007_1080p.mp4" {
		t.Errorf("episodeFile = %q", got)
	}
	// DramaBox's web CDN concatenates MPEG-TS segments, so the extension must
	// follow the bytes rather than always claiming .mp4.
	if got := episodeFile(7, 720, ".ts"); got != "S01E007_720p.ts" {
		t.Errorf("episodeFile = %q", got)
	}
	if got := subtitleFile(7, 1080, "en-US"); got != "S01E007_1080p.en-US.srt" {
		t.Errorf("subtitleFile = %q", got)
	}
}

func TestContainerOf(t *testing.T) {
	if got := containerOf(""); got != ".ts" {
		t.Errorf("containerOf(no init) = %q, want .ts", got)
	}
	if got := containerOf("https://example/init.mp4"); got != ".mp4" {
		t.Errorf("containerOf(init) = %q, want .mp4", got)
	}
}

func TestIsEnglish(t *testing.T) {
	for _, s := range []string{"en", "en-US", "EN-GB"} {
		if !isEnglish(s) {
			t.Errorf("isEnglish(%q) = false", s)
		}
	}
	for _, s := range []string{"fr-FR", "de-DE", ""} {
		if isEnglish(s) {
			t.Errorf("isEnglish(%q) = true", s)
		}
	}
}

// Locked episodes must be counted, not retried: the provider never serves them.
func TestDownloadCountsLockedWithoutFetching(t *testing.T) {
	d, err := New(Options{Root: t.TempDir(), Workers: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rep, err := d.Download(context.Background(), Drama{
		ID: "s1", Title: "T", Language: "English",
		Episodes: []Episode{
			{Number: 1, ID: "c1", Locked: true},
			{Number: 2, ID: "c2", MasterURL: ""},
		},
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if rep.Locked != 2 {
		t.Errorf("Locked = %d, want 2", rep.Locked)
	}
	if rep.Downloaded != 0 || rep.Failed != 0 {
		t.Errorf("downloaded=%d failed=%d, want 0/0", rep.Downloaded, rep.Failed)
	}
}
