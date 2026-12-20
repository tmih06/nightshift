# Build toolchain upgrades and build speed

Research note for the local build, test, image, deploy, and CI toolchain.
All versions were checked against primary sources on 2026-12-20. Where a
version or behavior could not be confirmed from a primary source, this note
says so explicitly.

**Follow-up applied on 2026-12-20:** `images/t3code/Dockerfile` now uses Bun
1.5 (`oven/bun:1.5-slim`) to install from the pinned pnpm lockfile and runs
the `apps/web` build with `bun --bun`; `apps/desktop` is excluded from the
custom web/server build and its references are removed from the web Vite
config by `web/t3code-patches/0007-*`. The T3 Node/pnpm pin rows below record
the upstream submodule's constraints, which still apply to the workspace
manifests and server runtime. nightshiftd now serves the built bundle on its
own origin.

## 1. Summary and top recommendations

Ranked by impact-to-effort.

1. **Stop installing every gate tool in every CI job** (low effort, high
   impact). `make quality-tools` compiles golangci-lint, govulncheck, deadcode,
   benchstat, and gremlins from source, and the benchmark job and mutation job
   both call it even though they use only benchstat or gremlins respectively
   (`.github/workflows/quality-gate.yml`, `.github/workflows/quality-scheduled.yml`,
   `Makefile` `quality-tools`). Split the target per tool (for example
   `make quality-tools TOOLS=benchstat`) and add a version stamp so local
   reruns skip `go install` when the binary already matches.
2. **Fix the gremlins pin and update the other gate tools** (low effort).
   `github.com/go-gremlins/gremlins@v0.6.0` has an official warning that its
   tag was moved and `go install` fails checksum verification when fetched
   from GitHub; its own release notes say to use v0.7.0 or later. The latest
   is v0.9.2 (2026-12-17), which needs Go 1.27 to build (this repo has
   1.27.5). Safe source-pin updates are also available for golangci-lint
   v2.16.0, govulncheck v1.11.0, deadcode v0.54.0, and benchstat
   `v0.0.0-20261209194708-331cfee220ce`.
3. **Fix container image drift and pin the bases** (low effort/medium).
   `gcr.io/distroless/static-debian12:nonroot` is deprecated according to the
   distroless README; switch to the current `static-debian13:nonroot`.
   `nginx:alpine` currently resolves to mainline 1.31.11, not stable 1.30.9.
   `images/nightshiftd/Dockerfile` downloads `stable.txt` at build time, so it
   built kubectl v1.38.0 today while the documented cluster is kind v1.34.0;
   that is outside Kubernetes' supported one-minor kubectl skew. Pin kubectl
   explicitly to the cluster's minor line. Pin kind node images by digest.
4. **Add Docker layer caching to CI and cut duplicated base builds** (medium
   effort, high impact). `.github/workflows/ci.yml` builds `images/base`
   separately in every agent matrix job (7 agents) and again in the e2e job,
   and neither CI nor `images.yml` uses buildx `cache-from`/`cache-to`. Add
   GHA or registry cache scopes. Cache mounts alone do not help ephemeral CI
   runners: Docker documents that cache mount contents are not exported by
   `--cache-to` and not restored by `--cache-from`.
5. **Keep the T3 Node/pnpm pins and make its dependency layer cacheable**
   (medium effort). The pinned T3 commit's `package.json` declares exact
   `engines.node` `26.14.0` and `packageManager` `pnpm@12.26.0`; hold both
   until the submodule pin and patches are updated. Corepack is not an option
   in Node 26 because Node stopped distributing it in v25.0.0. Change
   `images/t3code/Dockerfile` to copy dependency manifests, patches, and
   lockfile before `pnpm install`/`pnpm fetch`, and use buildx bake (or one
   build graph) so the server and browser targets share the `build` stage.
6. **Tighten the Go Dockerfiles** (medium effort). All four Go builds already
   use `-trimpath`, `-ldflags="-s -w"`, `CGO_ENABLED=0`, and a
   `/root/.cache/go-build` mount, which are good practices. Add a shared
   `/go/pkg/mod` cache mount to `go mod download` and the build, and add
   `--platform=$BUILDPLATFORM` to the auth, egress, and nightshiftd build
   stages (agent already has it). Do not add it blindly to the T3/Node build
   stage because pnpm installs target-architecture native packages.
7. **Make lint/security tooling reproducible and current** (low effort).
   Pin the unpinned versions in `Makefile` and `.github/workflows/ci.yml`
   (shellcheck, yamllint, markdownlint-cli2, actionlint), bump Semgrep from
   1.180.0 to 1.190.0 and jscpd from 5.4.3 to 5.4.4, and update the Docker
   GitHub Actions majors after checking runner requirements.
8. **Treat the race test as the gate bottleneck** (medium/high effort).
   `docs/quality-discovery.md` measured `go test -race` at 564.4s versus
   125.9s without race, with `internal/zenocto/tui/prview` alone taking 538s.
   Spreading packages across CI jobs cannot shorten a single-package critical
   path; investigate that package's tests or restructure the CI gate instead
   of adding more matrix fan-out. Remove duplicated `go test`/`go vet` work
   between `ci.yml` and `quality-gate.yml`, and check whether the
   `pull_request_review` trigger should rerun the full gate without a new
   commit.

## 2. Version upgrade matrix

Access date for all checks: 2026-12-20.

### Go and Go tools

