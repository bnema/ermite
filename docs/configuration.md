# Configuration

`ermite serve` reads its settings from the environment.

## Required

| Variable | Notes |
|---|---|
| `ERMITE_DATA_DIR` | absolute path of the data root |
| `ERMITE_PUBLIC_URL` | `http(s)` base URL, no path |
| `ERMITE_ADMIN_TOKEN` | at least 32 characters; the root credential |

```sh
export ERMITE_DATA_DIR=/var/lib/ermite
export ERMITE_PUBLIC_URL=https://git.example.com
export ERMITE_ADMIN_TOKEN=$(head -c 32 /dev/urandom | base64)
ermite serve
```

## Server

| Variable | Default | Notes |
|---|---|---|
| `ERMITE_ADDR` | `:7341` | listen address |
| `ERMITE_PPROF_ADDR` | unset (off) | loopback `host:port` (e.g. `127.0.0.1:6060`) serving `/debug/pprof/`; only `localhost` or a loopback IP is accepted |
| `ERMITE_TRUSTED_PROXIES` | empty | comma-separated CIDRs of your TLS proxy, so login rate limits see the real client (`X-Forwarded-For`). The entry `self` stands for this host's own addresses (see [trusted proxies](#trusted-proxies)) |
| `ERMITE_OWNER` | `owner` | owner login: web header, passkey name, and `<owner>` in CI (`github.repository`). Same rules as repository names |
| `ERMITE_SOURCE_URL` | `$ERMITE_PUBLIC_URL/ermite` | link to the source (AGPL) |
| `ERMITE_VIDEO_HOSTS` | `github.com,user-images.githubusercontent.com,private-user-images.githubusercontent.com,github-production-user-asset-6210df.s3.amazonaws.com` | comma-separated exact external video hostnames, replacing the defaults; no URLs, wildcards or ports. The S3 host receives GitHub user-attachment redirects. |
| `ERMITE_ROBOTS_TXT_FILE` | empty | file served as `/robots.txt` instead of the default, read once at startup. A missing, unreadable, empty or over 500 KiB file stops startup. See below |
| `ERMITE_LOG_LEVEL` | `info` | `trace`, `debug`, `info`, `warn`, `error` |
| `ERMITE_LOG_FORMAT` | `json` | `json` or `console` |
| `ERMITE_ANON_RATE_LIMIT` | `2` | sustained requests per second per client without a valid credential, from one request per hour (`0.0002777777777777778`) to `10000`; `0` turns the limit off. See below |
| `ERMITE_ANON_RATE_BURST` | `60` | requests such a client may make at once, `1` to `100000` |
| `ERMITE_ANON_WATCH_MAX` | `4` | concurrent anonymous event streams per client, `0` to `16`; `0` turns this cap off |

### Anonymous rate limit

Requests without a valid token, Git password or web session share one token bucket per client: an IPv4 address or an IPv6 /64, taken from `X-Forwarded-For` only behind `ERMITE_TRUSTED_PROXIES`. Over the limit, the server answers `429 Too Many Requests` with `Retry-After`, and logs one warning per client per minute with the number of refused requests, without the client address.

- Valid tokens and sessions bypass the request-rate limit. Runner and job-artifact RPCs that use machine secrets, and the CI OIDC token endpoint, bypass the request-rate limit when they carry a bearer credential and validate it themselves.
- A request counts as one failed authentication if a credential it carries is checked and found invalid, even if the request is admitted. Store errors and unchecked credentials do not count.
- GET and HEAD requests to `/-/health`, `/-/static/` and `/robots.txt` are exempt from the request-rate limit.
- The defaults leave room for a person browsing and for `git clone` (two or three requests), and hold a crawler to 2 requests per second.

Anonymous `EventService/Watch` RPCs and `GET /-/events` streams share one concurrent-stream cap per client, independent of the request-rate limit. At the cap, RPCs return `resource_exhausted` and web streams get HTTP 429 with `Retry-After`. General stream limits also apply to authenticated streams; they return HTTP 503 for web streams, rather than the anonymous cap’s 429.

### Trusted proxies

ermite reads the client address from `X-Forwarded-For` only when the TCP peer is in `ERMITE_TRUSTED_PROXIES`: the right-most entry that is not itself a trusted proxy. The proxy must append the address it saw, never pass the client's header on.

`self` expands once, at startup, to the addresses of this host's interfaces that are up, loopback included, link-local excluded. Use it when the proxy connects from inside ermite's network namespace, as rootless Podman port forwarding does: other containers on the network keep their own address and stay untrusted. Every process that can connect from one of these addresses can then choose its client address, so do not use `self` on a host that runs untrusted local processes. An address change needs a restart.

### `/robots.txt`

