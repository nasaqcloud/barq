# ⚡ Barq

**A page cache that knows which pages to refresh.** Free and open source, by [Nasaq](https://nasaqcloud.com).

[العربية](README.ar.md) · [API](docs/api.md) · [Changelog](CHANGELOG.md) · [Security](SECURITY.md)

[![CI](https://github.com/nasaqcloud/barq/actions/workflows/ci.yml/badge.svg)](https://github.com/nasaqcloud/barq/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
![Status: beta](https://img.shields.io/badge/status-beta-orange.svg)

Barq is a cache engine written in Go for news sites and other sites that publish all day. Your site labels each page with tags such as `post:123` or `home`. When you edit that post, you purge the tag, and every page that shows the post is refreshed. The rest of the cache stays warm.

> **Barq is in beta.** Try it on one site first. The configuration and API may change before 1.0.

## What it does

- **Purges by tag, URL or site.** A purge marks pages as outdated instead of deleting files, so it stays fast when thousands of pages share a tag.
- **Serves the old copy while the new one is built.** Visitors do not wait for PHP on a refresh.
- **Sends one request to PHP when many visitors ask for the same expired page.**
- **Keeps pages available when PHP fails**, if a recent copy exists.
- **Caches dynamic parts separately**, such as a view counter inside a cached article.
- **Keeps sites apart** on a shared server, with a purge token per site.

Barq does not cache requests with a login, cart or comment cookie, responses that set a cookie, or responses marked `private` or `no-store`.

## Install on cPanel

[![Install Raad and Barq with one command](https://img.shields.io/badge/%F0%9F%91%87_Copy_this_command-installs_Raad_and_Barq-dc2626?style=for-the-badge&labelColor=dc2626)](https://nasaqcloud.com/barq/?lang=en#install)

```bash
curl -sSL https://nasaqcloud.com/downloads/raad/raad.sh | bash && raad barq install
```

Run it as root on a cPanel/WHM server on x86_64. [Raad](https://github.com/nasaqcloud/raad) is our free WHM plugin that puts Nginx in front of Apache and manages Barq. Your sites are served as before until you finish these steps.

**Already have Raad 3.2.0 or newer?** Run `raad barq install`, or open **WHM → Plugins → Raad → Cache** and press **Install Barq**.

Then, in the Raad panel:

1. In **Web Server**, choose **Nginx + Apache**. Then turn on Barq in the web server settings and save.
2. In **Cache**, press **Install / update the engine**.
3. In the Barq card on the same tab, turn on one site. Other sites keep working as before.

More on the [Barq product page](https://nasaqcloud.com/barq/?lang=en). Check the result:

```bash
raad barq status
curl -s -o /dev/null -D - https://example.com/ | grep -i x-barq-cache
```

The first request to a public page shows `MISS` and the next one shows `HIT`.

To stop caching at once, without a restart, run `touch /etc/barq/disabled`. To remove Barq, turn it off for your sites and run `raad barq remove`.

For a dedicated Ubuntu server without cPanel, see [Standalone server](docs/standalone.md).

## Connect your site

| Your site | How pages are purged |
|---|---|
| WordPress, free | Raad Cache Helper, included with Raad, purges the affected pages when you publish or edit |
| WordPress, paid | [Nasaq Cache](https://nasaqcloud.com/elmimar-cache/) sends tags, purges by tag and shows statistics |
| Other PHP | The [PHP SDK](php-sdk/src/Barq.php) in this repository |
| Anything else | Send the `X-Barq-Tags` and `X-Barq-TTL` headers and call the [admin API](docs/api.md) |

With no integration, pages are refreshed when their time runs out.

```php
use Barq\Barq;

Barq::configure('http://127.0.0.1:7070', $token);

Barq::tags('post:123', 'home');   // while rendering the page
Barq::purge('post:123');          // after an edit
```

## Try it locally

This starts OpenResty, the engine, Redis and WordPress in Docker on port 8180. The first start takes a minute or two.

```bash
git clone https://github.com/nasaqcloud/barq.git
cd barq
make up
curl -s -o /dev/null -D - http://localhost:8180/barq-fixtures/page.php | grep -i x-barq-cache   # MISS
curl -s -o /dev/null -D - http://localhost:8180/barq-fixtures/page.php | grep -i x-barq-cache   # HIT
make down
```

## How it fits together

```mermaid
flowchart LR
    V[Visitor] --> N[Nginx]
    N --> B[Barq engine]
    B -->|MISS or refresh| A[Apache or PHP-FPM]
    B --- S[(Redis index<br/>pages on disk)]
    W[Your site] -->|purge by tag| B
```

If the engine stops, Nginx sends visitors straight to your site.

## Limits

- No built-in CDN, image optimisation or TLS. Nginx handles TLS.
- The ready-made package is for x86_64 Linux. Other architectures need a build from source.
- The Barq settings screens are part of Raad and Nasaq Cache. The engine has an API and no interface of its own.
- Most design documents and code comments are in Arabic.
- Speed depends on your site, so we do not publish a single number. Run `make load` to measure on your own machine.

## Documentation

- [Admin API and header contract](docs/api.md)
- [Architecture](docs/architecture.md) and [design document](docs/SPEC.md)
- [The cPanel path](docs/serve.md)
- [Design decisions](docs/decisions/)
- [Contributing](CONTRIBUTING.md)

## License

[MIT](LICENSE). The release binary includes the libraries listed in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
