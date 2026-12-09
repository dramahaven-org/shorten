# Library layout

One tree, same shape for every provider. Provider is the top level, then
language and edition, then `<Title> [<id>]`, then episodes.

Catalogue databases live beside it in `<workspace>\data\` (`dramabox.db`,
`dramawave.db`, `reelshort.db`), not in temporary storage.

```
D:\Drama\
  DramaBox\
    English\
      Subbed\
        I Left Three Lustful Wolves for a Celibate Dragon [42000031573]\
          S01E001.mp4
          S01E002.mp4
          ...
      Dubbed\
        ...
  DramaWave\
    English\
      Subbed\
        My Sleeping Beauty Wife Is a Billionaire [s2UdaeqcXA]\
          S01E001.mp4
          cover.jpg
          subtitles\
  ReelShort\
    English\
      Subbed\
        Agent of Shadows [6abfeb8375b6b07d830d6b99]\
          S01E000_720p.ts
          cover.jpg
          manifest.json
  _full\
    DramaBox\
      English\
        Subbed\
          I Left Three Lustful Wolves ... [42000031573] (English Subbed) - full.mp4
  _final\
    DramaBox\
      English\
        Subbed\
          I Left Three Lustful Wolves ... [42000031573] (English Subbed) - full.mp4
```

`_full` holds the concatenated season (still original quality), `_final` holds
whatever you did to it afterwards (watermark/encode). Keeping them separate
means the clean version is never overwritten.

## Downloading into it

DramaBox nests the title folder itself, so point `-out` at the outermost series
level:

```powershell
dbseries -book 42000031573 -quality 1080 `
  -out "D:\Drama\DramaBox\English\Subbed+Dubbed"
```

DramaWave and ReelShort add `<Language>/<Edition>/<Title> [id]` themselves, so
point `-root` at the provider:

```powershell
dramawave -series s2UdaeqcXA -root "D:\Drama\DramaWave"
reelshort -book 6abfeb8375b6b07d830d6b99 -download -root "D:\Drama\ReelShort"
```

`dbseries -flat` keeps the old behaviour (episodes straight into `-out`) for
scripted jobs that already build their own folders.

## One command: download → combine → watermark

`scripts/pipeline.ps1` enforces the order. The watermark is applied to the
**combined movie**, never to the individual episodes:

```powershell
.\scripts\pipeline.ps1 -Provider dramabox -Series 42000031573 -Library D:\Drama `
  -Watermark "FULL SERIES · yourdomain.com" -WatermarkSize 30