The default lets crawlers index the home page, repository summaries, issues, merge requests and releases. It keeps them off the views with no end or a high cost: files, directories, raw files, commits, history, compare, refs, merge request file diffs, the query variants of a merge request page (`?view=`, `?from=`, `?on=`), CI, release downloads, Git transfers and everything under `/-/` except static assets. It also asks for `Crawl-delay: 5`. Fetch `/robots.txt` on your instance to see it.

`robots.txt` is a reserved repository name, so no repository hides the file. It is served with `Cache-Control: public, max-age=3600`.

## Git

| Variable | Default | Notes |
|---|---|---|
| `ERMITE_GIT` | `git` | git 2.45 or newer |
| `ERMITE_GIT_READER` | `ermite-git` | `ermite-git` reads with the [ermite-git](https://github.com/bnema/ermite-git) library where it is faster, and falls back to `git`. `cli` uses `git` for every read: set it and restart if a read looks wrong |
| `ERMITE_COMMITTER_NAME` | `ermite` | committer of squash and merge commits |
| `ERMITE_COMMITTER_EMAIL` | `ermite@<public host>` | committer email of squash and merge commits |

## CI

| Variable | Default | Notes |
|---|---|---|
| `ERMITE_SECRETS_KEY` | empty | 32 random bytes in base64. Encrypts CI secrets and the OIDC key. See below |
| `ERMITE_MIRROR_ACCEPT_NEW_HOST_KEYS` | `false` | Set `1`/`true` to opt in to SSH trust-on-first-use (`StrictHostKeyChecking=accept-new`) for mirror pushes; by default host keys must be pre-seeded in `<data dir>/mirror_known_hosts` (`StrictHostKeyChecking=yes`) |
| `ERMITE_CI_LOG_RETENTION` | `90d` | how long runs, jobs, checks and logs are kept. `Nd` or a Go duration (`720h`), at least `1h` |
| `ERMITE_CI_POLL_TIMEOUT` | `50s` | how long a runner's `FetchJob` call is held when no job is queued, `1s` to `55s`. Keep it below your proxy's response timeout (`25s` behind a proxy that cuts at 30 s) |
| `ERMITE_RUNNER_PRIORITY_WINDOW` | `90s` | how long a finished `FetchJob` poll counts toward priority; open polls count, job heartbeats do not (positive duration) |
| `ERMITE_RUNNER_PRIORITY_GRACE` | `30s` | how long a ready job can wait for an eligible, recently polling higher-priority runner (positive duration, less than the 24h CI queue timeout). A runner whose assigned and running jobs fill the job slots it reports (1 if it reports none) does not block lower-priority runners |
| `ERMITE_CI_ARTIFACTS` | `1` | `0` turns artifacts off |
| `ERMITE_CI_ARTIFACT_RETENTION` | `90d` | default and maximum `retention-days`, at least one day |
| `ERMITE_CI_ARTIFACT_QUOTA` | `10GiB` | artifact space per repository, uploads in progress included. Bytes or `KiB`, `MiB`, `GiB`, `TiB` |
| `ERMITE_CI_ARTIFACT_MAX` | `5GiB` | size of one artifact |

## Bernard

| Variable | Default | Notes |
|---|---|---|
| `ERMITE_DEPS_ENABLED` | `1` | `0` turns Bernard's dependency checks off |
| `ERMITE_DEPS_CHECK_AT` | `0 6 * * *` | Bernard checks dependencies daily at 06:00 UTC by default; a five-field cron expression, evaluated in UTC |
| `ERMITE_DEPS_COOLDOWN` | `72h` | Bernard waits this long after a release before proposing it. Go duration, above zero |
| `ERMITE_DEPS_SNOOZE` | `168h` | Bernard stays quiet this long about an update that was declined. Go duration, above zero |
| `ERMITE_DEPS_JOB_TIMEOUT` | `10m` | time budget of a dependency run once a runner has it: the `timeout-minutes` of its job, rounded up to the minute. The wait for a runner is CI's 24 hours. Go duration, above zero |
| `ERMITE_DEPS_RUNNER_LABEL` | `ubuntu-latest` | runner label Bernard's dependency jobs ask for, not empty |
| `ERMITE_DEPS_CONCURRENCY` | `1` | dependency runs at once across all repositories; at least 1 |
| `ERMITE_DEPS_AUTO_OPEN` | `1` | `0` stops Bernard from opening the base merge requests by itself, whatever each repository's setting |
| `ERMITE_DEPS_AUTO_OPEN_AT` | `0 6 * * 1` | Automatic base MR opening windows: Mondays at 06:00 UTC by default; five-field cron in UTC. Used at the next repository check; see [Automatic merge requests](bernard.md#automatic-merge-requests) |

### `ERMITE_SECRETS_KEY`

```sh
head -c 32 /dev/urandom | base64
```

- Store it like the admin token.
- Without it, `ermite secret set` fails, jobs get no secrets and OIDC is off. Variables and environments still work.
- The server refuses to start with a different key than the one the secrets were sealed with.
- Keep the same key when upgrading to schema 18 so startup can [bind CI secrets to repository IDs](storage.md#ci-secrets).
- Losing the key loses every secret. A backup without the key reveals none.

## Blob storage, releases and attachments

| Variable | Default | Notes |
|---|---|---|
| `ERMITE_S3_BUCKET` | empty | selects S3 when nonempty; otherwise disk under `$ERMITE_DATA_DIR/blobs` |
| `ERMITE_S3_ENDPOINT` | empty | http(s) endpoint; empty uses AWS region resolution; no credentials, path, query or fragment |
| `ERMITE_S3_REGION` | empty | required with a bucket, including custom endpoints |
| `ERMITE_S3_ACCESS_KEY_ID` | empty | explicit key, required with a bucket |
| `ERMITE_S3_SECRET_ACCESS_KEY` | empty | explicit secret, required with a bucket |
| `ERMITE_S3_FORCE_PATH_STYLE` | `0` | `0`/`1` or `false`/`true`; `1` for MinIO without wildcard DNS |
| `ERMITE_S3_PREFIX` | empty | ASCII key prefix, normalized to a trailing `/`; no empty, `.` or `..` segments |
| `ERMITE_RELEASE_ASSET_MAX` | `2GiB` | one release asset |
| `ERMITE_RELEASE_ASSETS_MAX` | `1000` | positive integer, per release |
| `ERMITE_RELEASE_QUOTA` | `20GiB` | per repository, including uploads in progress |
| `ERMITE_ATTACHMENT_MAX` | `10MiB` | per image attachment; an upload must finish within 10 minutes |
| `ERMITE_ATTACHMENT_QUOTA` | `500MiB` | per repository, including uploads in progress |

Sizes accept bytes or `KiB`, `MiB`, `GiB`, `TiB`, from 1 MiB to 1 PiB.
See [storage](storage.md) for AWS, Scaleway, R2, MinIO, permissions and backups,
and [releases](releases.md) for publishing.

### Secret files

`ERMITE_ADMIN_TOKEN`, `ERMITE_SECRETS_KEY`, `ERMITE_S3_ACCESS_KEY_ID` and
`ERMITE_S3_SECRET_ACCESS_KEY` each support a `_FILE` variant, for example
`ERMITE_ADMIN_TOKEN_FILE=/run/secrets/admin-token`. Set either the direct value
or its file, never both. Files are read once at startup; trailing CR/LF is
removed. Empty or unreadable files fail validation. Secret contents and file
paths are not included in file-resolution errors. No AWS credential chain is used.

Rotating `ERMITE_ADMIN_TOKEN` does not end the web sessions it opened; run
`ermite web logout --all` afterwards.

## Runtime files

The hook socket and scripts git calls on each push live in `$ERMITE_DATA_DIR/run/`. The socket path must stay under about 100 bytes, so keep `ERMITE_DATA_DIR` short.

## Storage schema

Each release that changes how ermite stores its data raises the storage schema; [storage](storage.md) describes the migrations. Once a build has run on your data, an older ermite refuses to start. To downgrade, restore the backup taken before the upgrade.

## README media

Trusted Markdown renders video images (`![label](clip.mp4)`, also `.webm`, `.mov`,
`.m4v` and `.ogv`) as native players. Repository-relative destinations use the raw
route of the viewed ref; external HTTP(S) destinations require an
`ERMITE_VIDEO_HOSTS` host. A standalone link or autolink to an allowed host
renders as a player only when its path has a supported video extension or is an
extensionless GitHub `github.com/user-attachments/assets/<id>` URL. Repository,
issue and other ordinary URLs stay links.
PNG, JPEG, GIF and WebP images of the same repository (`![label](docs/shot.png)`)
load from the raw route of the viewed ref in Markdown files and run summaries.
There, one raw HTML form centres such an image, alone between blank lines
(`alt` and `width`, in pixels, are optional):
`<p align="center"><img src="docs/logo.png" alt="Logo" width="96"></p>`.
All other raw HTML is dropped.
An image or video alone in its paragraph or list item shows a caption under it:
its title (`![alt](shot.png "Caption")`), else its alternative text when that
has three words or more and is not a file name. A centred image with a `width`
below 400 has no caption.
Other images, SVG and remote ones included, show their alt text; other links keep the existing link policy.
Untrusted public issue Markdown never loads videos.
Raw video types are detected by bytes, not extensions. Seeking supports single
byte ranges; it streams and discards the preceding bytes, so small clips work
best. Multipart ranges are ignored.
