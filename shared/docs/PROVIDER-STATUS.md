# Provider status — measured 2026-12-02

Every row was produced by running the command in this checkout against the live
provider today. "Playable" means a real media object was fetched, not that the
payload looked promising.

| provider | live check | result |
|---|---|---|
| DramaBox | `dbwebcheck 42000021382` | 50 chapters, 12 unlocked with a signed `m3u8` **and** an `mp4`; the rest need the app path (`chapterv2/batch/load`) |
| ReelShort | `rswebcheck -book 6aee1ac927097a3cbd0efd65` | catalogue parses (43 eps, `paidStart=12`) but **paid chapters embed no playlist any more** — see below |
| GoodShort | `gsprobe -book 31000991502 -chapters 72` | 72 chapters indexed; free chapter returns a rendition (`rs-akm.goodreels.com/…m3u8`) |
| BlinkDrama | `bdprobe -book 10610948 -json` | free episodes carry a signed `.m3u8` whose segment URIs are signed too; locked episodes have no media (refused, not broken) |
| DramaWave | `dwharvest -id INpx19BKoX -episodes 62 -verify` | 10 of 62 resolved and verified (the free prefix); the rest need an entitled session |
| NetShort | `nsapi` + `/v1/dramas/{id}/episodes/{ep}/playback` | 46 episodes, 1 playable, playback returned HTTP 206 with an `ftyp` body |
| FlickReels | `ffimport -ids 13960` then `ffapi` + `/playback` | 61 chapters, 8 playable; playback returned a signed m3u8 (HTTP 200, 515 bytes, 8 segments) and a segment with the MPEG-TS sync byte. The rest need a paid/VIP membership |
| ShortMax (shorttv.live) | `smprobe -id 4063 -verify`; `smapi` + `/playback` | 60 chapters, 4 playable; playlist HTTP 200 (853 bytes, 36 segments) and a segment fetched; the rest need an account |
| MoboReels | `mbprobe -id 142473322 -ep 1 -verify`; `mbapi` + `/playback` | 60 chapters, 10 playable; master m3u8 → variant → segment (248160 bytes, TS sync); playback HTTP 200 (784 bytes); the rest need an account |
| DramaNova | `dnprobe -slug … -ep 1 -verify`; `dnapi` + `/playback` | 50 chapters, 12 playable; Cloudflare Stream manifest HTTP 200 (2485 bytes); the rest need coins/an account |
| Vigloo | `vgprobe -id 15004194 -ep 3 -verify`; `vgapi` + `/playback` | 73 chapters, 10 playable; **DASH only** (.mpd), HTTP 200 (6304 bytes); needs a browser Referer at the CDN |
| Melolo | `curl https://api.tmtreader.com/i18n_novel/bookmall/tab/v1/?aid=646737` | **blocked at the signature layer**: `/novel/player/video_model/v1` accepts `{"video_id":"…"}` unsigned (unknown ids answer `服务异常`), but every `/i18n_novel/*` route answers `{"code":123,"message":"invalid aid"}` identically for a missing, bogus or real aid (646737 from `SingleAppContext.getAid()`), with `X-Xs-From-Web`, `app_id`, `iid`, device and locale params all tried. That response precedes parameter parsing, so the catalogue needs ByteDance signed headers (X-Gorgon/X-Khronos) or a device session |

## ReelShort: the guest-payable web player is gone

The site is a Next.js build now and its book ids are 24 hex characters
(`6aee1ac927097a3cbd0efd65`); the old 9-character ids 404. `/movie/<bookId>`
still returns 200 and still embeds the series, but for paid chapters the
`Playlist` lookup answers `no playlist on page`. The payload carries a
`start_play.play_info` blob for the trailer only, and that blob is encrypted.

So `internal/websource` is still the right tool for discovery and the free
prefix, and its catalogue parse is intact — but it can no longer justify
`playback='full'` for paid chapters. Paid coverage has to come from the app API
with an account, like every other provider.

## BlinkDrama: what looked like a break was a probe artefact

