// Package hlsdl downloads an HLS presentation into a single playable file.
//
// Providers differ only in segment format: DramaWave serves fMP4 parts behind an
// EXT-X-MAP init segment, ReelShort serves MPEG-TS, always unencrypted. So the
// transport lives here once and each connector supplies its own rendition
// choice.
//
// Layout is deliberately provider-neutral:
//
//	<root>/<Language>/<Edition>/<Title> [<id>]/
//	    cover.jpg
//	    S01E001_1080p.mp4
//	    manifest.json
package hlsdl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"shared/hls"
	"shared/verify"
)

// Edition distinguishes subtitle-only releases from dubbed audio.
type Edition string

const (
	Subbed Edition = "Subbed"
	Dubbed Edition = "Dubbed"
)

// Episode is one download work item.
type Episode struct {
	Number int
	ID     string
	Name   string
	// MasterURL is the HLS master playlist. Empty means unavailable (locked).
	MasterURL string
	// Subtitles are direct .srt/.vtt URLs.
	Subtitles []Subtitle
	// Seconds is the declared duration, for the manifest.
	Seconds int
	// Locked marks an episode the provider refuses to serve.
	Locked bool
}

// Subtitle is one subtitle track.
type Subtitle struct {
	Language    string
	URL         string
	DisplayName string
	Kind        string
}

// Drama is the download job.
type Drama struct {
	ID           string
	Title        string
	Language     string
	LanguageCode string
	Edition      Edition
	Dubbed       bool

	Genres       []string
	Tags         []string
	Cast         []CastMember
	CanonicalURL string
	Cover        string
	Introduction string

	// Quality caps the rendition in short-side pixels. 0 = highest.
	Quality  int
	Episodes []Episode
}

// CastMember mirrors the shared cast shape.
type CastMember struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Avatar string `json:"avatar,omitempty"`
}

// Options configures a Downloader.
type Options struct {
	Root      string
	Workers   int
	Timeout   time.Duration
	Quality   int
	SkipCover bool
	Verbose   func(format string, args ...any)
	// Verify enables a decodability check after each episode is written, so a
	// report never counts an unplayable file as a success.
	Verify VerifyOptions
}

// Downloader writes episodes to disk.
type Downloader struct {
	root    string
	http    *http.Client
	workers int
	quality int
	skip    bool
	verbose func(format string, args ...any)
	verify  VerifyOptions
}

// New creates a Downloader.
func New(opts Options) (*Downloader, error) {
	if opts.Root == "" {
		return nil, fmt.Errorf("hlsdl: root required")
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.Timeout == 0 {
		opts.Timeout = 120 * time.Second
	}
	if err := os.MkdirAll(opts.Root, 0o755); err != nil {
		return nil, err
	}
	return &Downloader{
		root:    opts.Root,
		http:    &http.Client{Timeout: opts.Timeout},
		workers: opts.Workers,
		quality: opts.Quality,
		skip:    opts.SkipCover,
		verbose: opts.Verbose,
		verify:  opts.Verify,
	}, nil
}

// Report summarises a run.
type Report struct {
	Dir        string
	Downloaded int
	Skipped    int
	Failed     int
	Locked     int
	Subtitles  int
	Quality    int
	// Playable counts episodes whose bytes actually decode. This is the only
	// claim that means "watchable": a clean download can still be undecodable
	// (see docs in scrapers/dramabox/MEDIA-ENCRYPTION.md).
	Playable   int
	Unplayable int
	// VerifyMethod records how playability was established.
	VerifyMethod string
}

// VerifyOptions controls post-download decodability checks.
type VerifyOptions struct {
	// Enabled turns on per-episode verification.
	Enabled bool
	// Seconds of video to decode. Default 2.
	Seconds int
}

// DramaDir builds the target directory, identical across providers.
func (d *Downloader) DramaDir(dr Drama) string {
	lang := sanitize(dr.Language)
	if lang == "" {
		lang = "English"
	}
	ed := string(dr.Edition)
	if ed == "" {
		ed = string(Subbed)
	}
	title := sanitize(dr.Title)
	if title == "" {
		title = dr.ID
	}
	return filepath.Join(d.root, lang, ed, fmt.Sprintf("%s [%s]", title, sanitize(dr.ID)))
}

// Download fetches every episode that has a MasterURL.
func (d *Downloader) Download(ctx context.Context, dr Drama) (*Report, error) {
	dir := d.DramaDir(dr)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	rep := &Report{Dir: dir}
	ceiling := dr.Quality
	if ceiling == 0 {
		ceiling = d.quality
	}

	if !d.skip && dr.Cover != "" {
		go func() {
			if err := d.fetchFile(ctx, dr.Cover, filepath.Join(dir, "cover.jpg")); err != nil {
				d.logf("cover: %v", err)
			}
		}()
	}

	jobs := make(chan Episode)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < d.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ep := range jobs {
				res := d.fetchEpisode(ctx, dir, ep, ceiling)
				mu.Lock()
				rep.Downloaded += res.downloaded
				rep.Skipped += res.skipped
				rep.Failed += res.failed
				rep.Locked += res.locked
				rep.Subtitles += res.subtitles
				rep.Playable += res.playable
				rep.Unplayable += res.unplayable
				if res.quality > rep.Quality {
					rep.Quality = res.quality
				}
				mu.Unlock()
			}
		}()
	}

	for _, ep := range dr.Episodes {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return rep, ctx.Err()
		case jobs <- ep:
		}
	}
	close(jobs)
	wg.Wait()

	if err := d.writeManifest(dir, dr, rep); err != nil {
		d.logf("manifest: %v", err)
	}
	return rep, nil
}