```

Options: `-Quality`, `-Limit` (episodes, for a quick test), `-SkipDownload`,
`-SkipConcat`, `-SkipWatermark`, `-Crf`, `-WatermarkPos tc|br|bl|tr|tl`,
`-WatermarkOpacity`, `-Encoder cpu|nvenc|auto`, `-Threads`, `-Priority
normal|below|idle`.

Encoding defaults to `-Encoder auto` and `-Priority below`. With an NVIDIA GPU
and a driver/ffmpeg build that exposes NVENC, `auto` uses `h264_nvenc` (or
`hevc_nvenc` for `-codec h265`) and the CPU stays mostly free; otherwise it
falls back to libx264/libx265. `-preset` maps onto NVENC's p1-p7 ladder
(`veryfast`→p3, `slow`→p6). `-Priority below` runs ffmpeg below the interactive
desktop, so a long encode does not make the machine unusable; use `idle` for
the gentlest setting. Force `-Encoder cpu` when a specific x264 CRF target
matters more than CPU time, and `-Threads N` to cap a CPU encode.

`-maxrate 3M -bufsize 6M` caps the bitrate. Pure CRF/CQ mode can drift to
5-6 Mbps on detailed sources; the cap lands 1080p around 2.6 Mbps (~800 MB for
40 minutes). The admin export defaults to CRF 23, NVENC when available,
`-maxrate 3M -bufsize 6M`.

The default position is **top-center** (`-WatermarkPos tc`), 10% down from the
top of the frame, keeping the usual bottom subtitle region clear. `tr` and `tl`
use the same 10% vertical offset and a 24-pixel side inset; `br` and `bl` keep their
24-pixel bottom inset. Use `tl`, `br`, or `bl`
to override it. Direct `transcode -watermark-pos` also defaults to `tc`.

Watermark text is editable with `-Watermark` on every run. A concise caption is
`Watch full dramas free | yourdomain.com`; replace the example with the chosen
domain before producing a real upload. The first ` | ` separator renders as a
line break, placing the domain below the caption with centered lines and a
4-pixel line gap. The translucent background hugs the text with 3-pixel padding
(previously 8 pixels). Literal newlines also work. Missing/blank text fails before download
unless `-SkipWatermark` is explicit. Opacity must be greater than zero.
The final `upload` line points to `_final`, not the clean `_full` intermediate.
Rerunning with different text regenerates the branded output; a failed encode
does not replace an earlier successful final file. To brand an existing combined
movie without downloading or concatenating again, pass `-SkipDownload -SkipConcat`.

It writes:

```
<Library>\DramaBox\English\Subbed+Dubbed\<Title> [id]\S01E001.mp4     (episodes)
<Library>\_full\DramaBox\<Title> [id] - full.mp4                (lossless join)
<Library>\_final\DramaBox\<Title> [id] - full.mp4               (watermarked)
```

The final file keeps the per-episode chapters, so you can still jump between
episodes in a player.

## Combining

```powershell
$series = "D:\Drama\DramaBox\English\Subbed+Dubbed\I Left Three Lustful Wolves for a Celibate Dragon [42000031573]"
$full   = "D:\Drama\_full\DramaBox\I Left Three Lustful Wolves for a Celibate Dragon [42000031573] - full.mp4"

concat -in $series -out $full -chapters
```

Stream copy: no re-encode, no quality loss, one chapter per episode.

## Optional watermark / re-encode

```powershell
transcode -in "D:\Drama\_full\DramaBox" -out "D:\Drama\_final\DramaBox" `
  -mode encode -crf 23 `
  -watermark "FULL SERIES · yourdomain.com" -watermark-size 30 -watermark-opacity 0.55
```

A watermark needs a video filter, so it always encodes. On provider files (which
arrive around 0.5 Mbps) that grows the file; check the printed size delta.
Direct `transcode` calls skip existing files by default; pass `-overwrite` when
changing branding. The pipeline supplies this automatically.

Regression checks (synthetic media and reports belong outside the checkout):

```powershell
.\scripts\test-pipeline.ps1 -WorkRoot "$env:TEMP\drama-pipeline-check" -Media
```

## Naming rules

- Titles are sanitised for Windows (`<>:"/\|?*` become `-`), trimmed, capped at
  80 characters, and always end with ` [<series id>]`.
- Episode numbers come from the provider order (`S01E001`, ...); concatenation
  sorts by that number, not by filename text.
- No spaces at the end, no dots at the end, so paths survive Explorer and rsync.
## Download records

Every provider's database has a `download` table (`chapter_id`, `path`,
`quality`, `bytes`, `downloaded_at`). `dbseries` and `reelshort -download` write
it as files finish, so the catalogue can answer "what is on disk, at which
quality, and where" without walking directories. DramaWave's CLI does not take a
`-db` flag yet, so its downloads are not recorded.


### Subtitles in the library and the combined movie

Both downloaders save the provider's caption track beside every episode as
`<episode base>.<lang>.srt` (DramaBox ships `en.srt` for free and charged
chapters) and record `subtitleFile`/`subtitleLang` in the manifest. `concat`
shifts each episode's cues by the summed duration of the preceding clips and
writes `<movie>.<lang>.srt` next to the combined file, so the timings match the
joined movie.

`transcode` burns that sidecar into the encode by default
(`-subtitles auto`), using libass with Arial 18, a thin outline and a bottom
margin; `-subtitles off` disables it. Remux mode leaves the sidecar untouched
and does not burn anything.
