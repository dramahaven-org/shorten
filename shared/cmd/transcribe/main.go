// Command transcribe writes an SRT for a video using ffmpeg's whisper filter.
//
// It runs on the combined source before the re-upload profile, so the existing
// cue retiming, burn and mux path treats the result like any provider sidecar.
// A whisper.cpp model file is required; nothing is downloaded.
//
//	transcribe -in combined.mp4 -model ggml-base.en.bin -lang en -out combined.en.srt
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	in := flag.String("in", "", "input media file")
	model := flag.String("model", "", "whisper.cpp model file")
	lang := flag.String("lang", "auto", "language code, or auto")
	out := flag.String("out", "", "destination SRT")
	flag.Parse()
	if *in == "" || *model == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: transcribe -in file -model model.bin -out file.srt [-lang en]")
		os.Exit(2)
	}
	if st, err := os.Stat(*model); err != nil || st.IsDir() {
		fmt.Fprintln(os.Stderr, "-model is not a readable file")
		os.Exit(2)
	}
	if !strings.HasSuffix(strings.ToLower(*out), ".srt") {
		fmt.Fprintln(os.Stderr, "-out must end in .srt")
		os.Exit(2)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "transcribe:", err)
		os.Exit(1)
	}
	if err := run(*in, *model, *lang, *out); err != nil {
		fmt.Fprintln(os.Stderr, "transcribe:", err)
		os.Exit(1)
	}
}

func run(in, model, lang, out string) error {
	args := []string{"-v", "error", "-y", "-i", in, "-vn", "-af", transcribeFilter(model, lang, out), "-f", "null", "-"}
	cmd := exec.Command("ffmpeg", args...)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// transcribeFilter builds the audio filter. Windows paths need the colon and
// quote escaping ffmpeg's filter parser expects, and whisper wants 16 kHz mono.
func transcribeFilter(model, lang, out string) string {
	return fmt.Sprintf("aresample=16000,whisper=model='%s':language=%s:format=srt:destination='%s'",
		filterPath(model), lang, filterPath(out))
}

func filterPath(p string) string {
	s := strings.ReplaceAll(filepath.ToSlash(p), `\`, "/")
	s = strings.ReplaceAll(s, ":", `\:`)
	s = strings.ReplaceAll(s, "'", `\'`)
	return s
}
