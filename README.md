<p align="center"><img src="img/logo.png" alt="nixtrack" width="320"></p>

# nixtrack

Shows where a nixpkgs package is in its update cycle: upstream release, update
queue, bot run, pull request, channels.

Needs Go 1.27 or later. Uses [go-github](https://github.com/google/go-github)
for the GitHub API and [goquery](https://github.com/PuerkitoBio/goquery) to read
the queue and log index pages.

    go run .
    # or
    go build && ./nixtrack -addr 127.0.0.1:8080 -pkg kubexporter

`-pkg` is optional. Without it the page starts empty and waits for a package name.

With [Task](https://taskfile.dev) (included in the devbox environment):
`task lint`, `task test`, `task vuln`, `task build`, `task run -- -pkg kubexporter`.

Container image, built with [ko](https://ko.build) into the local Docker daemon:

    task image
    docker run --rm -p 8080:8080 -e GITHUB_TOKEN ghcr.io/bakito/nixtrack -addr :8080

Released images are on ghcr.io, for `linux/amd64` and `linux/arm64`:

    docker run --rm -p 8080:8080 -e GITHUB_TOKEN ghcr.io/bakito/nixtrack -addr :8080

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
share one allowance. The cache holds at most 5000 entries, about 100 packages.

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

## Login with GitHub

Off unless `GITHUB_CLIENT_ID` is set. It adds a "Log in with GitHub" link to
the page. For someone who is logged in, nixtrack reads GitHub with that person's
own token and rate limit instead of `GITHUB_TOKEN`, and GitHub data is cached
for 3 minutes.

Without the OIDC login, the GitHub login is required: the page only shows the
login link, and `/api/status` answers 401 until someone logs in. Any GitHub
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

With both logins configured, the OIDC login comes first and is the one that
is required; the GitHub login is then optional.

nixtrack itself speaks plain HTTP. Put it behind a TLS-terminating proxy and use
an `https://` redirect URL, which also marks the cookies `Secure`.

`GITHUB_TOKEN` is optional; a token without any scopes is enough. Without one
(and without a GitHub login),
GitHub allows 60 API calls an hour, so GitHub data is cached for 15 minutes
(3 minutes with a token). That covers one or two packages.

## Release

Pushing a `v*` tag runs `.github/workflows/release.yml`. It runs the tests,
pushes `ghcr.io/bakito/nixtrack:<tag>` and `:latest`, fails if the image would
run as root, and attaches a build provenance attestation.

    git tag v0.1.0 && git push origin v0.1.0

Verify an image:

    gh attestation verify oci://ghcr.io/bakito/nixtrack:v0.1.0 --repo bakito/nixtrack

Audit the workflow with `task zizmor`.

## Sources

| Data | Source |
|---|---|
| Release, PRs, channel list, version per channel | GitHub REST API |
| Latest builds | Hydra JSON API (`/api/latestbuilds`) |
| Queue, bot logs | Parsed from nixpkgs-update-logs.nixos.org, which has no API |

Only packages in `pkgs/by-name` with a literal `version = "..."` are supported.
The expected run date is the last run plus the queue's cycle time: an estimate.
