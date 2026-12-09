# Triaging a provider 403 or 502

A 502 from our gateway means *the connector* could not answer. It is not the
provider's verdict, and it is not a signal to start changing egress, device
profiles or versions. Work down this list; each step is cheaper than the next
and eliminates a whole class of causes.

## 1. Read the pair of log lines, not the status code

```sh
docker logs dramahaven-connectors-1 --since 15m | grep -E 'upstream request failed|cooldown'
```

The first line is the real error (`chapterv2/list: http 403 … Reference #18`,
`http 404`, `bootstrap: …`), the second is our breaker reacting. A 403 from
Akamai and a 403 from the origin look identical in the browser and have
nothing in common.

## 2. Is the provider's own app working from the same network?

If the app plays while our client is denied, **egress is not the cause**. Do not
test proxies, VPNs or other networks. (2026-12-03: the modded 7.2.0 app played
every episode from the same home IP that our client was getting 403 from, and
an earlier note in this repo blamed the address' reputation for a day.)

## 3. Does the block depend on the session shape?

The same endpoint, same headers, same TLS profile, two sessions:

```sh
cd scrapers/dramabox
go run ./cmd/dbxraw -endpoint chapterv2/list -book <book>            # guest shape
go run ./cmd/dbxraw -endpoint chapterv2/list -book <book> \
  -token <tn> -uid <uid> -mbid <book>                                # member shape
```

On 2026-12-03 that was the whole answer: guest `200`, member `403`, over the
same connection and ClientHello. The edge was reading the `tn`/`userid` pair,
not the fingerprint.

## 4. Only then compare headers, TLS and versions

`dbxraw` replays one signed request with a controllable header set, order and
tls-client profile, so a single header can be varied without touching the
connector. Two tells:

- `403` → `接口鉴权不合法` after adding a header means that header is part of the
  string the app signs. It is not the edge relaxing; the request is now
  rejected at the origin.
- A tampered `sn` also answers `接口鉴权不合法`, never 403 — so a 403 is never a
  signature failure.

## 5. Write down what you learned, with the falsifier

The useful record is three lines: the failing request shape, the passing request
shape, and the measurement that rules out the popular theory. Without that,
the next person re-runs the same wrong experiments. See the provider sections
in [PROVIDER-STATUS.md](PROVIDER-STATUS.md) for the format.

## Rules that follow

- **Never conclude "provider is dead" or "catalogue-only" from a 403.** That
  sentence was in this repo on 2026-12-03 while the app was working.
- **One upstream shape with no fallback makes one header change a full outage.**
  Keep the media cache warm or keep a second source; the 2026-12-03 outage hit
  free episodes because there was nothing behind the mobile API.
- **A working app is the reference implementation.** Capture it
  (`dramabox-frida-kit`) instead of guessing at headers, and capture startup
  *and* a playback session.
- **Measure before enabling volume.** The discovery sweep that preceded the
  incident walked ~58,000 ids per pass through the same endpoint playback uses.
