# Changelog

Notable changes to the Letterboxd watch-provider plugin. Versions follow
`version` in `manifest.json`; each release is tagged `v<version>`.

## 1.0.4 — 2026-12-26

No one needs to connect again. The first sync reads all ratings and diary
entries once.

- A play is logged in the diary once even when Silo sends it in two calls at the
  same time. Both could add an entry, and the plugin cannot remove one.
- Corrected the texts about old plays. Connecting an account again and turning
  diary logging on before the first sync has finished can log what you watched
  in between; let that sync finish first.
- After a profile connects another Letterboxd account, its ratings and diary are
  read whole at once. Older entries could take up to a week to appear.
- Lists of more than 1,000 pages, a watchlist of about 28,000 films, no longer
  fail.
- A film page that is gone counts as missing also when FlareSolverr loads it,
  instead of as a changed layout that fails the sync.
- `lbcheck` takes its test changes back when a step fails halfway. Its `-debug`
  flag is gone.
- Removed duplicate code, tests, and release checks.

## 1.0.3 — 2026-12-23

Fixes from a security review. No sign of any of these being exploited, and no
one needs to connect again.

- Error messages, which are logged, no longer quote what a server sent. A
  malformed `Set-Cookie` header from Letterboxd could put the session cookie in
  Silo's log, and a broken page could write megabytes to it.
- Next-page links are followed only on the member's own pages. A compromised
  FlareSolverr service could send a request with the member's cookie to any
  Letterboxd address. Servers without FlareSolverr were not affected.
- An account's cookies are forgotten 30 minutes after the connection was
  opened. Since 1.0.2 they stayed in memory until the plugin stopped, even
  after the account was disconnected.
- A list read stops after 100,000 entries, the most Silo accepts, so an endless
  list cannot use up the server's memory.
- `lbcheck -debug` hides a value that its size limit cuts off.
- Corrected `SECURITY.md`, the README, and the setup text: Silo stores the
  cookie encrypted but not the username.

## 1.0.2 — 2026-12-23

- Watchlists of more than about 2,900 films no longer load every page on every
  sync. The saved copy of such a list was too large for Silo to store.
- A change to the watchlist no longer reads the whole list again: the read
  stops once the newest pages and the last full read account for every film.
  The daily full read stays.
- Calls for an account share one connection and CSRF cookie, which saves a page
  load for each batch of changes sent to Letterboxd.
- Saved film lookups that expire together are refreshed 20 per read instead of
  all in one sync.
- Simplified the film cache, account state, and list paging.

## 1.0.1 — 2026-12-13

- Validated IMDb film-page links with `url.Parse` host and subdomain-label
  checks instead of an unanchored regex, rejecting lookalike and malformed
  hosts (resolving the CodeQL alert).
- Guarded self-closing `<tr class="diary-entry-row"/>` tokens in
  `parseDiaryPage` and tightened `sameOrigin` userinfo comparison for
  credentialed FlareSolverr redirects.
- Deduplicated bounded response reads, redirect validation, slug checks, and
  FlareSolverr test setup, and tightened `TestCommittedIndex` to require
  `bundle_url`.
- Fixed a release `guard` `SIGPIPE` bug, enforced strict SemVer 2.0.0 tag
  validation, aligned the CI and release Go toolchain with `go.mod` and
  `GOTOOLCHAIN=local`, and switched workflows to `ubuntu-latest`.

## 1.0.0 — 2026-12-13

First stable release.

- Signed release binaries with Sigstore build provenance (`plugin.sigstore.json`)
  and advertised `bundle_url` in `index.json` so Silo verifies release
  provenance on install.
- Built with Go 1.27.5 and updated dependencies (`silo-plugin-sdk` v0.40.0,
  `google.golang.org/grpc` v1.86.0, `golang.org/x/net` v0.65.0,
  `golang.org/x/crypto` v0.61.0, `golang.org/x/sys` v0.51.0,
  `golang.org/x/text` v0.45.0), resolving Go standard library and `x/net`
  security advisories.
