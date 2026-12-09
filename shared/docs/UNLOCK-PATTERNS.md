# Unlock patterns across providers

Cross-provider notes on **where a provider's own API hands over media for charged
episodes**. Read this before concluding that a provider is "paywalled": the
listing route gating media says nothing about the batch route.

Status refreshed 2026-12-01. Evidence lives in each provider's `docs/`.

## The trick that matters

The per-item **listing** endpoint and the **batch/load** endpoint are different
surfaces. A listing frequently omits the media field for charged items — it is
*absent*, not empty — while the batch route returns a signed URL for the same
item to the same unentitled session, because the client needs those URLs to
prefetch and the entitlement check lives in the player, not the API.

**DramaBox is the canonical case** (`scrapers/dramabox/docs/`):

| route | charged episodes | evidence |
|---|---|---|
| `chapterv2/list` / `chapterv2/detail` | `m3u8Url` **absent** | `API-ONLY.md` §"Why only some chapters are unlocked" |
| `chapterv2/batch/load` | signed `videoPath` / `m3u8CdnList` for **charged** chapters, `vip=false` | `LIMITS.md`: "Signed CDN URLs are not entitlement-gated" — verified 2026-10-30, HTTP 200 fetch |
| decryption | licence key is local (AndroidManifest → MD5 → AES) | `MEDIA-ENCRYPTION.md` |
| outcome | **all chapters playable** on a guest session, 2,177/2,177 frames | `API-ONLY.md`, `PLAYABILITY.md` |

Corollary: "the API withholds the media URL" is only ever true of one route.
Always go looking for the batch sibling before writing a provider off.

## How to look

1. Pull the app bundle (APK) or web bundle and enumerate every route string —
   `pidof`-style extraction, not guesses. For DramaWave that yields 295 routes
   (`cmd/dwsweep` consumes the inventory).
2. Sort by name for the batch-shaped ones: `batch`, `load`, `download`, `media`,
   `play`, `hls`, `key`, `multi_*`, `v2/*`.
3. Send **arrays of item ids**, not the scalar shape the listing uses:
   `{"episode_ids":[...]}`, `{"chapter_ids":[...]}`, `{"ids":[...]}`,
   plus the series/book id.
4. Treat `400 Invalid parameters` as "route exists, wrong body" and iterate the
   body; `404` means the route is not deployed (mobile build, feature flag).
5. When a route answers, **verify the media**: fetch the playlist, then one
   segment, and confirm bytes/`content-type`. A URL in JSON is not a playable
   episode.

## Provider status (what actually plays)

| provider | surface that works | session needed | notes |
|---|---|---|---|
| DramaBox | `chapterv2/batch/load` | guest | signed CDN URLs for charged chapters; local licence key |
| ReelShort | web tier for episodes the app tier withholds | guest | the precedent that made it fully playable |
| NetShort | `unlock_shortPlay_episodeV2` (own API) | visitor JWT | 98 coins/episode, 1,550 coins/day on throwaway accounts |
| DramaWave | **free prefix only** from its own API; DramaFren's resolver also stops at the free window (10 of 62 measured 2026-12-01); ReelFren *does* serve charged episodes but only to a rendered browser | — | not solved without an entitled session |
| GoodShort | **app API + account pool**: `chapter/load` `viewAd=true` spends one of 5 daily grants and unlocks the chapter permanently, mirrored to `rs-akm.goodreels.com`; VIP returns media with no grant | account | batch hunt done 2026-12-01 (below); web tier returns no media for charged chapters |
| FlickReels | aggregator resolver works | none | media CDN 403s, unproven |

## GoodShort batch hunt (2026-12-01)

Run with a real account pulled off the phone (`sp.user.token` in
`/data/data/com.newreading.goodreels/shared_prefs/goodreels.sp.xml`, uid
`396307472`, non-VIP), against book `31000991502`, ten paid chapters:

| variant | needOrder | unlock | list | media |
|---|---|---|---|---|
| baseline single, `viewAd=false` | true | false | 1 | 0 |
| `chapterIds[10]` + `issuedMultiChapter` | true | false | 1 | 0 |
| + `advanceLoad` | true | false | 1 | 0 |
| `limitType` 1 / 2 | true | false | 1 | 0 |
| **`viewAd=true` immediately** | **false** | **true** | 1 | **1** |
| `viewAd=true` + multi ids | false | false | 1 | 1 |

Two conclusions:

- **No multi-chapter issuance.** `issuedMultiChapter: true` with ten ids still
  returns one chapter, so GoodShort has no DramaBox-style batch route.
- **The ~10 s ad wait is not enforced.** `viewAd=true` on the first request
  unlocked immediately and returned media, so the connector's `GS_AD_WAIT` delay
  is optional. The 5-grant daily cap still applies; throughput becomes
  request-bound instead of time-bound, which speeds `gsbulk` prefills roughly
  5-10x per account.

## DramaWave batch space (probed 2026-12-01)

Searched for a `chapterv2/batch/load` sibling across the 295-route inventory.
`cmd/dwprobe` (new) signs arbitrary routes and decrypts `x-decry` payloads.

| route | result |
|---|---|
| `GET /drama/download?id=<episode>` | **exists**, encrypted payload, decrypts to `{"code":403,"message":"Permission denied"}` — the VIP download feature, not media |
| `GET /drama/download?episode_id=… / series_id=… / chapter_id=…` | `400 Invalid parameters` (only `id` is accepted) |
| `POST /drama/download` | `404` — GET only |
| `GET /drama/hls-key` | `404` — not deployed despite being in the DEX |
| `/drama/v2/download`, `/welfare/v2/download/precheck` | `404` |
| `/drama/multi_unlock/price` | `404` |

Conclusion: DramaWave has **no** unentitled batch route. The only media-bearing
surfaces are `info_v2` (free prefix only) and `download` (403 for guests), which
is why the aggregator route is the only non-paying path for charged episodes.

## Anti-patterns

- **Do not generalise from the listing route.** Concluding "DramaBox is free
  window only" from `chapterv2/list` was wrong; `batch/load` disproves it.
- **Do not assume the media host is gated because it 403s once.** Check whether
  the 403 is Cloudflare (needs a browser context) or a real refusal.
- **Transient vs permanent URLs.** DramaWave's CDN is unsigned (a harvested URL
  works forever); GoodShort and FlickReels go through token'd proxies, so those
  URLs must be used promptly or re-resolved.