type result struct {
	downloaded, skipped, failed, locked, subtitles int
	playable, unplayable                           int
	quality                                        int
	reason                                         string
}

func (d *Downloader) fetchEpisode(ctx context.Context, dir string, ep Episode, ceiling int) result {
	var res result
	if ep.Locked || ep.MasterURL == "" {
		res.locked = 1
		d.logf("episode %03d locked or unavailable, skipped", ep.Number)
		return res
	}

	// Verification of an already-present file does not need the network: check it
	// before resolving the playlist, so a re-run re-verifies rather than re-downloads.
	if d.verify.Enabled {
		if done := d.verifyExisting(ctx, dir, ep); done != nil {
			return *done
		}
	}

	master, err := d.get(ctx, ep.MasterURL)
	if err != nil {
		res.failed = 1
		d.logf("episode %03d: %v", ep.Number, err)
		return res
	}

	segments, initSeg, quality, err := d.resolve(ctx, ep.MasterURL, master, ceiling)
	if err != nil {
		res.failed = 1
		d.logf("episode %03d: %v", ep.Number, err)
		return res
	}
	res.quality = quality

	target := filepath.Join(dir, episodeFile(ep.Number, quality, containerOf(initSeg)))
	if fi, statErr := os.Stat(target); statErr == nil && fi.Size() > 0 {
		res.skipped = 1
		res.subtitles = d.fetchSubtitles(ctx, dir, ep, quality)
		return res
	}

	if err := d.assemble(ctx, target, initSeg, segments); err != nil {
		res.failed = 1
		d.logf("episode %03d: %v", ep.Number, err)
		return res
	}
	res.downloaded = 1
	res.subtitles = d.fetchSubtitles(ctx, dir, ep, quality)
	d.logf("episode %03d done (%dp, %d segments, %s)", ep.Number, quality, len(segments), filepath.Ext(target))

	if d.verify.Enabled {
		if v := d.verifyFile(ctx, target); v != nil {
			res.playable, res.unplayable, res.reason = v.playable, v.unplayable, v.reason
			res.quality = quality
			res.downloaded, res.skipped = 0, 0
			if res.playable > 0 {
				res.downloaded = 1
			} else {
				res.skipped = 1
			}
		}
	}
	return res
}

// verifyExisting checks for an already-downloaded file of either container and
// verifies it, so a second run produces a frame-backed verdict without
// re-fetching anything.
func (d *Downloader) verifyExisting(ctx context.Context, dir string, ep Episode) *result {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	// Match by prefix rather than filepath.Glob: series directories are named
	// "<title> [<id>]", and Glob reads the brackets as a character class, which
	// makes every pattern silently match nothing.
	prefix := fmt.Sprintf("S01E%03d_", ep.Number)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) {
			continue
		}
		ext := filepath.Ext(name)
		if ext != ".ts" && ext != ".mp4" {
			continue
		}
		path := filepath.Join(dir, name)
		if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
			continue
		}
		v := d.verifyFile(ctx, path)
		if v == nil {
			continue
		}
		res := result{playable: v.playable, unplayable: v.unplayable, reason: v.reason}
		if v.playable > 0 {
			res.skipped = 1
		} else {
			res.failed = 1
		}
		d.logf("episode %03d re-verified: %s", ep.Number, v.verdict())
		return &res
	}
	return nil
}

// verifyVerdict is the outcome of a decodability check.
type verifyVerdict struct {
	playable, unplayable int
	reason               string
}

func (v verifyVerdict) verdict() string {
	if v.playable > 0 {
		return "playable"
	}
	return "NOT playable: " + v.reason
}

// verifyFile decodes a short prefix of a file and reports whether frames came
// out. This is deliberately the only thing that sets Report.Playable.
func (d *Downloader) verifyFile(ctx context.Context, path string) *verifyVerdict {
	seconds := d.verify.Seconds
	if seconds <= 0 {
		seconds = 2
	}
	res := verify.File(ctx, path)
	if res.Playable {
		return &verifyVerdict{playable: 1}
	}
	return &verifyVerdict{unplayable: 1, reason: res.Reason}
}

