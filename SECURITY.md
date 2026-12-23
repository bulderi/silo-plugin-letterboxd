# Security policy

## Supported versions

Only the latest release receives fixes. Update through the plugin repository
in Silo, or upload the latest release binary.

## Reporting a vulnerability

Report security problems privately through
[GitHub's private vulnerability reporting](https://github.com/bulderi/silo-plugin-letterboxd/security/advisories/new),
not in a public issue. Include the plugin version, the Silo version, and the
steps to reproduce. Never include real Letterboxd passwords, session cookies, or
CSRF tokens; replace them with placeholders.

## What the plugin handles

- **Credentials.** Silo stores each connection's cookies encrypted and passes
  them to the plugin with each call. The plugin keeps them in memory for up to
  30 minutes so that the next call can reuse the connection. The
  `letterboxd.user` cookie gives full access to the account. The plugin never
  writes the cookies to logs or error messages.
- **Usernames.** Silo stores the Letterboxd username unencrypted, and the
  plugin's log lines name it.
- **Logs.** Log lines identify films and name the Letterboxd addresses that
  failed. They leave out page contents and what a broken answer said, except for
  up to 200 characters of an error message from FlareSolverr.
- **Network access.** The plugin talks only to `letterboxd.com`, unless an
  administrator sets a FlareSolverr service in the plugin's settings. It then
  also sends that service the addresses of challenged public pages, which can
  contain the username, but never cookies. The plugin trusts the pages the
  service returns, so use only one you run yourself.
- **Stored data.** The plugin's own instance state holds a cache of public film
  identifiers (Letterboxd film IDs and address, TMDB and IMDb IDs, title, year)
  and, per Letterboxd account, the last full watchlist read, when diary logging
  started, and the latest diary entries the plugin logged. It holds no cookies.
  Silo encrypts instance state at rest. The data stays when an account is
  disconnected and goes when the plugin is uninstalled.

A problem in any of these, such as a credential reaching a log line or a
request going to another host, is a security issue.
