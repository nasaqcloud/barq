# Changelog

Barq is in beta. The configuration file and the admin API may still change between 0.x releases, and changes are listed here.

## 0.12.2-beta (2026-12-25)

Fixes the cPanel package. The engine code did not change.

- The engine log on cPanel servers is now rotated. `/var/log/barq/engine.log` was owned by root, so log rotation failed every night and the file kept growing. Updating also corrects existing installs. Standalone servers were not affected.

## 0.12.1-beta (2026-12-24)

First release with public source code.

- Built with Go 1.27.5, which fixes known vulnerabilities in the Go standard library, including some in the HTTP server and reverse proxy that Barq uses. Updating is recommended.
- The brotli library is updated to 1.2.7.

## 0.12.0-beta (2026-12-23)

- Sites on one server are isolated from each other: visitor traffic can use a Unix socket, each site has its own origin proof, and each site has its own purge token.
- `GET /rules` no longer returns secrets.
- HTTP and HTTPS copies of a page use different cache keys.
- A page whose `Vary` names a header that is not part of the key is not stored. `key.ignore_vary` lists exceptions.
- When Redis is full under `noeviction`, the engine removes the oldest pages and purging keeps working.

Existing configuration keeps working. On cPanel, Raad 3.2.0 or newer turns the isolation on.

## 0.11.2-beta (2026-12-22)

- Slow requests with no older copy to fall back on are no longer cut off after 5 seconds.
- Mobile detection matches WordPress `wp_is_mobile()`.
- WooCommerce session cookies bypass the cache by default.

## 0.11.1-beta (2026-12-21)

Security and correctness fixes:

- Background refreshes no longer follow redirects, which could send internal headers to another host.
- A login cookie in a second `Cookie` header is now detected.
- Purging more than 200 tags in one request no longer drops the rest silently.
- An origin response that breaks off midway is no longer presented as complete, and its lock is released.

## 0.11.0-beta (2026-12-20)

- First public beta, as a package for Raad.
- Background refreshes keep the original protocol, so refreshed HTTPS pages do not contain `http://` links.
- When the origin stops allowing a page to be cached, the old copy is removed.
