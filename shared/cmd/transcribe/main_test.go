package main

import (
	"strings"
	"testing"
)

func TestTranscribeFilterKeepsSRTExtensionAndEscapesPath(t *testing.T) {
	f := transcribeFilter(`C:\models\ggml-base.en.bin`, "en", `C:\out\combined.en.srt`)
	for _, want := range []string{
		"aresample=16000",
		"whisper=",
		"format=srt",
		"model='C\\:/models/ggml-base.en.bin'",
		"destination='C\\:/out/combined.en.srt'",
		"language=en",
	} {
		if !strings.Contains(f, want) {
			t.Fatalf("filter missing %q: %s", want, f)
		}
	}
}

func TestTranscribeFilterLanguagePassesThrough(t *testing.T) {
	if f := transcribeFilter("m.bin", "auto", "o.srt"); !strings.Contains(f, "language=auto") {
		t.Fatalf("language not passed: %s", f)
	}
}
