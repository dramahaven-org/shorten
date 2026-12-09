# Shorten metadata connector

This isolated provider repository discovers titles from Shorten's own public
SSR pages (`https://shorten.com`) and reads each title's public episode panel.
It indexes title metadata, episode counts and the provider's `is_premium` /
`is_locked` flags. It does not read media IDs, request playback, download video,
create accounts or spend unlocks.

The discovery worker walks public editorial lists and every category linked from
Shorten's homepage. It follows each page's `next_page`, deduplicates titles,
fetches episode metadata with a 350 ms request pause, and retains successful
rows when a later request fails. It retries an incomplete pass after 15 minutes
and schedules clean passes every 12 hours.

The API persists to its own SQLite database and exposes the shared paged
catalogue/detail/episode contract on port `8096`. Playback responds as
unavailable. The live catalogue is provider-owned and can be deployed without
changing any other provider service.

See [`docs/SHORTEN-API.md`](docs/SHORTEN-API.md) for the observed first-party
page shapes and metadata limits.