`bdprobe`'s table showed `cover-hash / 0 segments` for free episodes, which reads
like a dead CDN. The signed playlist is right there in the payload:

```
/h264-narrow-sd-202607021455.m3u8?Policy=…&Signature=…&Key-Pair-Id=…
   0001.ts?Policy=…&Signature=…&Key-Pair-Id=…
```

Segments carry their own signature, so requesting them without the playlist's
query string answers 403 — that is the CDN working as intended, and the
cover-hash fallback (unsigned segments) is what stopped working. Locked episodes
therefore resolve to `ErrNoMedia`, which is the honest answer.

## Reproducing

Each command is a live network call; none of them need a database except
`gsprobe`, which writes to a throwaway SQLite file.

## Verification pass 2026-12-02

Every module builds and its tests pass:

```
blinkdrama  dramabox  dramawave  flickreels  goodshort
moboreels   netshort  reelshort  shared      shorttv
```

`git ls-files` in this checkout contains no `.js`, `.mjs`, `.ts` or
`package.json`, so the Node reference clients are gone; the gateway's own tests
(`shared/cmd/connectors`) pass, including the opt-in gating.

Connector registry:

| prefix | binary | loopback | gate |
|---|---|---|---|
| /dramabox | dbx-api | 8080 | always on |
| /reelshort | rs-api | 8082 | always on |
| /goodshort | gs-api | 8083 | always on |
| /dramawave | dw-api | 8081 | `DRAMAWAVE_ENABLED` |
| /netshort | ns-api | 8085 | `NETSHORT_ENABLED` |
| /flickreels | ff-api | 8086 | `FLICKREELS_ENABLED` |
| /shorttv | sm-api | 8087 | `SHORTTV_ENABLED` |
| /moboreels | mb-api | 8088 | `MOBOREELS_ENABLED` |

BlinkDrama stays a separate service (`blinkdrama/cmd/api`) by design; the
frontend reaches it directly.

## Incident 2026-12-03: DramaBox playback 502

Symptom: every Dramabox playback request answered 502, including free episodes.

```
WARN msg="upstream request failed" err="chapterv2/list: http 403
  Access Denied … sapi.dramaboxvideo.com/drama-box/chapterv2/list? Reference #18"
WARN msg="upstream request failed" err="mobile API suppressed: edge block cooldown"
```

Cause, in order:

1. `DRAMABOX_DISCOVERY_ENABLED=true` walked the catalogue through the mobile API
   on a 3-hour loop — 34,000 + 24,000 ids per pass (`catalogue backfill range
   complete`). That volume is what the Akamai edge answers 403 to.
2. Three consecutive 403s open the connector's breaker
   (`apiEdgeBlockThreshold=3`), which then skips the mobile API for
   `breakerCooldown=15m`. During that window `EpisodeBatch` fails with
   "mobile API suppressed", and playback has nothing to serve.
3. The public-web fallback for playback was removed on 2026-11-20 (720p, burned
   captions, inconsistent with charged renditions), so there is no second source.
   The media cache was empty, so it could not cover the gap either.

Mitigation applied:

- `DRAMABOX_DISCOVERY_ENABLED=false` in `/etc/dramahaven/.env` (backup kept), and
  the connectors container recreated so the backfill stopped.
- `DRAMABOX_PROXY` now feeds the API client's SOCKS5/HTTP proxy option
  (`a48c8d4`), so the mobile API can be pointed at another egress. Verified that
  a proxy *on the same home network* does not help — same public address, same
  403.

**Superseded 2026-12-03 evening — do not repeat this reading.** "The host's
address has to decay, or Dramabox is catalogue-only" was wrong: the address was
never the problem. The app worked from it the whole time, and the 403 depended
on the member session shape (`tn` + `userid`), not on reputation or the stale
device profile. Triage order: [EDGE-BLOCK-TRIAGE.md](EDGE-BLOCK-TRIAGE.md).

Recovery check:

```
cd scrapers/dramabox && go run ./cmd/dbprobe -file ids.txt
# a working egress prints episode rows; a blocked one prints http 403
```