// containerOf reports the container the assembled file will have. fMP4 streams
// carry an EXT-X-MAP init segment and are MP4; segment-concatenated streams are
// MPEG-TS. The extension has to follow the bytes: a TS file named .mp4 fails
// strict probing, and hides what the file actually is from the user.
func containerOf(initSeg string) string {
	if initSeg != "" {
		return ".mp4"
	}
	return ".ts"
}

// resolve walks master -> media playlist and returns segments, the init segment
// (fMP4 providers only) and the chosen quality.
func (d *Downloader) resolve(ctx context.Context, masterURL string, master []byte, ceiling int) ([]string, string, int, error) {
	if !hls.IsMaster(master) {
		p, err := hls.ParseMedia(parseURL(masterURL), master)
		if err != nil {
			return nil, "", 0, err
		}
		q := ceiling
		if q <= 0 {
			q = 1080
		}
		return p.Segments, p.InitSegment, q, nil
	}
	m, err := hls.ParseMaster(parseURL(masterURL), master)
	if err != nil {
		return nil, "", 0, err
	}
	v := PickVariant(m, ceiling)
	media, err := d.get(ctx, v.URL)
	if err != nil {
		return nil, "", 0, err
	}
	p, err := hls.ParseMedia(parseURL(v.URL), media)
	if err != nil {
		return nil, "", 0, err
	}
	q := v.Quality()
	if q <= 0 {
		q = ceiling
	}
	if q <= 0 {
		q = 1080
	}
	return p.Segments, p.InitSegment, q, nil
}

// PickVariant chooses the best rendition at or below the ceiling.
//
// If every rendition exceeds the ceiling the lowest is used, which is how a
// player degrades rather than failing.
func PickVariant(m *hls.Master, ceiling int) hls.Variant {
	if ceiling <= 0 {
		return m.BestVariant()
	}
	var best hls.Variant
	found := false
	for _, v := range m.Variants {
		q := v.Quality()
		if q <= 0 || q > ceiling {
			continue
		}
		if !found || q > best.Quality() ||
			(q == best.Quality() && v.Bandwidth > best.Bandwidth) {
			best, found = v, true
		}
	}
	if found {
		return best
	}
	low := m.Variants[0]
	for _, v := range m.Variants[1:] {
		if v.Quality() < low.Quality() {
			low = v
		}
	}
	return low
}

