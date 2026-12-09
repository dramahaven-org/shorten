# Shorten public catalogue (observed 2026-12-09)

## First-party discovery

- `GET https://shorten.com/` is the English homepage. Next.js Flight data
  contains public title cards and category links.
- Public editorial lists include `/trending`, `/most-listed`, `/most-searched`,
  `/new-releases`, `/exclusive`, `/dubbed`, and `/editors-picks`.
- The homepage links to public `/category/{slug}` lists. List pages embed a
  `data.series` array and `pagination.next_page`; page sizes observed were five.
  Discovery follows each list until `next_page` is null or repeats the current
  page number (Shorten's terminal-page form), then deduplicates by the title's
  canonical slug.
- `GET https://shorten.com/series/{slug}` embeds public title and episode
  metadata in its own server-rendered page. The episode rows include `number`,
  `type`, `duration`, `is_premium` and `is_locked`. Teasers are excluded from
  episode counts; numbered published episodes are checked against the embedded
  episode total.
- Example: `her-touch-his-forbidden-power` exposed 16 numbered episodes with
  both free and premium rows. The provider's episode flags are preserved as
  entitlement metadata. They are not treated as proof of third-party playback.

The parser intentionally ignores `hls_video_id`, subtitle URLs and all media
fields in the SSR response. It never calls `https://api.shorten.watch/api`,
which returned 401 without a bearer token, and does not request playback routes.
No Shorten credentials are required for the public SSR pages.

## Limits

Shorten does not expose a public total-title count in the observed page data.
The connector reports the number of unique slugs reached across the available
editorial and category lists as `indexedTotal`; it does not claim that this is
the provider's entire internal catalogue. When a list or title page fails, the
discovery state is incomplete and prior stored records remain available.

Episode `is_premium` and `is_locked` are provider-reported entitlement flags.
Playback is not integrated, so a recorded entitlement is not a live playback
verification.