| Component | Current pin in repo | Latest stable verified | Recommendation | Reason |
| --- | --- | --- | --- | --- |
| Go toolchain | `go 1.27.5` in `go.mod`; `golang:1.27-bookworm` in four Dockerfiles | Go 1.27.5, released 2026-12-08 ([Go release history](https://go.dev/doc/devel/release), [download JSON](https://go.dev/dl/?mode=json)) | Hold (already latest); optionally pin Docker tag to `golang:1.27.5-bookworm` or digest | Go 1.27.5 is the current stable release and includes security fixes. Docker Hub currently shows `golang:1.27-bookworm` with the same digest as `golang:1.27.5-bookworm` (`sha256:d5451473...`, updated 2026-12-19), so the floating tag is not stale today but will move silently on the next patch. |
| golangci-lint | `v2.15.0` (`Makefile`) | `v2.16.0`, released 2026-12-09 ([release](https://github.com/golangci/golangci-lint/releases/tag/v2.16.0), [CHANGELOG](https://github.com/golangci/golangci-lint/blob/v2.16.0/CHANGELOG.md)) | Safe upgrade | v2.16.0's `go.mod` requires Go 1.26.0, satisfied by 1.27.5. It updates several linters (`depguard`, `errchkjson`, `exhaustive`, `gosec`, `predeclared`, `unparam`) and fixes cache/fact handling. Run `make gate` after bumping because linter updates can surface new findings. |
| govulncheck | `golang.org/x/vuln/cmd/govulncheck@v1.10.0` (`Makefile`) | `v1.11.0`, module published 2026-12-10 ([Go module proxy](https://proxy.golang.org/golang.org/x/vuln/@latest), [tag](https://github.com/golang/vuln/releases/tag/v1.11.0)) | Safe upgrade | Minor module update ("go.mod: update golang.org/x dependencies"). Build it with the module's Go toolchain as `quality-tools` already does. |
| deadcode | `golang.org/x/tools/cmd/deadcode@v0.53.0` (`Makefile`) | `v0.54.0`, module published 2026-12-09 ([Go module proxy](https://proxy.golang.org/golang.org/x/tools/@latest), [tag](https://github.com/golang/tools/releases/tag/v0.54.0)) | Safe upgrade | Next monthly x/tools release. Keep building it with `GOTOOLCHAIN=go1.27.5`; `docs/quality-discovery.md` records that deadcode built with an older Go reports false type errors. |
| benchstat | `golang.org/x/perf/cmd/benchstat@v0.0.0-20261117185222-4febdb082b2c` (`Makefile`) | Pseudo-version `v0.0.0-20261209194708-331cfee220ce`, published 2026-12-09 ([Go module proxy](https://proxy.golang.org/golang.org/x/perf/@latest)) | Optional safe upgrade; low priority | The proxy returns a pseudo-version rather than a tagged release (`@v/list` had no tagged versions). Only the non-blocking benchmark job needs it; updating avoids bit-rot but has no correctness urgency. |
| gremlins | `github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0` (`Makefile`) | `v0.9.2`, released 2026-12-17 ([release](https://github.com/go-gremlins/gremlins/releases/tag/v0.9.2), [proxy](https://proxy.golang.org/github.com/go-gremlins/gremlins/@latest)) | Safe upgrade; fixes a known bad install | The v0.7.0 release notes say the v0.6.0 tag was moved after release, so `go install ...@v0.6.0` fails checksum verification when fetched from GitHub directly, and "Use v0.7.0." v0.7.0 requires Go 1.27 to build, satisfied by 1.27.5. Behavior changes worth verifying in the scheduled mutation job: threshold flags now take effect (v0.7.0), unknown `.gremlins.yaml` keys fail (v0.8.0), and v0.8.0 changes mutant execution/test selection; the repo has no `.gremlins.yaml`. v0.9.2 fixes the `-o /dev/stdout` regression and adds signing. |

### Node, pnpm, and T3 Code

| Component | Current pin in repo | Latest stable verified | Recommendation | Reason |
| --- | --- | --- | --- | --- |
| Node 24 (base image) | `node:24-trixie-slim` (`images/base/Dockerfile`) | Node 24.24.0 released 2026-12-07 ([Node dist index](https://nodejs.org/dist/index.json)); Docker Hub `node:24-trixie-slim` updated 2026-12-19 | Hold major 24; optional patch pin to `node:24.24.0-trixie-slim` | The floating tag currently has the same digest as `node:24.24.0-trixie-slim` (`sha256:fc3d17e5...`), so it already tracks the latest Node 24 patch. Node 24 is Maintenance LTS ("Krypton", maintenance since 2026-10-20, end 2028-04-30; [release schedule](https://raw.githubusercontent.com/nodejs/Release/main/schedule.json)). Moving base to Node 26 is a major jump requiring sandbox-agent verification. |
| Node 26 (T3 build) | `node:26.14.0-trixie` (`images/t3code/Dockerfile`) | Node 26.15.1 released 2026-12-17 ([Node dist index](https://nodejs.org/dist/index.json)); `node:26.15.1-trixie` exists on Docker Hub for amd64/arm64 | Hold 26.14.0 until T3 updates; needs upstream verification | Pinned T3 submodule commit `eea44362815f5ac1d73ce6b3c3a524e70619cba3` declares exact `"node": "26.14.0"` in `engines` (`web/t3code/package.json`, verified with `git -C web/t3code show HEAD:package.json`). Node 26 is Active LTS ("Lithium", LTS since 2026-10-28). Do not edit the submodule; a Node upgrade requires a T3 pin/patch refresh. |
| pnpm | `pnpm@12.26.0` installed by npm in `images/t3code/Dockerfile` | pnpm 12.30.1, published 2026-12-17 ([npm registry](https://registry.npmjs.org/pnpm/12.30.1), [release](https://github.com/pnpm/pnpm/releases/tag/v12.30.1)) | Hold 12.26.0 with the T3 pin | T3's `package.json` declares `"packageManager": "pnpm@12.26.0"`. pnpm's `packageManager` docs say that when a command runs with a different version pnpm switches to the pinned version; `pmOnFail` defaults to `download` ([pnpm package.json](https://pnpm.io/package_json#packagemanager), [CLI settings](https://pnpm.io/settings/cli#pmonfail)). Installing 12.30.1 globally would therefore not change the version T3 actually runs and could trigger an in-build download of 12.26.0. Both versions require Node >=18 ([npm metadata](https://registry.npmjs.org/pnpm/12.26.0)). |

### Container base images

| Component | Current pin in repo | Latest stable verified | Recommendation | Reason |
| --- | --- | --- | --- | --- |
| Golang builder image | `golang:1.27-bookworm` (`images/agent`, `images/auth`, `images/egress`, `images/nightshiftd`) | Go 1.27.5; tag currently equals `golang:1.27.5-bookworm` (`sha256:d5451473...`, updated 2026-12-19; [Docker Hub tag](https://hub.docker.com/v2/repositories/library/golang/tags/1.27-bookworm)) | Hold; optionally pin `1.27.5-bookworm` | Matches current Go stable. `golang:1.27.5-trixie` also exists (`sha256:9e90ede8...`), but switching Debian release is a separate base change; Go builds are static and cross-compiled, so there is no forcing need. |
| Debian runtime | `debian:bookworm-slim` (`images/nightshiftd/Dockerfile`) | Debian 13 "trixie" 13.8, released 2026-11-21; bookworm 12.15 (2026-07-11), LTS until 2028-06-30 ([Debian releases](https://www.debian.org/releases/), [bookworm](https://www.debian.org/releases/bookworm/)) | Hold; trixie migration needs verification | Bookworm is superseded but still in LTS until 2028. Moving to `trixie-slim` is a major OS jump for the runtime tools (`gh`, `curl`, `jq`, `openssh-client`, `openssl`, kubectl); test separately rather than bundling with a speed change. |
| Distroless runtime | `gcr.io/distroless/static-debian12:nonroot` (`images/auth`, `images/egress`) | Current supported tag is `gcr.io/distroless/static-debian13:nonroot` ([distroless README](https://github.com/GoogleContainerTools/distroless#what-images-are-available)) | Safe upgrade/needs smoke test | The distroless README currently documents only Debian 13 images and says "Any other tags are considered deprecated and are no longer updated." `static-debian12:nonroot` still exists in the registry, but is deprecated; `static-debian13` lists `nonroot` and supports amd64/arm64/arm/s390x/ppc64le/riscv64. Both auth and egress are static Go binaries, so the base swap is low-risk after running them. |
| Nginx runtime | `nginx:alpine` (`images/t3code/Dockerfile`) | nginx stable 1.30.9, mainline 1.31.11 ([nginx download](https://nginx.org/en/download.html)); `nginx:alpine` digest matches `nginx:1.31.11-alpine`, `nginx:stable-alpine` matches `nginx:1.30.9-alpine` | Needs decision/verification; pin explicitly | `nginx:alpine` is currently mainline, not stable. Choose `nginx:1.30.9-alpine` if stable is wanted, or `nginx:1.31.11-alpine` to preserve current behavior; pinning stops silent branch changes. The image only serves static files and the repo's custom config, so a smoke test is enough. |
| Local base image | `nightshift-base:local` (built from `images/base/Dockerfile`) | No upstream version (local artifact) | Keep building from current `images/base` | Used as default `BASE_IMAGE` for `images/agent` and as the runtime stage for `nightshift-t3:phase1`. Rebuild it when `images/base` changes; it tracks Node 24 and Herdr 0.1.21 as pinned in the Dockerfile. |

### Local cluster tooling

| Component | Current pin in repo | Latest stable verified | Recommendation | Reason |
| --- | --- | --- | --- | --- |
| kind CLI | `v0.30.0` (`docs/t3code-session.md`, `.github/workflows/ci.yml`; local checkout has v0.30.0) | `v0.33.0`, released 2026-08-26 ([release](https://github.com/kubernetes-sigs/kind/releases/tag/v0.33.0), [kind install docs](https://kind.sigs.k8s.io/docs/user/quick-start/)) | Safe upgrade with explicit node image; needs verification | v0.33.0 defaults to Kubernetes 1.37.0 and documents critical dependency updates. `ci.yml` runs `kind create cluster --name agent-sandbox` without `--image`, so bumping kind alone would silently move the cluster from 1.34 to 1.37. Pin `--image` to the intended digest either way. |
| kind node image | `kindest/node:v1.34.0` (`docs/t3code-session.md`; CI relies on kind's default) | Prebuilt for v0.33.0: v1.37.0 (default), v1.36.4, v1.35.8, v1.34.11 ([kind v0.33.0 release notes](https://github.com/kubernetes-sigs/kind/releases/tag/v0.33.0)) | Safe patch to `v1.34.11@sha256:44e222ee2132dab25ff87301682f89eb82c7880ea3a1bf543bfe9708fd08d67d`; major upgrade to 1.37 planned separately | For the 1.34 line, v1.34.11 is the latest kind-published patch. The release notes say images support amd64 and arm64, must match the host platform, and "You must use the `@sha256` digest" to guarantee an image built for that release. No kindest/node v1.38.0 exists yet (Docker Hub returned 404 on 2026-12-20). |
| kubectl | `v1.34.0` in `docs/t3code-session.md` (local checkout v1.34.0); CI uses runner's unpinned kubectl; `images/nightshiftd/Dockerfile` resolves `stable.txt` at build time | Latest stable `v1.38.0` ([dl.k8s.io](https://dl.k8s.io/release/stable.txt)); latest 1.34 patch `v1.34.13` ([stable-1.34](https://dl.k8s.io/release/stable-1.34.txt)); latest 1.37 patch `v1.37.4` ([stable-1.37](https://dl.k8s.io/release/stable-1.37.txt)) | Pin to cluster minor; do not jump to 1.38 against a 1.34 cluster | Kubernetes supports kubectl within one minor version (older or newer) of kube-apiserver ([version skew policy](https://kubernetes.io/releases/version-skew-policy/)). Use v1.34.13 while the cluster is 1.34.x; after moving the cluster to 1.37, v1.37.4 or v1.38.0 is within skew. Pin `KUBECTL_VERSION` in the nightshiftd Dockerfile and install a matching kubectl in CI. |
| agent-sandbox manifests | `v1.0.11` (`ci.yml`, `docs/t3code-session.md`) | `v1.0.15`, released 2026-12-17 ([release](https://github.com/kubernetes-sigs/agent-sandbox/releases/tag/v1.0.15)) | Needs verification before upgrade | Used by the e2e job and docs. I did not verify Kubernetes 1.37 compatibility or release-note breaking changes for v1.0.15; treat separately from a cluster upgrade. |

### CI, lint, and security tooling

| Component | Current pin in repo | Latest stable verified | Recommendation | Reason |
| --- | --- | --- | --- | --- |
| actions/checkout | `@v7` | `v7.0.1`, released 2026-07-20 ([release](https://github.com/actions/checkout/releases/tag/v7.0.1)) | Already current major; optionally pin `v7.0.1` or SHA | `@v7` floats to the latest 7.x tag; no version bump needed. Pinning a SHA is a supply-chain choice, not an upgrade requirement. |
| actions/setup-go | `@v7` | `v7.1.0`, released 2026-11-17 ([release](https://github.com/actions/setup-go/releases/tag/v7.1.0)) | Already current major; add `cache-dependency-path: go.sum` | `@v7` already resolves to current major. Caching is on by default, but the default key hashes `go.mod`; `go.sum` changes alone can miss cache invalidation ([README](https://github.com/actions/setup-go/blob/v7/README.md#caching)). `go-version-file: go.mod` uses the exact patch because `go 1.27.5` specifies one ([advanced usage](https://github.com/actions/setup-go/blob/v7/docs/advanced-usage.md#using-the-go-version-file-input)). |
| docker/build-push-action | `@v6` | `v7.4.0`, released 2026-09-15 ([release](https://github.com/docker/build-push-action/releases/tag/v7.4.0)) | Needs verification/upgrade (major) | v7.0.0 moved to Node 24 runtime, requiring Actions Runner v2.327.1 or later, removed deprecated `DOCKER_BUILD_NO_SUMMARY`/`DOCKER_BUILD_EXPORT_RETENTION_DAYS` envs and legacy summary tooling, and switched to ESM. GitHub-hosted `ubuntu-latest` satisfies the runner requirement; verify self-hosted runners if any and then upgrade from v6.19.2. |
| docker/login-action | `@v3` | `v4.8.0`, released 2026-11-05 ([release](https://github.com/docker/login-action/releases/tag/v4.8.0)) | Needs verification/upgrade (major) | v4.0.0 requires Node 24 runtime/Actions Runner v2.327.1+; otherwise same GHCR login usage. Upgrade alongside the other Docker actions. |
| docker/setup-buildx-action | `@v3` | `v4.4.1`, released 2026-09-16 ([release](https://github.com/docker/setup-buildx-action/releases/tag/v4.4.1)) | Needs verification/upgrade (major) | v4.0.0 requires Node 24 runtime and removed deprecated inputs/outputs. Current workflows use none of the removed inputs (just `uses:`), so upgrade is straightforward after runner check. |
| docker/setup-qemu-action | `@v3` | `v4.4.0`, released 2026-09-15 ([release](https://github.com/docker/setup-qemu-action/releases/tag/v4.4.0)) | Needs verification/upgrade (major) | v4.0.0 requires Node 24 runtime/Actions Runner v2.327.1+; no other breaking change listed. |
| shellcheck | Unpinned; `make lint` calls `shellcheck` from PATH, CI relies on runner image | `v0.12.0`, released 2026-12-03 ([release](https://github.com/koalaman/shellcheck/releases/tag/v0.12.0)) | Pin in CI/local lint | The workflow never installs shellcheck, so its version follows the GitHub runner image and local PATH; this is not reproducible. Install the pinned official binary with checksum in the lint job and document the local requirement. |
| yamllint | `pipx run yamllint` (unpinned, `Makefile`) | `1.38.0`, released 2026-01-13 ([release](https://github.com/adrienverge/yamllint/releases/tag/v1.38.0), [PyPI](https://pypi.org/project/yamllint/)) | Pin `yamllint==1.38.0` | `pipx run` resolves the latest release on every fresh run; pin the specifier to match the repo's other pinned tools. |
| markdownlint-cli2 | `npx --yes markdownlint-cli2` (unpinned, `Makefile`) | `0.25.0`, published 2026-12-18 ([npm](https://registry.npmjs.org/markdownlint-cli2/0.25.0)) | Pin `markdownlint-cli2@0.25.0`; needs Node >=22 | Unpinned `npx` makes `make lint` fetch whatever latest exists; 0.25.0 requires Node >=22 (the Node 24 base/local tools satisfy it). |
| jscpd | `JSCPD_VERSION=5.4.3` (`scripts/quality/gate`) | `5.4.4`, released 2026-12-17 ([release](https://github.com/kucherenko/jscpd/releases/tag/v5.4.4)) | Safe patch upgrade | Node >=18 required. `scripts/quality/gate` still runs it through `npx --yes jscpd@$JSCPD_VERSION`, so pin refresh is a one-line change. |
| Semgrep | `1.180.0` in `.github/workflows/quality-gate.yml` | `1.190.0`, published 2026-12-17 ([PyPI](https://pypi.org/project/semgrep/), [release](https://github.com/semgrep/semgrep/releases/tag/v1.190.0)) | Safe upgrade after running gate | Requires Python >=3.10. Only the workflow pins it; local `make gate-full` expects `semgrep` on PATH and `make quality-tools` does not install it (see local-dev findings). Run the Semgrep fixture test and full scan before merging. |
| actionlint | Unpinned download script from `main` in `.github/workflows/ci.yml` | `v1.7.12`, released 2026-03-30 ([release](https://github.com/rhysd/actionlint/releases/tag/v1.7.12)); download script currently defaults to 1.7.12 | Pin version and checksum | `download-actionlint.bash` accepts a version argument (for example `1.7.12`) and fetches a binary; fetching the script itself from `main` is also unpinned. The script's default version is updated manually on release. |
| actions/cache (if added) | Not used | `v6.1.0` ([release](https://github.com/actions/cache/releases/tag/v6.1.0)) | Optional; use if caching `.tools/bin`/pipx | Useful for caching compiled gate tools and Python virtualenvs; respect GitHub's cache size/eviction limits. |

## 3. Build-speed findings mapped to repo files

### Docker builds

**CI has no external build cache and rebuilds the base image many times.**
`.github/workflows/ci.yml` has a matrix over the seven agents in
`images/agent/agents`, and each matrix job runs
`docker build -t nightshift-base:local images/base` before building its agent
image. The `e2e` job builds `images/base` and `images/agent` again. The
publish workflow `.github/workflows/images.yml` uses `docker/build-push-action`
for multi-platform base and agent images but configures no `cache-from` or
`cache-to`. On fresh GitHub-hosted runners, every job starts with an empty
local Docker cache, so the base apt/Herdr layers repeat per job.

- Primary docs: Docker's cache optimization guide recommends external caches
  for ephemeral CI builders ("build minutes are precious") and says
  `--cache-to` exports cache while `--cache-from` imports it
  ([Optimize cache usage](https://docs.docker.com/build/cache/optimize/)).
  The GitHub Actions cache backend is recommended inside GitHub Actions within
  GitHub's cache size/usage limits, supports a `scope` so multiple images do
  not overwrite each other's cache (default scope is `buildkit`), and supports
  `mode=min|max` ([GHA cache backend](https://docs.docker.com/build/cache/backends/gha/)).
  `docker/build-push-action` exposes these as `cache-from` and `cache-to`
  ([action inputs](https://github.com/docker/build-push-action/blob/v7/README.md)).
- Suggested concrete change: use buildx for the CI/e2e image steps and add
  `cache-from: type=gha,scope=base` / `cache-to: type=gha,scope=base,mode=max`
  for the base build, with distinct scopes for agent builds and the e2e image.
  In `images.yml`, add cache scopes for the base job and per-agent matrix jobs.
  For very large multi-arch images, `type=registry` cache is an alternative to
  GHA's cache capacity. A base job that publishes/populates the cache before
  the matrix starts is better than 7 independent cold builds.

**Cache mounts do not travel through CI cache export.** The Dockerfile
reference states: "Cache mounts are stored in the builder's local storage. They
are not included in exported build cache (`--cache-to`), and are not restored
by `--cache-from`"
([RUN --mount=type=cache](https://docs.docker.com/reference/dockerfile/#run---mounttypecache)).
The repo already uses a pnpm store cache mount in `images/t3code/Dockerfile`
and Go build cache mounts in all four Go Dockerfiles; these speed local
incremental builds, but CI still needs external layer cache. For apt steps
(`images/base/Dockerfile`, `images/nightshiftd/Dockerfile`,
`images/t3code/Dockerfile` final stage), add
`--mount=type=cache,target=/var/cache/apt,sharing=locked` and
`--mount=type=cache,target=/var/lib/apt,sharing=locked`; `locked` serializes
concurrent writers per the Dockerfile reference. This helps when a layer is
invalidated locally or on a persistent builder, not across ephemeral CI
runners by itself.

**T3 dependency layer is invalidated by any source change.**
`images/t3code/Dockerfile` does `COPY . .` before
`RUN --mount=type=cache,target=/root/.local/share/pnpm/store pnpm --filter ... install --frozen-lockfile`.
The cache mount avoids re-downloading tarballs, but editing any T3 source or
patch invalidates the copy layer and re-runs install/linking. Docker's cache
guide specifically calls out splitting package manifests from source so
dependency layers survive source edits
([Order your layers](https://docs.docker.com/build/cache/optimize/)). pnpm's
`fetch` command is designed for Docker builds: it fetches from the lockfile
without requiring package manifests, does not update the lockfile, uses the
lockfile's resolution settings, and downloads a pinned pnpm version into the
store if the project pin differs from the running pnpm; filtered fetch still
needs workspace manifests to match the filter
([pnpm fetch](https://pnpm.io/cli/fetch)). pnpm's Docker guide also warns that
the store cache mount must only be scoped to mutually trusted builds
([Working with Docker](https://pnpm.io/docker)).

- Suggested concrete change: copy `pnpm-lock.yaml`, `pnpm-workspace.yaml`,
  root `package.json`, `.pnpmfile.cjs`, `patches/`, and the workspace
  `package.json` manifests selected by the filters into an early layer, run
  `pnpm --filter ... fetch` with the store cache mount, then `COPY . .` and
  run `pnpm --filter ... install --frozen-lockfile --offline` (or copy the
  selected manifests and run `pnpm install --frozen-lockfile` in the early
  layer; the pnpm docs example copies `package.json pnpm-lock.yaml
  pnpm-workspace.yaml .pnpmfile.mjs patches` before install). Verify patched
  dependencies and workspace links still resolve before switching.
- `npm install --global --ignore-scripts pnpm@12.26.0` is fine and cached in
  its own layer; adding an npm cache mount is lower value. Corepack is not an
  alternative in Node 26: Node v25.0.0 release notes record
  `build: stop distributing Corepack`
  ([Node v25.0.0](https://nodejs.org/en/blog/release/v25.0.0)) and the Node 26
  Corepack API page returns 404
  ([node 26 docs](https://nodejs.org/docs/latest-v26.x/api/corepack.html)).
  pnpm's official container image (`ghcr.io/pnpm/pnpm:12...`) is an option,
  but it does not bundle Node and can be copied from per pnpm's Docker guide;
  the current npm install is simpler and matches the exact T3 pin.

**T3 server and browser images rebuild the same stage.**
`images/t3code/Dockerfile` has one `build` stage; `Makefile` target
`t3code-image` builds the final server stage as `nightshift-t3:phase1` while
`t3code-web-image` runs a separate `docker build --target browser` as
`nightshift-t3-web:local`. Both invocations run the same `build` stage. Local
BuildKit content-addressed cache often reuses the layers when both run on the
same builder with identical inputs, but they are separate build graphs, there
is no explicit shared cache, and `t3code-image` also rebuilds
`nightshift-base:local` every time. Docker Bake is designed to "define your
build configuration" and "run multiple builds concurrently with a single
invocation"
([Bake](https://docs.docker.com/build/bake/)). Suggested change: name the
final T3 server stage (for example `AS server`) and add a bake target/file
that builds `base`, `server`, and `browser` together (extract the patched T3
source to a temporary directory or extend `scripts/dev/t3code-source` to emit
a directory for the bake context). In one build graph BuildKit executes the
shared `build` stage once and can build targets concurrently. Keep the build
stage on the target platform unless you verify which pnpm packages are
platform-specific (see risks).

**Root `.dockerignore` is minimal.**
`.dockerignore` contains only `.git`, `.tools`, `node_modules`, and
`web/t3code`. Root-context builds (`images/nightshiftd/Dockerfile` in
`k8s/nightshiftd-setup.sh`, `images/auth`, `images/egress`, and the
`--build-context nightshift=.` named context for `images/agent`) still send
`docs/`, `k8s/`, `.agents/`, `.github/`, `.semgrep/`, and the gitignored `nsh`
binary from `make build` (`.gitignore` ignores `/nsh` but `.dockerignore` does
not). Docker documents `.dockerignore` as avoiding sending unwanted files and
improving build speed, especially with remote builders
([Build context](https://docs.docker.com/build/concepts/context/#dockerignore-files)).
Suggested concrete change: add `nsh`, `.agents`, `.github`, `.semgrep`, `docs`,
`k8s`, `*.md` and other unused paths while keeping
`scripts/dev/instabox-runtime-snapshot.sh` (copied by nightshiftd) and the Go
paths used by the agent named context (`go.mod`, `go.sum`, `api/v1`,
`cmd/nightshift-acp-worker`, `internal/services/acpworker`).

**Go build stages lack cross-build platform and module cache mount.**
`images/agent/Dockerfile` already uses
`FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS acpworker`,
`ARG TARGETOS/TARGETARCH`, and `CGO_ENABLED=0 GOOS=... GOARCH=...`. The
equivalent build stages in `images/auth/Dockerfile`,
`images/egress/Dockerfile`, and `images/nightshiftd/Dockerfile` already accept
`TARGETOS`/`TARGETARCH` and compile with `CGO_ENABLED=0`, but their `FROM`
lines are not pinned to `$BUILDPLATFORM`. Docker's multi-platform guide
documents `--platform=$BUILDPLATFORM` plus `GOOS`/`GOARCH` to compile Go from
the native builder architecture and avoid emulation
([Multi-platform builds](https://docs.docker.com/build/building/multi-platform/)).
Suggested change: add `--platform=$BUILDPLATFORM` to those three Go build
stages. Keep the kubectl and runtime Debian stages target-platform.

All four Dockerfiles already mount `/root/.cache/go-build` on `go build` and
use `-trimpath -ldflags="-s -w"`, matching the Docker/Go guidance; no change
needed there. What is missing is a module cache mount: `RUN go mod download`
in each file downloads modules into the image layer without
`--mount=type=cache,target=/go/pkg/mod`. `go help mod download` says that with
no arguments it downloads all modules explicitly required by the main module
(not just packages that the service imports), and the build then needs the
module cache. Suggested change: add
`--mount=type=cache,target=/go/pkg/mod,id=gomod` to `go mod download` and the
`go build` RUN (same `id` makes the cache shared across Dockerfiles on one
builder), or copy the needed source first and let `go build` populate a
mounted module cache with only the modules it needs. Since the cache mount is
builder-local, keep external layer caching in CI as well.

**`images/nightshiftd/Dockerfile` downloads kubectl unpinned.**
The kubectl stage runs `curl .../stable.txt` at build time, which resolved to
`v1.38.0` on 2026-12-20; this is both a reproducibility problem and a version
skew problem against a 1.34 kind cluster. Add an `ARG KUBECTL_VERSION` pinned
to the supported minor and verify the checksum as the Dockerfile already does.
The final stage's apt packages (`gh`, `curl`, `jq`, etc.) are good candidates
for the apt cache mount above.

**`make build` output.** The Makefile `build` target writes `./nsh`
(`go build -o nsh ./cmd/nightshift`) and `install` copies it. Go build cache
makes repeating `make build` cheap; nothing else is needed. (The binary should
still be added to `.dockerignore`, as noted above.)

### Go tests and gate

**Race cost is dominated by one package.**
`scripts/quality/gate` runs
`go test -race -shuffle=on -count=1 -timeout=30m -covermode=atomic -coverprofile=... ./...`
in the full profile. `docs/quality-discovery.md` measured 564.4s for the
whole-tree race run versus 125.9s for normal `go test` with coverage on a
4-core arm64 host, with `internal/zenocto/tui/prview` taking 538s of the race
run. Go's test flags documentation says `-parallel` only applies within one
test binary (to tests calling `t.Parallel`), defaults to `GOMAXPROCS`, and
package parallelism is controlled by `-p`
([Testing flags](https://pkg.go.dev/cmd/go#hdr-Testing_flags)). Because a
single package dominates, sharding packages across runners will not shorten
the critical path much; the practical lever is making that package's tests
parallel/smaller or keeping full-tree race in CI only (which the repo already
does for local fast gate).

`-covermode=atomic` is already the default when `-race` is enabled per
`go help testflag` ("The default is set unless -race is enabled, in which
case it is atomic"), so the explicit flag does not change performance or
semantics; it is harmless but not an optimization target. `-count=1`
deliberately disables test-result caching; the Go build cache still helps
compilation. There is no evidence in the repo that changing `GOFLAGS` or
`GOMAXPROCS` would help, and Go's build/test cache documentation notes the
default build cache location and concurrency safety
([go command caching](https://pkg.go.dev/cmd/go#hdr-Build_and_test_caching)).
`scripts/quality/gate` prepends `$(go env GOROOT)/bin` to PATH specifically so
analysis tools use the module's Go toolchain, which is important per
`docs/quality-discovery.md`; keep that behavior.

`step_test` is the long pole in `scripts/quality/gate` full profile, and the
steps run serially (build, lint, vet, semgrep, test, diff, coverage,
duplication, govulncheck, tidy). Splitting the CI `quality-gate.yml` job into
parallel jobs (for example test/coverage and lint/security/ratchet) could
overlap the ~9-minute race run with other checks, but the gate's outputs
under `.tools/gate` and coverage profile are shared between steps; moving
them across jobs requires artifact passing and must preserve the gate's
guardrails. Verify before changing; do not weaken or skip checks.

### GitHub Actions

**Caching and duplicate work.**

- `actions/setup-go@v7` caching is enabled by default and caches Go modules
  and build outputs, but its default cache key hashes `go.mod`; use
  `cache-dependency-path: go.sum` in every setup-go step
  (`.github/workflows/ci.yml`, `quality-gate.yml`, `quality-scheduled.yml`) so
  dependency changes invalidate the cache
  ([setup-go caching](https://github.com/actions/setup-go/blob/v7/README.md#caching)).
- `ci.yml`'s `go` job runs `go test ./...`, `go vet ./...`, and
  `make fmt-check`; `quality-gate.yml` runs the full gate on the same pushes
  and pull requests, including `go vet ./...` and a race test.
  `ci.yml`'s `images` job and `e2e` job rebuild the base image. Consider
  removing or narrowing duplicated checks in `ci.yml` while keeping quick
  non-race feedback if that signal is wanted, and deduplicating base image
  builds via the shared cache above.
- `quality-gate.yml` also triggers on `pull_request_review: [submitted]`; a
  review event re-runs the full gate even when the head commit did not change
  (the concurrency group cancels an in-flight run for that PR, but it does not
  reuse a result keyed by head SHA). Consider a condition/head-SHA cache or
  dropping the review trigger if not required; verify the intended review
  workflow first.
- `quality-gate.yml` benchmarks job runs `make quality-tools` but
  `scripts/quality/bench-compare` only calls `benchstat` and `go test`.
  `quality-scheduled.yml` mutation matrix jobs run `make quality-tools` but
  only execute `.tools/bin/gremlins unleash ...`. `Makefile` `quality-tools`
  is `.PHONY` and loops over all five `go install` packages with no
  existence/version check. Split the target (per-tool or `TOOLS` variable) and
  add a stamp file keyed by versions/toolchain, or cache `.tools/bin` with
  `actions/cache` keyed on the versions and Go version. Prebuilt official
  binaries could speed golangci-lint installs, but keep govulncheck/deadcode
  built with the module's Go toolchain where the repo's quality-discovery
  notes require it; also check golangci-lint's own compatibility before
  switching away from `go install`.
- `Makefile` `lint` spends work resolving/downloading tools each run:
  `pipx run yamllint` and `npx --yes markdownlint-cli2` have no version pins,
  and CI separately curls the actionlint script from `main`. Pin versions
  (yamllint 1.38.0, markdownlint-cli2 0.25.0, actionlint 1.7.12) and pass the
  actionlint version argument; cache npm/pipx downloads if they become slow.
- `quality-gate.yml` installs Semgrep via `pipx install semgrep==1.180.0` on
  every job without a pipx/pip cache. Bump to 1.190.0 and consider caching the
  pipx environment (or installing via a pinned package cache) in addition to
  the tool split above.

**Docker actions upgrades.** The workflows use `@v6`/`@v3` majors for Docker
actions while current majors are v7/v4 (see the matrix). Besides new versions,
moving `quality-gate.yml`/`images.yml` to `setup-buildx-action` + cache options
is the main speed win. The QEMU multi-arch image builds in `images.yml` run
the final agent install scripts under emulation for the non-native
architecture; Docker's multi-platform docs describe emulation as the slow
path and show cross-compilation for Go. The agent's Go worker is already
cross-compiled, but the final agent install and npm steps still run in the
target platform container, so native arm64 runners or layer caching are the
practical improvements to evaluate.

**CI kind install and image load.** `ci.yml` downloads kind v0.30.0 from
`kind.sigs.k8s.io` on every run, does not install a pinned kubectl (uses the
runner's), and runs `kind load docker-image` for the locally built agent
image. `kind load` is simple and appropriate for this single-node kind setup;
kind's local registry guide is more setup (a registry container plus
containerd registry configuration) and kind itself says that local-registry
feature will be replaced by a built-in feature
([kind local registry](https://kind.sigs.k8s.io/docs/user/local-registry/)).
Keep `kind load` unless image size/number makes it a measured bottleneck;
pin the kind node `--image` digest when moving to v0.33.0, and install a
kubectl matching the cluster minor.

### Local development

- `Makefile` `quality-tools` runs all five `go install` commands every time it
  is invoked and has no stamp; add per-tool stamps or a `.tools/bin/.stamp`
  containing the pinned versions + Go version so repeat local calls are
  no-ops. This also makes offline work possible after the first install.
- `scripts/quality/gate` `require_tools` for the full profile requires
  `govulncheck deadcode semgrep npx` plus `golangci-lint`, and tells the user
  to run `make quality-tools` when something is missing, but
  `make quality-tools` does not install `semgrep` (and `jscpd` is fetched via
  `npx` in `collect_debt`). Add a Semgrep install target or fix the message
  so `make gate-full` is self-consistent; pin Semgrep there.
- `make images` builds `nightshift-base:local`, `nightshift-egress-proxy:local`,
  and `nightshift-auth:local` sequentially; `k8s/nightshiftd-setup.sh` builds
  `nightshiftd:local` in a separate `docker build` + `kind load`; `make up`,
  `make images`, and `make t3code-image` each rebuild `nightshift-base:local`
  independently. A small `docker-bake.hcl` (or shared Makefile targets) for
  the local images lets BuildKit share layers and build independent images
  concurrently, matching Docker's description of Bake. This is especially
  worthwhile once buildx cache options are added.
- Local `kind load docker-image` vs registry: for the current one-node kind
  cluster and small local-service set, `kind load` avoids running and wiring
  a registry; revisit only if repeated loads of large T3/agent images become a
  measured bottleneck. The `kind load` path also requires the rollout restart
  the scripts already perform when a tag is unchanged.
- `make lint` and `CONTEXT.md` require shellcheck, pipx, and npx; pinning and
  caching those makes `make lint` reproducible across machines and avoids
  unbounded network fetches.

## 4. Compatibility, risks, and items for human verification

- **T3 Node/pnpm pins are upstream constraints, not just Docker tags.** The
  pinned submodule commit (`web/t3code` at `eea44362815f5ac1d73ce6b3c3a524e70619cba3`)
  declares exact `engines.node` `26.14.0` and `packageManager`
  `pnpm@12.26.0`. Never edit or commit inside the submodule; Nightshift
  patches in `web/t3code-patches/` target that pin and are checked/applied by
  `scripts/dev/t3code-source`. Moving Node to 26.15.1 or pnpm to 12.30.1
  requires an upstream pin update, patch rebase via
  `scripts/dev/t3code-source refresh`, and full testing. pnpm's default
  `engineStrict` is false, so an Node mismatch would warn rather than fail by
  default, and `pmOnFail` defaults to downloading the declared pnpm version
  ([pnpm CLI settings](https://pnpm.io/settings/cli)), which can mask a pin
  mismatch and add network work inside the build.
- **Corepack is gone from Node 26.** Node v25.0.0 stopped distributing
  Corepack ([release notes](https://nodejs.org/en/blog/release/v25.0.0)); the
  Node 26 Corepack documentation URL is 404. Do not replace the current
  `npm install` of pnpm with `corepack enable` in the Node 26 T3 build image.
- **T3 image is Debian 13 based, base image is Node 24 Debian 13.**
  `images/t3code/Dockerfile` copies `/usr/local/bin/node` from the Node 26
  build stage into `nightshift-base:local` (built from
  `node:24-trixie-slim`) and installs `libatomic1`. Both are trixie, which is
  why the binary currently works. If the base image switches Debian release or
  Node major, recheck `libatomic1` and Node runtime compatibility; keep the
  browser image (`nginx:alpine`) independent.
- **Go toolchain auto-download.** `go.mod` says `go 1.27.5`, so a local `go`
  older than 1.27.5 will switch to or download that toolchain under the
  default `GOTOOLCHAIN=auto` behavior; `CONTEXT.md` documents this. The
  Makefile forces `GOTOOLCHAIN=go1.27.5` for `quality-tools`, and
  `actions/setup-go` reads the exact patch from `go.mod`. This is fine for
  network-connected builds; offline environments must preinstall Go 1.27.5.
  Pinning `golang:1.27.5-bookworm` or its digest avoids future silent patch
  movement of the Docker tag.
- **Go cross-compilation vs T3 native modules.** Adding
  `--platform=$BUILDPLATFORM` is safe for the static Go binaries
  (`CGO_ENABLED=0`, explicit `GOOS`/`GOARCH`), but do not apply it to the T3
  Node build stage blindly: `pnpm install` resolves platform-specific
  optional/native packages, and the server image copies `node_modules` into
  the target image. Verify `node-pty`, `sharp`, `koffi`, and other build
  scripts/optional deps if cross-building T3, or keep that stage on the
  target platform (QEMU for arm64 on amd64 runners).
- **Architecture availability.** Node (`node:24-trixie-slim`,
  `node:26.14.0-trixie`, `node:26.15.1-trixie`), `golang:1.27-bookworm`,
  `debian:bookworm-slim`/`trixie-slim`, `nginx:alpine`, and distroless
  `static-debian13:nonroot` all advertise linux/amd64 and linux/arm64 in the
  registries checked on 2026-12-20. kind node images support amd64 and arm64,
  but kind's release notes require using the same platform as the host (this
  workspace is arm64). Pin digests; `kindest/node:v1.34.0` should be pinned to
  `v1.34.11@sha256:44e222...` if staying on 1.34.
- **Kubernetes skew and unpinned kubectl.** Kubernetes documents kubectl as
  supported only within one minor version (older or newer) of the
  kube-apiserver ([version skew policy](https://kubernetes.io/releases/version-skew-policy/)).
  A kind 1.34 cluster with kubectl v1.38.0 (the current `stable.txt` pulled by
  `images/nightshiftd/Dockerfile`) is outside that policy. `ci.yml` also uses
  whatever kubectl is in the runner image. Decide the target cluster version
  first: stay on 1.34.x with kubectl v1.34.13 and kind node v1.34.11, or
  upgrade the cluster/kind node to 1.37.0 (kind v0.33.0 default) before using
  kubectl 1.37/1.38. There is no kindest/node v1.38.0 image as of 2026-12-20.
- **kind v0.33.0 changes the default node image to 1.37.0.** The release notes
  call this a breaking change; `ci.yml`'s `kind create cluster` has no
  `--image`, so do not bump the kind download URL without also pinning the
  node image digest. `kindest/node` digests are required by the release notes
  for reproducibility; bare `v1.34.0` tags are also what the docs currently
  use.
- **Docker GitHub Actions major versions require newer runners.** Docker's
  v4/v7 releases use Node 24 as the default runtime and require Actions Runner
  v2.327.1 or later; check self-hosted runners if any. They also remove some
  deprecated inputs/envs; the current workflows do not use the removed
  inputs, but verify after upgrading.
- **CI cache limits and cache mounts.** GitHub Actions cache has size/eviction
  limits; Docker's GHA backend recommends respecting them and using scopes so
  multiple images do not overwrite one another's cache. Cache mounts persist
  only on the local builder and are not exported by `cache-to`/imported by
  `cache-from`, so do not rely on them for ephemeral CI acceleration. pnpm's
  docs warn that a pnpm store cache mount must only be shared between mutually
  trusted builds.
- **Tool behavior changes need verification, not just version bumps.**
  golangci-lint v2.16.0 updates linter versions and may surface findings;
  Semgrep 1.190.0 changes the rule engine and should run the repo's
  `.semgrep/slop.yml` fixture test; gremlins v0.9.2 includes v0.7/v0.8/v0.9
  behavior changes (thresholds now take effect, unknown `.gremlins.yaml` keys
  fail, mutation test selection changed). The scheduled mutation job is
  non-blocking, but verify the command and results after upgrading.
- **Distroless Debian 12 deprecation.** The distroless README says tags other
  than the documented Debian 13 set are deprecated and no longer updated.
  Verify both `nightshift-auth` and `egress-proxy` static binaries and their
  CA certificate/data mounts under `static-debian13:nonroot`; both are static
  Go binaries so risk is low.
- **Nginx stable vs mainline policy.** `nginx:alpine` currently equals
  mainline 1.31.11, while nginx's stable line is 1.30.9. Decide whether the
  repo wants stable (pin `1.30.9-alpine`) or mainline (pin `1.31.11-alpine`);
  validate `images/t3code/nightshift-web.conf` and the injected head meta tag
  with the chosen version.
- **`.dockerignore` exclusions must preserve required inputs.** The agent
  named context needs `go.mod`, `go.sum`, `api/v1`, `cmd/nightshift-acp-worker`,
  `internal/services/acpworker`; nightshiftd copies
  `scripts/dev/instabox-runtime-snapshot.sh`. Test each Dockerfile after
  tightening ignore rules.
- **Agent-sandbox pin is separate from the cluster upgrade.** `ci.yml` and
  `docs/t3code-session.md` pin `v1.0.11`; latest is v1.0.15 (2026-12-17).
  I did not verify its Kubernetes 1.37 compatibility or changes; verify its
  release notes before moving the kind node image to 1.37.0.
- **Items not verified from primary sources:** benchstat has no tagged
  release on the Go module proxy, so its latest is the dated pseudo-version;
  exact behavior changes between the two benchstat pseudo-versions are not
  documented in a release note (inspect the x/perf commit log if needed).
  Distroless has no semver "latest stable version"; the recommendation uses
  its documented supported tag set. `nightshift-base:local` is local-only and
  has no upstream version.

## 5. Sources

All accessed 2026-12-20.

### Go and Go tooling

- Go release history (go1.27.5 released 2026-12-08):
  <https://go.dev/doc/devel/release>
- Go current stable download JSON:
  <https://go.dev/dl/?mode=json>
- Go toolchain selection and auto-download:
  <https://go.dev/doc/toolchain>
- Go build and test caching:
  <https://pkg.go.dev/cmd/go#hdr-Build_and_test_caching>
- Go testing flags (`-parallel`, `-covermode` under `-race`):
  <https://pkg.go.dev/cmd/go#hdr-Testing_flags>
- golangci-lint v2.16.0:
  <https://github.com/golangci/golangci-lint/releases/tag/v2.16.0>,
  <https://github.com/golangci/golangci-lint/blob/v2.16.0/CHANGELOG.md>,
  <https://raw.githubusercontent.com/golangci/golangci-lint/v2.16.0/go.mod>
- govulncheck v1.11.0:
  <https://proxy.golang.org/golang.org/x/vuln/@latest>,
  <https://github.com/golang/vuln/releases/tag/v1.11.0>
- deadcode / x/tools v0.54.0:
  <https://proxy.golang.org/golang.org/x/tools/@latest>,
  <https://github.com/golang/tools/releases/tag/v0.54.0>
- benchstat / x/perf latest pseudo-version:
  <https://proxy.golang.org/golang.org/x/perf/@latest>
- gremlins releases and notes:
  <https://proxy.golang.org/github.com/go-gremlins/gremlins/@latest>,
  <https://github.com/go-gremlins/gremlins/releases/tag/v0.9.2>,
  <https://github.com/go-gremlins/gremlins/releases/tag/v0.7.0>,
  <https://github.com/go-gremlins/gremlins/releases/tag/v0.8.0>,
  <https://raw.githubusercontent.com/go-gremlins/gremlins/v0.9.2/go.mod>
- Go 1.24 tool directives (optional tool pinning option):
  <https://go.dev/doc/go1.24>

### Node, pnpm, T3 Code

- Node.js dist index (Node 24.24.0 2026-12-07; Node 26.14.0 2026-11-30;
  Node 26.15.1 2026-12-17):
  <https://nodejs.org/dist/index.json>
- Node.js release schedule JSON:
  <https://raw.githubusercontent.com/nodejs/Release/main/schedule.json>
- Node.js v25.0.0 release notes (stop distributing Corepack):
  <https://nodejs.org/en/blog/release/v25.0.0>
- Node 26 Corepack API page (404):
  <https://nodejs.org/docs/latest-v26.x/api/corepack.html>
- pnpm registry metadata (12.26.0 published 2026-12-02; 12.30.1 published
  2026-12-17):
  <https://registry.npmjs.org/pnpm/12.26.0>,
  <https://registry.npmjs.org/pnpm/12.30.1>
- pnpm `fetch` docs (Docker dependency layer approach):
  <https://pnpm.io/cli/fetch>
- pnpm Working with Docker:
  <https://pnpm.io/docker>
- pnpm package manager pin and settings:
  <https://pnpm.io/package_json#packagemanager>,
  <https://pnpm.io/settings/cli#enginestrict>,
  <https://pnpm.io/settings/cli#pmonfail>
- pnpm install flags (`--offline`, `--frozen-lockfile`):
  <https://pnpm.io/cli/install>
- T3 Code pinned submodule package metadata:
  `web/t3code/package.json` at submodule commit
  `eea44362815f5ac1d73ce6b3c3a524e70619cba3` (also
  `web/t3code/pnpm-workspace.yaml` and `web/t3code-patches/README.md`)

### Container images and registries

- Docker Hub tags/manifests used for digest equality and platform checks
  (accessed 2026-12-20):
  <https://hub.docker.com/v2/repositories/library/node/tags/24-trixie-slim>,
  <https://hub.docker.com/v2/repositories/library/node/tags/24.24.0-trixie-slim>,
  <https://hub.docker.com/v2/repositories/library/node/tags/26.14.0-trixie>,
  <https://hub.docker.com/v2/repositories/library/node/tags/26.15.1-trixie>,
  <https://hub.docker.com/v2/repositories/library/golang/tags/1.27-bookworm>,
  <https://hub.docker.com/v2/repositories/library/golang/tags/1.27.5-bookworm>,
  <https://hub.docker.com/v2/repositories/library/golang/tags/1.27-trixie>,
  <https://hub.docker.com/v2/repositories/library/debian/tags/bookworm-slim>,
  <https://hub.docker.com/v2/repositories/library/debian/tags/trixie-slim>,
  <https://hub.docker.com/v2/repositories/library/nginx/tags/alpine>,
  <https://hub.docker.com/v2/repositories/library/nginx/tags/stable-alpine>,
  <https://hub.docker.com/v2/repositories/library/nginx/tags/1.30.9-alpine>,
  <https://hub.docker.com/v2/repositories/library/nginx/tags/1.31.11-alpine>
- Distroless README and supported images:
  <https://github.com/GoogleContainerTools/distroless#what-images-are-available>
- Distroless support policy:
  <https://raw.githubusercontent.com/GoogleContainerTools/distroless/main/SUPPORT_POLICY.md>
- Distroless registry tag/manifest checks:
  <https://gcr.io/v2/distroless/static-debian13/tags/list>,
  <https://gcr.io/v2/distroless/static-debian12/tags/list>
- Debian releases:
  <https://www.debian.org/releases/>
- Debian 12 bookworm LTS support:
  <https://www.debian.org/releases/bookworm/>
- nginx download versions (stable 1.30.9, mainline 1.31.11):
  <https://nginx.org/en/download.html>

### Local cluster tooling

- kind v0.33.0 release notes (default node v1.37.0, prebuilt node digests,
  digest requirement, amd64/arm64 host platform rule):
  <https://github.com/kubernetes-sigs/kind/releases/tag/v0.33.0>
- kind v0.30.0 release notes:
  <https://github.com/kubernetes-sigs/kind/releases/tag/v0.30.0>
- kind quick start / installation:
  <https://kind.sigs.k8s.io/docs/user/quick-start/>
- kind local registry guide:
  <https://kind.sigs.k8s.io/docs/user/local-registry/>
- kindest/node Docker Hub tags:
  <https://hub.docker.com/v2/repositories/kindest/node/tags?page_size=100&ordering=last_updated>
- kubectl latest stable and minor patch endpoints:
  <https://dl.k8s.io/release/stable.txt>,
  <https://dl.k8s.io/release/stable-1.34.txt>,
  <https://dl.k8s.io/release/stable-1.37.txt>,
  <https://github.com/kubernetes/kubernetes/releases/tag/v1.38.0>
- Kubernetes version skew policy (kubectl within one minor version):
  <https://kubernetes.io/releases/version-skew-policy/>
- agent-sandbox v1.0.15:
  <https://github.com/kubernetes-sigs/agent-sandbox/releases/tag/v1.0.15>

### CI, lint, and security tooling

- actions/checkout v7.0.1:
  <https://github.com/actions/checkout/releases/tag/v7.0.1>
- actions/setup-go v7.1.0, caching, go-version-file:
  <https://github.com/actions/setup-go/releases/tag/v7.1.0>,
  <https://github.com/actions/setup-go/blob/v7/README.md>,
  <https://github.com/actions/setup-go/blob/v7/docs/advanced-usage.md#using-the-go-version-file-input>
- actions/cache v6.1.0:
  <https://github.com/actions/cache/releases/tag/v6.1.0>
- docker/build-push-action v7.4.0 and v7.0.0 breaking notes:
  <https://github.com/docker/build-push-action/releases/tag/v7.4.0>,
  <https://github.com/docker/build-push-action/releases/tag/v7.0.0>,
  <https://github.com/docker/build-push-action/blob/v7/README.md>
- docker/login-action v4.8.0 and v4.0.0 notes:
  <https://github.com/docker/login-action/releases/tag/v4.8.0>,
  <https://github.com/docker/login-action/releases/tag/v4.0.0>
- docker/setup-buildx-action v4.4.1 and v4.0.0 notes:
  <https://github.com/docker/setup-buildx-action/releases/tag/v4.4.1>,
  <https://github.com/docker/setup-buildx-action/releases/tag/v4.0.0>
- docker/setup-qemu-action v4.4.0 and v4.0.0 notes:
  <https://github.com/docker/setup-qemu-action/releases/tag/v4.4.0>,
  <https://github.com/docker/setup-qemu-action/releases/tag/v4.0.0>
- shellcheck v0.12.0:
  <https://github.com/koalaman/shellcheck/releases/tag/v0.12.0>
- yamllint 1.38.0:
  <https://github.com/adrienverge/yamllint/releases/tag/v1.38.0>,
  <https://pypi.org/project/yamllint/>
- markdownlint-cli2 0.25.0:
  <https://registry.npmjs.org/markdownlint-cli2/0.25.0>
- jscpd v5.4.4:
  <https://github.com/kucherenko/jscpd/releases/tag/v5.4.4>
- Semgrep 1.190.0:
  <https://pypi.org/project/semgrep/>,
  <https://github.com/semgrep/semgrep/releases/tag/v1.190.0>
- actionlint v1.7.12 and installer script:
  <https://github.com/rhysd/actionlint/releases/tag/v1.7.12>,
  <https://raw.githubusercontent.com/rhysd/actionlint/main/scripts/download-actionlint.bash>

### Docker build-speed documentation

- Optimize cache usage in builds (layer ordering, cache mounts, external
  cache for CI):
  <https://docs.docker.com/build/cache/optimize/>
- Dockerfile `RUN --mount=type=cache` reference (builder-local cache mounts
  not included in exported cache):
  <https://docs.docker.com/reference/dockerfile/#run---mounttypecache>
- Build context and `.dockerignore`:
  <https://docs.docker.com/build/concepts/context/#dockerignore-files>
- Multi-platform builds and `--platform=$BUILDPLATFORM`:
  <https://docs.docker.com/build/building/multi-platform/>
- Docker Buildx Bake (multiple builds concurrently in one invocation):
  <https://docs.docker.com/build/bake/>
- GitHub Actions cache backend (scopes, mode, limits, driver caveat):
  <https://docs.docker.com/build/cache/backends/gha/>

### Repository files relied on

- `Makefile` (`quality-tools`, `lint`, `images`, `gate`, `gate-full`,
  `t3code-image`, `t3code-web-image`)
- `.github/workflows/ci.yml`, `images.yml`, `quality-gate.yml`,
  `quality-scheduled.yml`
- `scripts/quality/gate`, `scripts/dev/t3code-source`,
  `k8s/nightshiftd-setup.sh`
- `images/base/Dockerfile`, `images/agent/Dockerfile`,
  `images/auth/Dockerfile`, `images/egress/Dockerfile`,
  `images/nightshiftd/Dockerfile`, `images/t3code/Dockerfile`
- `.dockerignore`, `.gitignore`, `go.mod`, `docs/quality-discovery.md`,
  `docs/t3code-session.md`, `web/t3code/package.json`,
  `web/t3code/pnpm-workspace.yaml`, `web/t3code-patches/README.md`