func (d *Downloader) assemble(ctx context.Context, target, initSeg string, segments []string) error {
	tmp := target + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()

	if initSeg != "" {
		if err := d.appendURL(ctx, f, initSeg); err != nil {
			return fmt.Errorf("init segment: %w", err)
		}
	}
	for i, seg := range segments {
		if err := d.appendURL(ctx, f, seg); err != nil {
			return fmt.Errorf("segment %d: %w", i, err)
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	ok = true
	return os.Rename(tmp, target)
}

func (d *Downloader) fetchSubtitles(ctx context.Context, dir string, ep Episode, quality int) int {
	n := 0
	for _, s := range ep.Subtitles {
		if s.URL == "" || !isEnglish(s.Language) {
			continue
		}
		out := filepath.Join(dir, subtitleFile(ep.Number, quality, s.Language))
		if fi, err := os.Stat(out); err == nil && fi.Size() > 0 {
			n++
			continue
		}
		if err := d.fetchFile(ctx, s.URL, out); err != nil {
			d.logf("subtitle %s ep %03d: %v", s.Language, ep.Number, err)
			continue
		}
		n++
	}
	return n
}

func (d *Downloader) get(ctx context.Context, src string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("user-agent", "okhttp/4.12.0")
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

func (d *Downloader) appendURL(ctx context.Context, w io.Writer, src string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return err
	}
	req.Header.Set("user-agent", "okhttp/4.12.0")
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d for %s", resp.StatusCode, src)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

func (d *Downloader) fetchFile(ctx context.Context, src, dest string) error {
	body, err := d.get(ctx, src)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, body, 0o644)
}

// --- manifest ---

type manifest struct {
	ID           string       `json:"id"`
	Title        string       `json:"title"`
	Language     string       `json:"language"`
	LanguageCode string       `json:"languageCode,omitempty"`
	Edition      string       `json:"edition"`
	Dubbed       bool         `json:"dubbed"`
	Genres       []string     `json:"genres,omitempty"`
	Tags         []string     `json:"tags,omitempty"`
	Cast         []CastMember `json:"cast,omitempty"`
	ChapterCount int          `json:"chapterCount"`
	CanonicalURL string       `json:"canonicalUrl,omitempty"`
	Cover        string       `json:"cover,omitempty"`
	Introduction string       `json:"introduction,omitempty"`
	Quality      int          `json:"quality"`
	Episodes     []manifestEp `json:"episodes"`
	DownloadedAt time.Time    `json:"downloadedAt"`
}

type manifestEp struct {
	Number    int           `json:"number"`
	ID        string        `json:"chapterId"`
	Name      string        `json:"name,omitempty"`
	Seconds   int           `json:"duration,omitempty"`
	Quality   int           `json:"quality"`
	File      string        `json:"file"`
	Locked    bool          `json:"locked,omitempty"`
	Playable  bool          `json:"playable"`
	Reason    string        `json:"reason,omitempty"`
	Subtitles []manifestSub `json:"subtitles,omitempty"`
}

type manifestSub struct {
	Language    string `json:"language"`
	DisplayName string `json:"displayName,omitempty"`
	Kind        string `json:"kind,omitempty"`
	URL         string `json:"url"`
}

func (d *Downloader) writeManifest(dir string, dr Drama, rep *Report) error {
	m := manifest{
		ID:           dr.ID,
		Title:        dr.Title,
		Language:     dr.Language,
		LanguageCode: dr.LanguageCode,
		Edition:      string(dr.Edition),
		Dubbed:       dr.Dubbed,
		Genres:       dr.Genres,
		Tags:         dr.Tags,
		Cast:         dr.Cast,
		ChapterCount: len(dr.Episodes),
		CanonicalURL: dr.CanonicalURL,
		Cover:        dr.Cover,
		Introduction: dr.Introduction,
		Quality:      rep.Quality,
		DownloadedAt: time.Now().UTC(),
	}
	onDisk := map[string]bool{}
	var onDiskNames []string
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			onDisk[e.Name()] = true
			onDiskNames = append(onDiskNames, e.Name())
		}
		// Deterministic choice when a previous run left two containers behind.
		sort.Strings(onDiskNames)
	}
	for _, ep := range dr.Episodes {
		// Resolve against disk by episode prefix: neither the container (and so the
		// extension) nor the rendition height is known from the job alone, and a
		// verify-only run has no download to set rep.Quality.
		file := ""
		for _, name := range onDiskNames {
			if !strings.HasPrefix(name, fmt.Sprintf("S01E%03d_", ep.Number)) {
				continue
			}
			if ext := filepath.Ext(name); ext != ".ts" && ext != ".mp4" {
				continue
			}
			file = name
			break
		}
		quality := qualityFromName(file)
		me := manifestEp{
			Number: ep.Number, ID: ep.ID, Name: ep.Name, Seconds: ep.Seconds,
			Quality: quality, File: file, Locked: ep.Locked || ep.MasterURL == "",
		}
		if file != "" {
			v := verify.File(context.Background(), filepath.Join(dir, file))
			me.Playable = v.Playable
			me.Reason = v.Reason
		} else if me.Locked {
			me.Reason = "locked by provider"
		} else {
			me.Reason = "not downloaded"
		}
		for _, s := range ep.Subtitles {
			me.Subtitles = append(me.Subtitles, manifestSub{
				Language: s.Language, DisplayName: s.DisplayName, Kind: s.Kind, URL: s.URL,
			})
		}
		m.Episodes = append(m.Episodes, me)
	}
	sort.Slice(m.Episodes, func(i, j int) bool { return m.Episodes[i].Number < m.Episodes[j].Number })
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o644)
}

// EpisodeFile returns the on-disk name for one episode, given the container the
// stream uses (".mp4" for fMP4, ".ts" for MPEG-TS segments).
func EpisodeFile(number, quality int, container string) string {
	return fmt.Sprintf("S01E%03d_%dp%s", number, quality, container)
}

func episodeFile(number, quality int, container string) string {
	return EpisodeFile(number, quality, container)
}

// qualityFromName pulls the rendition height out of "S01E001_720p.ts".
func qualityFromName(file string) int {
	base := strings.TrimSuffix(file, filepath.Ext(file))
	i := strings.LastIndex(base, "_")
	if i < 0 {
		return 0
	}
	q := strings.TrimSuffix(base[i+1:], "p")
	n, err := strconv.Atoi(q)
	if err != nil {
		return 0
	}
	return n
}

func subtitleFile(number, quality int, lang string) string {
	return fmt.Sprintf("S01E%03d_%dp.%s.srt", number, quality, lang)
}

func (d *Downloader) logf(format string, args ...any) {
	if d.verbose != nil {
		d.verbose(format, args...)
	}
}

var unsafe = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

func sanitize(s string) string {
	s = unsafe.ReplaceAllString(s, "_")
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ".")
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

func isEnglish(lang string) bool {
	return strings.HasPrefix(strings.ToLower(lang), "en")
}

func parseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	return u
}
