# Entitled-session harvesting per provider

Goal: one premium/entitled session per provider, then harvest **unlimited**
episodes server-side. No Playwright, no browser automation: every provider below
is reachable with plain HTTP once the session artefact is in hand.

Status 2026-12-01. Each row states the artefact, the route that returns media for
a charged episode, and whether the connector already accepts it.

| provider | artefact | route that hands over charged media | connector today |
|---|---|---|---|
| DramaWave | `oauth_token` + `oauth_secret` (app MMKV, `user_` store) | `/dm-api/drama/info_v2` returns `external_audio_h264_m3u8` for every episode once the session owns them | `dwimport -token/-secret` **exists** |
| GoodShort | account token + uid (VIP flag in `sp.user.member`) | `chapter/load` returns paid media with no grant for `member=true`; non-VIP spends 1 of 5 daily grants | `gsbulk -email/-password` **exists** |
| NetShort | visitor JWT (`/web/auth/visitor_login`) | `user/shortPlay/userBase/unlock_shortPlay_episodeV2` with coins, then `episode/detail_info` returns a signed MP4 | working Node client `scrapers/netshort/tools/netshort-client.mjs`; not ported to Go |
| ReelShort | account token (app API) | **changed 2026-12-02**: the public `/movie/<bookId>` page no longer embeds a playlist for paid chapters, so websource now proves the catalogue only. Paid media needs an entitled app session. | `rsimport` + `rsbulk` (app API). websource still enumerates and serves the free prefix; paid coverage must come from accounts |
| FlickReels | dramafren resolver (no account) | `watch_stream` returns a signed m3u8 (`verify=` token, TTL 56–500 s) | **blocked**: the media host `zshipricf.farsunpteltd.net` answers 403 to every server-side request, even with the resolver's Referer/Origin, and the payload exposes no proxy fallback. Only a rendered browser can read it, which this project rejects |
| ShortMax | unknown (page mentions DRM) | unprobed | not built |
| PineDrama, MoboReels, StarDustTV, FlexTV, DramaNova, Melolo | unknown | unprobed | not built |

## What "unlimited" means per provider

- **DramaWave**: a session that owns the episodes gets every URL from one
  `info_v2` call per title. One VIP/coin account → entire catalogue, one request
  per title. Cheapest ratio of all providers here.
- **GoodShort**: VIP returns paid media without a grant, so `gsbulk` walks every
  indexed paid chapter with no daily cap. Non-VIP is capped at 5/day/account.
- **NetShort**: coins are farmable (≈1,550/day/visitor account), so it is
  unlimited *time*-wise, not per-session.
- **ReelShort**: unlimited per cookie, no spending at all.

## Setup checklist to make this one command per provider

1. `internal/api` (or the provider client) accepts the session artefact:
   - DramaWave: `-token`/`-secret` — done
   - GoodShort: `-token`/`-uid` — done
   - ReelShort: add `-cookie`
   - NetShort: add `-jwt`
2. One harvester shape for all of them:
   `enumerate -> detail -> per-episode media -> verify first segment -> store`.
   `dramawave/cmd/dwharvest` is that shape already; the provider-specific part is
   a single `resolve(id, ep) -> url` function.
3. Verification is non-negotiable: fetch the playlist and one segment, record
   `verified` so a stored URL that later 403s is visible instead of silently
   shipped as playable.

## NetShort Go port — spec (extracted 2026-12-01)

Source of truth: `scrapers/netshort/tools/netshort-client.mjs` (RE'd from
`com.netshort.abroad` 2.4.0, versionCode 253). Nothing here needs a purchase:
visitor_login mints its own JWT and coins are farmable.

```
base           https://netshort.com  +  prefix /prod-web-api
headers        Content-Language: en_US (this was the original blocker)
               OS: 4 · canary: v1 · version: 1.2.0 · encrypt-key: <per-session>
crypto         AES-256-ECB with a hardcoded key + an RSA-2048 pair shipped in the
               web bundle; bodies and responses are encrypted, both reversible
               client-side. The response returns its own encrypt-key header.
auth           POST /web/auth/visitor_login {deviceCode, os:'4'}  -> JWT
identity       GET  /user/account
coins          GET  /user/clock_task/v2 {clockDays:1}            -> check-in
               POST /user/clock_task/receiveExtra                -> +100 x 15/day
unlock         POST /user/shortPlay/userBase/unlock_shortPlay_episodeV2
                    {shortPlayId, shortPlayEpisodeId, cornsNum}   -> isUnlock:true
media          GET  /web/v4/short_play/episode_info              -> signed MP4 (206)
```

Port plan (`cmd/nsimport`, mirroring `dwimport`): `internal/crypto` (AES+RSA),
`internal/api` (visitor login, signed call), then `enumerate -> episode_info ->
verify (206 + ftypisom) -> store`. The coin loop makes it unlimited without any
purchase: ≈1,550 coins/day per throwaway visitor account, 98 coins/episode.

## Explicitly rejected

- Browser/Playwright harvesting (ReelFren, FlickReels media). Slow, breaks on
  clearance expiry, and leans on someone else's account.
- Aggregator routes that stop at the free window (DramaFren + DramaWave: 10 of 62
  measured).

## Measured 2026-12-02

**ReelShort lost its guest-payable web player.** The site moved to a Next.js
build whose book ids are 24 hex characters (`6aee1ac927097a3cbd0efd65`); the old
9-character ids 404. With the new id the series still parses —
`rswebcheck -book 6aee1ac927097a3cbd0efd65` reports 43 episodes, `paidStart=12` —
but every paid chapter now answers `websource: no playlist on page`. The payload
carries a `start_play.play_info` blob for the trailer only, and it is encrypted.

Consequence: ReelShort joins the account-gated providers. The free prefix is
still harvestable without credentials; paid coverage has to come from the app API
with an account, and the connector must not claim `playback='full'` from
websource evidence any more.