Follow-up measurements the same evening — **all three measured the wrong
variable**: every probe still carried the member session, so each one compared
a denied request against another denied request. Read them as the history of
the wrong turn, not as evidence:

- The app on Google Play is now **7.2.0 (720)**; the connector was sending
  `710`. Bumping `DB_APP_VERSION=720` and re-probing still answered 403, so the
  version header alone is not the trigger.
- A VPS egress (`38.45.82.41`, via an SSH SOCKS tunnel) also answered 403, so
  the block is not only the home address — a datacenter range is refused as
  well, which matches the kit's note that Akamai refuses those outright.
- The embedded device profile in `internal/api/client.go` was captured from a
  **7.1.0** install. With the app now at 7.2.0 the profile is stale, and the
  kit's own rule says a fresh capture is needed when the app updates (new
  channel ids, new telemetry headers).

(The 7.2.0 capture below later showed the profile was not stale at all, and a
guest-shaped probe from the same address passes.)

So the next useful step is a capture from the 7.2.0 app on the phone — not more
egress experiments. For the general order of checks when a provider starts
answering 403 or the connector 502, use [EDGE-BLOCK-TRIAGE.md](EDGE-BLOCK-TRIAGE.md).

## The 7.2.0 capture, and what actually differs

Captured 2026-12-03 over Tailscale (frida keylog + on-device tcpdump, decrypted
with tshark; `dramabox-frida-kit/docs/SESSION-2026-12-03.md`). The modded app is
`versionName 7.2.0`, `versionCode 9999`, and it plays every episode and every
quality; its API traffic shows why the connector's assumptions stopped working.

Headers are otherwise identical to the embedded profile — the 7.1.0 header set
still describes the 7.2.0 app. The deltas are:

| header | app | connector |
|---|---|---|
| `version` | `9999` (the mod's versionCode) | `710` |
| `active-time` | grows with the session | fixed `2861` |
| `mbid` | the current book id, on every request | absent |
| `sn` | **not sent at all** | sent (the origin requires it for our `st`) |

Nothing above changes the outcome: replaying the app's exact header set, order
and TLS profile (utls `okhttp4_android_13`, the same JA3 the app presents —
`f79b6bad2ad0641e1921aef10262856b`) still answers **403 for member requests**.

The discriminator is the session, not the fingerprint:

```
guest  session (bootstrap token as tn, no userid)  -> 200, chapterv2/list + batch/load
member session (member tn + userid header)         -> 403 Reference #18
```

Both requests are signed by the same signer with a payload the origin accepts
(a tampered `sn` answers `接口鉴权不合法`, not 403), so the edge is reading the
`tn`/`userid` pair, not the signature. Adding `mbid` — which the app always
sends — removes the 403 but makes the origin answer `接口鉴权不合法`: **`mbid` is
part of the string the app signs**, and our signer's documented payload
(`timestamp=+ts+body+deviceID+androidID+tn`) does not include it. Four candidate
positions for it were tried without success; the canonical form needs the
native signer's actual input, which is the next piece of work.

Mitigation in place: `DRAMABOX_MEMBER_DISABLED=true` keeps the connector on the
device-bound bootstrap session (no member token, no `userid` header). Playback
answers 200 with 1080/720/540 renditions again — measured on the live site the
same evening, free *and* charged chapters, with the full MP4 decoding clean
(`ffmpeg -f null -`, exit 0). Charged chapters resolve through `batch/load`, so
the paywall is client-side as documented; the member session is only needed for
account-bound unlocks and VIP-only titles, and that stays off until the signed
payload covers `mbid`.

Verify with:

```
curl -s "https://dramahaven.org/api/catalog/dramabox/v1/dramas/<book>/episodes/<chapter>/playback?quality=720"
# 200 with a rendition list, not 502
cd scrapers/dramabox && go run ./cmd/dbxraw -endpoint chapterv2/list -book <book>
```

`cmd/dbxraw` is the replay tool used for the header matrix; it needs the app's
`tn` for member-shaped requests.
