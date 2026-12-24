# Contributing

Issues and pull requests are welcome in English or Arabic.

## Reporting a bug

Include the Barq version, how it is deployed (cPanel with Raad, or OpenResty), what you expected, what happened, and the smallest steps that reproduce it. Remove real domains, addresses and tokens.

## Rules for the code

- All caching decisions live in `engine/`. The Lua in `edge/` only passes requests and applies answers.
- `docs/api.md` is a contract. Change it together with its tests, in the same commit.
- Every package in `engine/internal` has unit tests.
- Redis is only used inside `engine/internal/store`.
- Errors are returned, not logged and dropped. Logs are structured JSON through `slog`.
- Requests with a login cookie are never cached, for any reason.
- A purge never wipes the whole index unless `mode=hard` is explicit.
- A change to `edge/nginx.conf` needs a matching change in `deploy/install.sh`.
- New Go dependencies need a reason written as an ADR in `docs/decisions/`.
- Code comments and most design documents are in Arabic, and identifiers are in English. Comments in English are fine too.

## Running the tests

```bash
make test                    # Go vet and race tests
make -C engine test-redis    # also tests the Redis store, in a throwaway container
make test-php                # PHP SDK
make up && make integration  # OpenResty, engine, Redis and WordPress in Docker
make load                    # small load test
```

Never point `BARQ_TEST_REDIS` at a real Redis. The tests erase the database.

The cPanel path has its own suite, which needs a checkout of Raad:

```bash
RAAD_REPO_DIR=/path/to/raad bash tests/integration/raad/run.sh
```
