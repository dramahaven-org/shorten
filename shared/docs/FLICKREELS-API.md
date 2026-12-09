# FlickReels first-party API — recon (2026-12-02)

FlickReels is **not** browser-only, and it is not the dramafren proxy either. The
app and its marketing site talk to the same developer's own hosts:

| surface | host | notes |
|---|---|---|
| web API | `https://apiweb.flickreels.net` | plaintext JSON, signed with `sign` header |
| app API | `https://api.farsunpteltd.com` | signed envelope + token, encrypted responses |
| media | `zshipricf.farsunpteltd.net`, `zshipubcf.farsunpteltd.com` | open CDN for covers, `verify=` signed for HLS covers |

Catalogue reads need no account at all: the web API answers `chapterList` with the
full episode list including lock flags. Playback is behind the app surface.

## Web API (built: `internal/webapi`)

Signature, recovered from the Nuxt bundle and confirmed against a captured
request:

```
sign = md5( sorted("k=v" pairs joined by "&") + "&signSalt=nW8GqjbdSYRI" )
headers: sign, Web-System: pc      body: JSON, language_id injected when absent
```

`POST /web/index/getDeepLink` with `{"language_id":"1"}` must produce
`sign: 6426098bcf2917ce81e8e40956df70ab` — that vector is a unit test.

A wrong salt is answered with `{"status_code":-1,"msg":"sign error"}`, so the
check is real. Handlers that exist (anything else answers
`Apps\Web\Controllers\XxxController handler class cannot be loaded` or
`Action 'x' was not found on handler 'y'`):

```
/web/index/getDeepLink          liveness, returns the one-link redirect
/web/playlet/chapterList        {"playlet_id":"13960"} → full episode list
/web/playlet/play               exists, parameters still unknown
/web/article/list, /web/article_category/showList
```

`chapterList` returns `playlet_id, title, cover, status, upload_num,
start_pay_num, list[]` where each chapter is
`{chapter_id, chapter_num, is_lock, chapter_cover, introduce, chapter_title,
duration}`. `start_pay_num` is the first charged episode (9 for `13960`, so
EP.1‑8 are free).

`play` answers `Parameter error` for every parameter set tried so far
(`playlet_id`/`chapter_id` in snake and camel case, with `main_package_id`,
`chapter_num`, `quality`, `free`, …). It is reachable but its body shape is not
known yet; the web front end never calls it (the site deep-links into the app).

Catalogue enumeration: `https://www.flickreels.net/frl_sitemap.xml` indexes 20
per-language shards of ~40k URLs each; drama pages are
`/episodes-list/<slug>-<id>`, and the server-rendered page embeds the same
episode list in its Nuxt payload.

## App API (built: `internal/appapi`)

Envelope recovered from
`com.zhangwan.shortplay.netlib.retrofit.mineinterceptor.BasicParamsInterceptor`:

```
Timestamp  unix seconds as a string
Nonce      32 random [A-Za-z0-9]
Token      session JWT, empty only for /app/login/publicInfo, /app/my/upgrade,
           /app/login/loginWithDeviceId
Sign       hex HMAC-SHA256(key "tsM5SnqFayhX7c2HfRxm", message)
Version    2.4.2.1
User-Agent buildUserAgent() → "MyUserAgent;" + sdk attribute map
```

```
message = params + "_" + timestamp + "_" + nonce + "_" + md5hex(params)
params  = sorted("key" + "_" + value + "_") with the trailing "_" removed
```

The dex calls `pi6.l`, which is an **MD5** helper, not `toLowerCase` — that one
detail is the difference between `sign error` and a valid request.

The interceptor also injects body fields before signing, so every request
carries them: `device_id`, `device_sign`, `os`, `language_id`, `device_brand`,
`device_model`, `device_number`, `apps_flyer_uid`, `googleAdId`, `query`,
`isA…isF`, optional `unique_id` and `countryCode`. `device_sign` is
`hex HMAC-SHA256(key "MyaRfZW5RgafSyC", device_id + "_MyaRfZW5RgafSyC_" + ts)`.

`main_package_id` must be **100**; without it every route answers
`Parameter error` instead of reaching the handler (that was the original
roadblock — the parameter is not documented anywhere in the app).

Observed answers:

```
{}                                  → Parameter error
{"main_package_id":100}             → Need login (status_code 1000)
wrong sign                          → sign error
Token absent                        → Need login
Token invalid                       → token error
```

## Session / token

`/app/login/loginWithDeviceId` with `{"os":"android","main_package_id":100}` on a
real device returns a JWT and a member id, and the app persists it in
`shared_prefs/...USER_CONSTANT`:

```
{"member_id":"80254923","token":"eyJ0eXAiOiJKV1QiLCJhbGciOiJIUzI1NiJ9…
 payload {"iss":"_","aud":"_","iat":1796175349,
          "data":{"member_id":80254923,"package_id":"2","main_package_id":100}}"}
```

From a freshly generated device id the same call returns only
`{device_id, is_bind_account:0, main_package_id:100, member_id:10000003,
package_id:0}` — a registration stub with **no token**. So a token can be minted
by a real install but not (yet) by a synthetic device id; the device-side app is
the reliable source, and root on the test phone makes that a one-liner while the
connector is being finished:

```
adb shell su -c 'grep -o "USER_CONSTANT[^<]*" /data/data/com.zyhwplatform.shortplay/shared_prefs/com.zyhwplatform.shortplay.xml'
```

## Encrypted responses (solved 2026-12-02)

With a real member token, `chapterList` no longer returns plaintext. `data`
becomes `{"bd": "z1.…", "bundle": {boot_k0, boot_k1, boot_k2, boot_k9, boot_k10}}`
and `DecryptInterceptor` opens it for `/app/playlet/{play,chapterList,preload,
forYou,downUrl}` plus the AI routes. Implemented in `internal/sealed`.

A sealed blob is `z1.` + base64(`version(1) || iv(12) || tag(16) || ciphertext`),
AES-256-GCM with a 128-bit tag.

**Key material.** Each `boot_kN` is stored as `boot` + `"~~"` + the *reversed*
base64 of the XORed bytes, so opening one is: strip `boot`, reverse the text,
`-`→`+`, `_`→`/`, `~`→`=`, base64-decode, XOR every byte with
`member_id + boot_k9` cycled. The reversal is a `StringBuilder.reverse()` call
(`ua5.C`) between the prefix and the alphabet fixups; miss it and the bytes look
like noise.

**Payload key.** `sha256(k0 || k2)` — the dex reads a 4-field `kotlin.Triple`
(its fields are `b`, `c`, `d` after R8) and takes `b` and `d`.

**Chapter key.** Each chapter carries `hlf` and `hls_url`. The session key is
`open(hlf, sha256(k0 || k1))`, which must be 32 bytes, and the playlist is
`open(hls_url, sessionKey)`. Note the pair differs from the payload's: `g()`
reads `b` and `c`, `d()`'s payload path reads `b` and `d`.

Verified live:

```
ffplay -token <jwt> -id 13960 -ep 1 -verify
media: https://zshipricf.farsunpteltd.net/playlet-hls/hls_1792050134_1_86375.m3u8?verify=…
playlist: 515 bytes, 8 segments
segment: 64 bytes, magic="G…"        # 0x47, an MPEG-TS sync byte
```

`verify=` tokens carry a TTL (the payload reports `hls_timeout`), so playback
resolves the chapter again rather than caching a URL.
## What was ruled out

- dramafren proxy (`cdn-flickreels.dramafren.org`): resolver works, media 403.
- Browser harvesting: rejected by project policy.
- Web `play`: reachable, body shape unknown; the site never plays.
- Synthetic device login: registers, but issues no token.

## Next steps

1. `cmd/ffimport` — enumerate from the sitemap, then `chapterList` per playlet,
   storing capability from `is_lock` / `is_need_pay` (free chapters carry a
   sealed `hls_url`, locked ones carry an empty one).
2. `cmd/ffapi` — the connector on the shared `/v1/dramas` contract, resolving a
   fresh playlist per playback request because `verify=` expires.
3. Register FlickReels in `shared/cmd/connectors` exactly like NetShort
   (opt-in, loopback 8086), with `FLICKREELS_TOKEN` as the session secret.
4. VIP chapters (`is_vip_episode=1`) need an entitled membership; everything up
   to `start_pay_num` is already playable with a plain member token.