- Confined release index generation file access with `os.OpenRoot`, enforced
  fail-closed response size limits, same-origin FlareSolverr redirects, and
  credential-free transport errors, and added HTML parser fuzz tests, security
  regression tests, and bounds-checked `int32` conversions.
- Hardened CI and release workflows with `govulncheck`, `golangci-lint` v2
  configuration, `actionlint`, `zizmor`, reproducible release build
  verification, Dependabot, and isolated Sigstore-verified release publishing
  (`guard` → `build` → `attest` → `release`).

## 0.5.4 — 2026-12-10

- Refusal probes during `ApplyEvents` now load their CSRF cookie from the
  refused film's page instead of the front page (falling back to the front page
  only if that film page returns 404), and skip the probe when another write in
  the same batch already succeeded.
- A `403` on any page of a ratings or diary read now asks for a new cookie,
  matching watchlist reads.
- Member-edited diary entries are forgotten once detected so later Silo ratings
  do not re-fetch them, and replacing or dropping a newer rewatch entry can no
  longer fall back to an earlier viewing's entry.
- Film cache, watchlist snapshot, and account state reads and writes now run
  without holding in-memory locks across host RPCs, with single-pass shard
  flushing, generation-guarded eviction, and direct `byLID` external-ID lookups
  that cannot desync on trim.
- Pop-on-checkout random page tokens replace stateful token checkout so
  concurrent calls, replays, or another account's token guess cannot race on or
  evict an active list read.
- Simplified `letterboxd/` and `provider/` (`Client.ListPage`, unified HTTP
  status handling, zero-allocation HTML attribute scanning, flattened
  `Provider`, and black-box `provider_test` coverage).

## 0.5.3 — 2026-12-10

- Active page tokens are checked out exclusively, so concurrent requests with
  the same token cannot race on an in-flight list read.
- Known `letterboxd:<lid>` keys keep their cached film slugs and UIDs past the
  180-day refresh lifetime, so writes keep loading CSRF cookies from film
  pages instead of falling back to the front page.
- A `403` while checking a day's diary page before logging a play now verifies
  whether the cookie is still accepted and asks to reconnect if it died,
  instead of reporting a permission error.
- A `403` on a later page of a multi-page private watchlist now asks for a new
  cookie instead of failing with a permission error.
- The film cache loads its shards lazily on the first film lookup, avoiding
  unnecessary instance-state reads on expired page tokens or rejected events.
- Consolidated `provider/` and `letterboxd/` modules (write pipeline and diary
  export, session auth, per-list read policies, and direct/FlareSolverr
  response handling) and expanded black-box test coverage for `letterboxd`.

## 0.5.2 — 2026-11-19

- Releases include binaries for FreeBSD amd64 and FreeBSD arm64.

## 0.5.1 — 2026-11-19

- Diary entries are dated in the Silo server's `TZ` even when its container
  has no time zone data; before, they were silently dated in UTC.
- Connecting checks only the username field on Letterboxd's settings page, so
  a username that equals another field's value, such as the language code
  `en`, no longer passes for a cookie signed in as someone else.
- A FlareSolverr service that stops answering times out instead of stalling
  the sync.
- When the film cache trims old films, it also drops their TMDB and IMDb ids.
- `cmd/lbcheck` checks that the cookie is signed in as the username, as
  connecting does.
- Builds against `silo-plugin-sdk` v0.35.0 with Go 1.27.4 and updated
  `tls-client`, `grpc`, and `x/net`.

## 0.5.0 — 2026-11-18

- Ratings sync both ways for movies. Letterboxd's half stars map exactly to
  Silo's 1-to-10 scale. A rating made in Silo is sent once the profile has
  finished the film, because rating a film on Letterboxd marks it watched.
- Rating reads are complete snapshots checked against the count Letterboxd
  reports, like watchlist reads, and fail rather than return a partial list.
