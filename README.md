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
`task lint`, `task test`, `task build`, `task run -- -pkg kubexporter`.

Container image, built with [ko](https://ko.build) into the local Docker daemon:

    task image
    docker run --rm -p 8080:8080 -e GITHUB_TOKEN ghcr.io/bakito/nixtrack -addr :8080

Released images are on ghcr.io, for `linux/amd64` and `linux/arm64`:

    docker run --rm -p 8080:8080 -e GITHUB_TOKEN ghcr.io/bakito/nixtrack -addr :8080

The image runs as the non-root user 65532.

`-addr :8080` is needed in a container, because the default only listens on localhost.

Then open http://127.0.0.1:8080. Other packages: `/?pkg=NAME`. JSON: `/api/status?pkg=NAME`.

Use `-addr :8080` to reach it from other devices. There is no login, so keep it
on a trusted network.

`GITHUB_TOKEN` is optional; a token without any scopes is enough. Without one,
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
