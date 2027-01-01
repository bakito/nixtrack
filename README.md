<p align="center"><img src="img/logo.png" alt="nixtrack" width="320"></p>

# nixtrack

Shows where a nixpkgs package is in its update cycle: upstream release, update
queue, bot run, pull request, channels. With a Redis it also keeps what it
fetched across restarts and shows how the queue position moved over time.

Needs Go 1.27 or later. Uses [go-github](https://github.com/google/go-github)
for the GitHub API, [goquery](https://github.com/PuerkitoBio/goquery) to read
the queue and log index pages, and [go-redis](https://github.com/redis/go-redis)
for the optional Redis.

    go run .
    # or
    go build && ./nixtrack -addr 127.0.0.1:8080 -pkg kubexporter

`-pkg` is optional. Without it the page starts empty and waits for a package name.

## Running

The published image is on GitHub Container Registry (GHCR) at
`ghcr.io/bakito/nixtrack`. Pull and run the latest release:

    docker pull ghcr.io/bakito/nixtrack:latest
    docker run --rm -p 8080:8080 -e GITHUB_TOKEN ghcr.io/bakito/nixtrack:latest -addr :8080

Each release is also published with its version tag, such as
`ghcr.io/bakito/nixtrack:v0.1.0`; use a version tag to pin a deployment.
Images are built for `linux/amd64` and `linux/arm64`.

To build the image yourself with [ko](https://ko.build) into the local Docker
daemon:

    task image
    docker run --rm -p 8080:8080 -e GITHUB_TOKEN ghcr.io/bakito/nixtrack:latest -addr :8080

The image runs as the non-root user 65532.

`-addr :8080` is needed in a container, because the default only listens on localhost.

Then open http://127.0.0.1:8080. Other packages: `/?pkg=NAME`. JSON: `/api/status?pkg=NAME`.

Use `-addr :8080` to reach it from other devices. The listen address can also
be set with the `NIXTRACK_ADDR` environment variable; the flag wins when both
are given. Without the login below,
anyone who can reach it can use it, so keep it on a trusted network.

`/api/status` allows each client 30 requests at once and then one every two
seconds; beyond that it answers 429. A client is a GitHub login, or else a
remote address, so behind a reverse proxy all visitors without a GitHub login
share one allowance. The cache in memory holds at most 5000 entries, about 100
packages; it is lost on a restart unless there is a [Redis cache](#redis-cache).

## Configuration

Everything is optional.

| Flag or variable | |
|---|---|
| `-addr`, `NIXTRACK_ADDR` | Listen address, default `127.0.0.1:8080`; the flag wins |
| `-pkg` | Package shown when none is asked for |
| `-health` | Do not serve: check a running nixtrack, see [Health checks](#health-checks) |
| `GITHUB_TOKEN` | Token for the GitHub API, see [below](#login-with-github) |
| `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET`, `GITHUB_REDIRECT_URL` | [Login with GitHub](#login-with-github) |
| `OIDC_*` | [Login (OIDC)](#login-oidc) |
| `NIXTRACK_REDIS_URL` | [Redis cache](#redis-cache) and [queue history](#queue-history) |
| `NIXTRACK_ADMINS` | Who may see the [Redis statistics](#statistics-view) |
| `-open-admin`, `NIXTRACK_OPEN_ADMIN=true` | Without a login: show the [Redis statistics](#statistics-view) to everyone |

## Login with GitHub

Off unless `GITHUB_CLIENT_ID` is set. It adds a "Log in with GitHub" link to
the page. For someone who is logged in, nixtrack reads GitHub with that person's
own token and rate limit instead of `GITHUB_TOKEN`, and GitHub data is cached
for 3 minutes.

When GitHub login is enabled without OIDC, it is required: the page only shows
the login link, and `/api/status` answers 401 until someone logs in. Any GitHub
account can log in, so this keeps anonymous visitors out but does not limit
access to particular people; use the OIDC login for that.

Create an [OAuth app](https://github.com/settings/developers) with the callback
URL below, then set:

| Variable | |
|---|---|
| `GITHUB_CLIENT_ID` | Client ID of the OAuth app |
| `GITHUB_CLIENT_SECRET` | Client secret |
| `GITHUB_REDIRECT_URL` | `https://<your host>/auth/github/callback`; the app's callback URL |

No scopes are requested, so the token can only read public data. It is stored
nowhere but in an encrypted cookie in the user's browser, for 30 days. Fetched
data stays in the cache shared by all visitors; it is all public. If GitHub
stops accepting the token, the login ends; where the login is optional, the
server's own access is used again. Logging out removes the cookie; the authorization itself can be revoked
in the GitHub settings under Applications.

nixtrack itself speaks plain HTTP. Put it behind a TLS-terminating proxy and use
an `https://` redirect URL, which also marks the cookies `Secure`.

`GITHUB_TOKEN` is optional; a token without any scopes is enough. Without one
(and without a GitHub login),
GitHub allows 60 API calls an hour, so GitHub data is cached for 15 minutes
(3 minutes with a token). That covers one or two packages.

## Login (OIDC)

Login is off unless `OIDC_ISSUER` is set. With it, the page and the API need a
login at your OpenID Connect provider (Keycloak, Authentik, Dex, Google, ...).

| Variable | |
|---|---|
| `OIDC_ISSUER` | Issuer URL, e.g. `https://id.example.org/realms/home` |
| `OIDC_CLIENT_ID` | Client ID |
| `OIDC_CLIENT_SECRET` | Client secret; leave empty for a public client |
| `OIDC_REDIRECT_URL` | `https://<your host>/auth/callback`; register the same URL at the provider |
| `OIDC_SCOPES` | Optional extra scopes, separated by spaces; `openid` is always requested |

    docker run --rm -p 8080:8080 -e GITHUB_TOKEN \
      -e OIDC_ISSUER=https://id.example.org/realms/home \
      -e OIDC_CLIENT_ID=nixtrack -e OIDC_CLIENT_SECRET \
      -e OIDC_REDIRECT_URL=https://nixtrack.example.org/auth/callback \
      ghcr.io/bakito/nixtrack -addr :8080

Everyone the provider lets log in to this client gets access: restrict users or
groups at the provider. A session lasts 12 hours and is kept in a signed cookie.
With a client secret, sessions survive restarts; without one they end when
nixtrack restarts. `/auth/logout` ends the session in this browser only, not at
the provider. Without a session, `/api/status` answers 401.

With both logins configured, the OIDC login is required and the GitHub login is
optional.

## Redis cache

Off unless `NIXTRACK_REDIS_URL` is set. With it, everything nixtrack fetches is
also kept in a Redis (or Valkey), so a restart does not fetch it all again and
several replicas share what one of them fetched. That saves GitHub API calls in
both cases.

| Variable | |
|---|---|
| `NIXTRACK_REDIS_URL` | `redis://[USER:PASSWORD@]HOST:PORT[/DB]`, or `rediss://` for TLS |

    docker run --rm -p 8080:8080 -e GITHUB_TOKEN \
      -e NIXTRACK_REDIS_URL=redis://redis.example.org:6379/0 \
      ghcr.io/bakito/nixtrack -addr :8080

The cache in memory stays in front of it, and the Redis is never required: when
it cannot be reached, at the start or later, nixtrack logs a warning, works from
memory and tries the Redis again after 30 seconds.

Each cache entry expires an hour after its cache time, and after 30 days at the
latest; a "not found" expires after a minute. All keys start with `nixtrack:v1:`:

| Key | |
|---|---|
| `nixtrack:v1:<URL>`, `nixtrack:v1:gh:...`, `nixtrack:v1:run:...` | Cache entries: fetched pages, GitHub answers, parsed bot logs |
| `nixtrack:v1:hist:seen` | Packages of the queue history, by when they were last opened |
| `nixtrack:v1:hist:queue:<package>` | Queue positions of one package |
| `nixtrack:v1:hist:slot:<hour>` | Which replica writes the queue history in that hour; expires after two hours |
| `nixtrack:v1:users:seen` | Logged-in users, by when they last searched; see [Searches of logged-in users](#searches-of-logged-in-users) |
| `nixtrack:v1:users:pkgs:<login>:<user>` | Packages one user searched, by when |

What to know with several replicas:

- Replicas do not wait for each other. When an entry runs out, each replica
  that is asked at that moment fetches it once.
- The request limit of `/api/status` is counted per replica.
- GitHub tokens of logged-in users are never written to the Redis, only the
  public data that was fetched.

Whoever can write to the Redis can change what the page shows. Protect it with
a password or keep it on a private network.

### Queue history

With a Redis, nixtrack also records where a package is in the update queue,
and the page shows it as a chart, "Queue position". `/api/status` returns the
same as `queueHistory`.

- A package is recorded from the first time someone opens it, once an hour,
  also while nobody looks. It stops 30 days after it was last opened.
- At most 500 packages are recorded: beyond that, the ones opened longest ago
  are dropped.
- Positions are kept for 90 days. The page gets at most about 600 of them,
  evenly spread.
- With several replicas, one of them writes each hour.
- Stored is which packages were opened and their positions, not who opened
  them.

The chart appears once there are two positions, so about an hour after the
first visit. It also shows the length of the queue, and a gap where the package
was not in the queue. To sample, nixtrack reads the queue page once an hour
while any package is recorded.

### Memory and persistence

nixtrack sets no size limit in the Redis. The cache is bounded by the expiry
only, and the queue page alone is about 5 MB. Which limit fits depends on what
matters:

- Only the cache: `maxmemory` with the `allkeys-lru` policy. The queue history
  may then be evicted like anything else.
- The queue history too: enough memory and `noeviction`, or `volatile-ttl`.
  It also needs persistence (RDB or AOF), or it is lost when the Redis
  restarts. Unlike the cache, it cannot be fetched again.

### Searches of logged-in users

With a Redis and a login, nixtrack also records who searched which package:
for each logged-in user, the packages they opened and when they last did. It
covers both logins:

- the [login with GitHub](#login-with-github), by GitHub login, and
- the [OIDC login](#login-oidc), by `preferred_username`, else by verified
  `email`, else by `sub`. The first two are only there with the matching
  scopes: `OIDC_SCOPES="profile email"`.

Someone who is logged in with both is recorded under both. Only names that
are a package are recorded, and nothing is recorded for visitors without a
login. A user and a search are dropped 90 days after the last one; at most 500
users and 100 packages per user are kept. The admins see the list in the
[statistics view](#statistics-view); tell the people who use your server that
their searches are recorded.

### Statistics view

Off unless `NIXTRACK_ADMINS` is set (or `-open-admin`, see below): names of people, separated by commas or
spaces. It needs the [login with GitHub](#login-with-github) or the
[OIDC login](#login-oidc), as that is where the names come from;
nixtrack does not start with admins and without a login.

    -e NIXTRACK_ADMINS=alice,bob@example.org

A name makes an admin of

- the GitHub login with that name, and
- the OIDC user whose ID token has it as `sub`, `preferred_username` or
  `email`. The address only counts when the provider says it is verified
  (`email_verified`), and the provider only sends the last two with the
  matching scopes: `OIDC_SCOPES="profile email"`.

With both logins configured, each name counts for both, so `alice` is the
GitHub account alice and also the OIDC user alice. Where these could be
different people, or where people can change their own user name at the
provider, name OIDC users by `sub` or address instead.

A server without a login has nobody to name. There, `-open-admin` (or
`NIXTRACK_OPEN_ADMIN=true`) shows the statistics to everyone who can reach the
server, so use it only where that is people you trust. It excludes the rest:
nixtrack does not start with `-open-admin` and a login, or with `-open-admin`
and `NIXTRACK_ADMINS`.

An admin gets a "Stats" link at the top of the page. The view, also at
`/?view=stats`, shows:

- whether the Redis answers, what it is (Redis, Valkey or another server that
  speaks the protocol), its version, uptime and clients,
- memory in use, the limit and what happens when it is full,
- the number of keys and of nixtrack's cache entries,
- lookups found and not found, keys expired and evicted,
- the last save to disk,
- the packages of the queue history, with when they were last opened and how
  many positions are stored,
- the [logged-in users](#searches-of-logged-in-users), with the packages each
  of them searched.

The data is at `/api/stats`. For everyone else, logged in or not, that path
answers 404 and there is no link. Names are compared without regard to case.
They are the ones the login gave, kept in its cookie: up to 30 days for GitHub,
12 hours for OIDC. Someone named by OIDC user name or address may have to log
in again, as sessions from before this version only know the `sub`. Taking a
name out of `NIXTRACK_ADMINS` works at the next start.

## Health checks

Both are answered without a login.

| Path | |
|---|---|
| `/healthz` | 200 and `ok` while nixtrack serves requests: the liveness check |
| `/readyz` | 200 and `{"redis":"off","status":"ok"}`: the readiness check. `redis` is `off`, `up` or `down` |

A Redis that is down does not make nixtrack unready, as it works without it;
`/readyz` only reports it.

The image has no shell and no curl, so nixtrack can ask itself: `nixtrack
-health` requests `/healthz` from the nixtrack listening on `-addr` (or
`NIXTRACK_ADDR`) and exits with 0 or 1. In a compose file:

    healthcheck:
      test: ["CMD", "/ko-app/nixtrack", "-health"]
      interval: 30s
      timeout: 6s

## Development

The [devbox](https://www.jetify.com/devbox) environment has the pinned tools:
Go, [Task](https://taskfile.dev), govulncheck, golangci-lint, ko, zizmor and a
Redis. Enter it with `devbox shell`, or put `devbox run --` in front of a command.

| Task | |
|---|---|
| `task` | Lint, test and build |
| `task lint` | Format and lint the code, audit the workflows |
| `task lint-fix` | Format the code and fix the lint findings that can be fixed automatically |
| `task test` | Run the tests; they need no Redis |
| `task vuln` | Check the code and its dependencies for known vulnerabilities |
| `task build` | Build the `nixtrack` binary |
| `task run -- -pkg kubexporter` | Run the app; Redis only if `NIXTRACK_REDIS_URL` is set |
| `task dev -- -pkg kubexporter` | Run the app with the local Redis, which it starts if needed |
| `task dev REDIS=off -- -pkg kubexporter` | The same without Redis; it is not started |
| `task redis`, `task redis-stop` | Start the local Redis in the background, stop it |
| `task image`, `task image-push` | Build the container image locally, or build and push it |

The local Redis listens on `127.0.0.1:6379`, is configured in
`devbox.d/redis/redis.conf` and keeps its data under `.devbox/`, so the
[queue history](#queue-history) survives between runs. `REDIS=off` does not
stop a Redis that is already running. The Redis tasks use `devbox services`, so
they need the `devbox` command.

The code is `main.go`, which reads the flags and the environment and puts the
parts together, and the packages under `internal/`:

| Package | |
|---|---|
| `track` | Reads where a package is in its update cycle and derives the five stages; queue history and searches |
| `parse` | Parses the queue page, the log index, the bot logs, `package.nix` and `all-packages.nix`; compares versions |
| `cache` | The cache in memory, with the Redis behind it |
| `store` | The Redis: shared cache, queue history, searches of logged-in users, statistics |
| `login` | The login with GitHub, the OIDC login, and who is an admin |
| `web` | The page (`index.html`, `static/`), its API, the health checks, the request limit and the security headers |
| `testsite` | Stands in for the sites nixtrack reads, for the tests |

## Sources

| Data | Source |
|---|---|
| Release, PRs, channel list, version per channel | GitHub REST API |
| Latest builds | Hydra JSON API (`/api/latestbuilds`) |
| Queue, bot logs | Parsed from nixpkgs-update-logs.nixos.org, which has no API |
| Queue position over time | Recorded by nixtrack itself from the queue page, in the Redis |

A package needs a file of its own with a literal `version = "..."`: the one in
`pkgs/by-name`, or the one `pkgs/top-level/all-packages.nix` names with
`callPackage`, also through aliases (`go = go_1_27;`). Packages that are
defined in another way, such as `python3` or those of a package set like
`python3Packages`, are not supported.
The expected run date is the last run plus the queue's cycle time: an estimate.

## Release

Pushing a `v*` tag runs `.github/workflows/release.yml`. It runs the tests,
pushes `ghcr.io/bakito/nixtrack:<tag>` and `:latest`, fails if the image would
run as root, and attaches a build provenance attestation.

    git tag v0.1.0 && git push origin v0.1.0

Verify an image:

    gh attestation verify oci://ghcr.io/bakito/nixtrack:v0.1.0 --repo bakito/nixtrack

Audit the workflow with `task zizmor`.