- When a rating differs on both sides, including on the first sync,
  Letterboxd's is kept: ratings Silo already had never overwrite Letterboxd's.
- `cmd/lbcheck` reads the ratings, and `-rate` rates one film, reads it back,
  and removes the rating.
- Diary entries come into Silo as plays. With the new connection setting **Log
  plays in the Letterboxd diary**, off by default, movies finished in Silo are
  logged in the diary, dated in the server's time zone, marked as a rewatch
  when the diary already has an earlier entry for the film, and with the
  rating: the film's rating on Letterboxd when the play is logged, and a
  rating given or removed in Silo within a week afterwards. Entries changed by
  the member are left alone. Plays from more than a day before the plugin
  first sees one to log are skipped, and a film already logged that day is not
  logged again.
- `cmd/lbcheck` reads the diary, and `-log` logs one film for today, rates the
  entry, reads it back, and deletes it again.
- Ratings and diary reads keep a cursor, so a sync reads only the newest pages.
  A full ratings read, which shows removed ratings, runs once a day, and a full
  diary read once a week.
- `cmd/lbcheck -rerate` changes an older rating and sets it back, to check the
  order the short ratings reads rely on.
- An unchanged watchlist is read with one page request instead of all of
  them: when the first page and the entry count match the last full read,
  that read is served. A full read still runs once a day.
- A write loads the film's page for its CSRF cookie instead of the front
  page, which Cloudflare challenges far more often.
- Password sign-in is gone. Connections made with a password before 0.4.0
  stop working and must be connected again with a cookie; Cloudflare already
  blocked the sign-in page they relied on. `cmd/lbcheck` no longer takes
  `LETTERBOXD_PASSWORD`.
- A new plugin setting, **FlareSolverr URL**, loads challenged ratings,
  diary, and film pages through a FlareSolverr service, for a server whose IP
  address Cloudflare keeps challenging. It is empty by default, and the
  service never gets a cookie.

## 0.4.0 — 2026-11-09

- New connections use the browser's `letterboxd.user` cookie instead of a
  password, because a Cloudflare challenge now blocks the sign-in page. The
  username is still required, and an email address no longer works in its place.
- A new connection is accepted only if the cookie is signed in as the given
  username.
- When Letterboxd stops accepting the cookie, Silo asks for a new one.
- The client refuses a redirect that leaves letterboxd.com or HTTPS.
- Connections made with a password keep working until they are reconnected.
- `cmd/lbcheck` takes `LETTERBOXD_COOKIE`.

## 0.3.1 — 2026-11-09

- Fixes known vulnerabilities by building with Go 1.26.10 and updating `grpc`,
  `x/net`, `x/crypto`, `x/text`, `brotli`, `klauspost/compress`, and `circl`.
- Builds against `silo-plugin-sdk` v0.32.1.
- Install from a plugin repository: `index.json` lists each platform binary
  with its SHA-256, so Silo installs the right binary and offers updates.
  Releases generate it and publish it on `main`.
- Releases run the CI checks first, use actions pinned to commit SHAs, and only
  publish from a tag that matches `manifest.json`.
- An end-to-end test calls the plugin over gRPC the way Silo does, and the
  manifest test runs the same bootstrap as the plugin.
- Added `SECURITY.md` and `CODEOWNERS`.

## 0.3.0 — 2026-10-09

First public release.

- Two-way watchlist sync with Letterboxd, movies only, in Letterboxd's order.
- Sign-in with username or email and password; sessions renew themselves.
- Complete-snapshot reads with an entry-count check, so a failed or short read
  never removes films from Silo.
- Film-to-ID cache in the plugin's instance state.
- Sync warnings for skipped TV entries, films without a TMDB or IMDb link, and
  films served from saved IDs.
- Built against `silo-plugin-sdk` v0.24.0, with the manifest presentation
  block, AGPL-3.0-only license, CI, and tag-driven releases.
