# Standalone server (OpenResty)

This path is for a dedicated Ubuntu 22.04 or 24.04 server that you control. On cPanel, use [Raad](https://github.com/nasaqcloud/raad) instead.

**Status:** covered by automated install and integration tests. The production pilot runs on the cPanel path, so try this one on a test server first.

## Before you start

- PHP-FPM is running and the site already works.
- The server uses systemd and you have root access.
- Go 1.24 or newer is available, on this machine or another one, to build the engine.

The installer adds OpenResty from its official repository, and Redis if it is missing. It does not install PHP-FPM or WordPress.

## Install

```bash
make -C engine build
sudo deploy/install.sh --domain news.example --root /var/www/html
```

With TLS and a redirect from `www`:

```bash
sudo deploy/install.sh --domain news.example --root /var/www/html \
  --ssl-cert /etc/letsencrypt/live/news.example/fullchain.pem \
  --ssl-key /etc/letsencrypt/live/news.example/privkey.pem \
  --redirect-from www.news.example
```

The admin token is printed once. Keep it private. Running the script again updates the binary and the generated files, and leaves `/etc/barq/barq.yaml` alone.

Give Barq its own Redis with `maxmemory-policy noeviction`. If Redis evicts a tag counter, a page you purged can come back. See [ADR-011](decisions/ADR-011-site-isolation.md).

## Check it

```bash
curl -s -o /dev/null -D - https://news.example/ | grep -i x-barq-cache
curl -s -H "Authorization: Bearer $TOKEN" http://127.0.0.1:7070/health
curl -s -H "Authorization: Bearer $TOKEN" 'http://127.0.0.1:7070/stats?history=1h'
```

Request a public page twice. The first answer should be `MISS` and the second `HIT`.

## When something goes wrong

| Problem | Action |
|---|---|
| The cache serves wrong content | `sudo touch /etc/barq/disabled`. Every request goes to PHP without a restart. Remove the file to resume. |
| One page is stale | `POST /purge/url` with `{"urls":["https://news.example/page"]}` |
| The engine is down | OpenResty sends requests to PHP. See `journalctl -u barq-engine`. |
| You want Barq gone | `sudo deploy/install.sh --uninstall`, and add `--purge` to delete its data and settings too. |

## Monitoring

`deploy/prometheus/` has an example scrape config and alert rules, and `deploy/grafana/barq.json` is a ready dashboard.
