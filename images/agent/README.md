# Agent installers for the snapshot image

These directories are the installer library for the single snapshot image
(`snapshot.yml` at the repo root, built by `cmd/nightshift-snapshot`).
There are no per-agent images any more: `agent.sh` installs each agent
into the snapshot at the version `snapshot.yml` pins. See
`docs/snapshot-architecture.md`.

`images/base` provides Herdr Core (`hc` 0.1.21), `fd`, `rg`, Node.js,
Python, Git, SSH, curl, jq, and basic shell tools. Herdr's release download
is checked against pinned SHA-256 hashes for Linux amd64 and arm64. The base
runs as the unprivileged `node` user in `/home/node/workspace`.

`images/agent` builds on that base and installs one agent at an exact version:

| `AGENT` | Installs | Command |
| --- | --- | --- |
| `pi` | `@earendil-works/pi-coding-agent` from npm | `pi` |
| `codex` | `@openai/codex` from npm | `codex` |
| `claude-code` | `@anthropic-ai/claude-code` from npm | `claude` |
| `opencode` | `opencode-ai` from npm | `opencode` |
| `agy` | Antigravity CLI release download, checksum-verified | `agy` |
| `devin` | Devin CLI release bundle from `static.devin.ai`, checksum-verified, in `/opt/devin` | `devin` |

The build verifies the agent's version by running `COMMAND --version` and
matching the pinned version, and stamps it into `/etc/nightshift-agent` as
`<agent> <semver>` for the dashboard to read. npm packages may execute their
install scripts at build time; the agy and devin downloads are checked against
the checksum each release publishes.

No credentials are baked into the images. Supply provider credentials or log in
at runtime.

## Adding an agent

Each agent is a directory under `agents/`. `agent.sh` reads it, the
snapshot builder installs it, and nothing else changes.

1. Write `agents/<name>/agent.env` with `COMMAND`, the CLI the snapshot
   puts on `PATH` (the build verifies it by running `COMMAND --version`).
   For an npm package, add `NPM_PACKAGE`. Otherwise add an `install.sh`
   that installs `$VERSION` for `$TARGETARCH` and checks the published
   checksum, and a `latest.sh` that prints the latest release. Only stable
   `major.minor.patch` versions are accepted. Add an optional `check.sh` to
   verify required CLI capabilities during the image build.
2. Add a `boot.sh` beside it if the sandbox must prepare the agent at
   start, such as turning approvals off. The snapshot pool render
   inlines every `boot.sh` into the template start command.
3. Add the agent to `internal/services/agent/catalogue.go`: its label,
   the words that name its pools, its models, and its unattended task
   command. To let it run as a resident worker for a lead, give it a
   `Worker` too, naming the program in its image that answers the worker
   contract (`docs/lead-and-workers.md`, "The worker contract").
4. Pin it in the root `snapshot.yml` (`agents:` list) at the version to
   ship, and allow the agent's API hosts in `k8s/egress.yaml`.

`go test ./internal/...` fails until the directory, the catalogue, and
`snapshot.yml` agree.

## Cluster deployment

The snapshot pool manifest (`k8s/snapshot-pool.yaml`, rendered from
`snapshot.yml`) references the published GHCR `nightshift-snapshot`
image and keeps one warm sandbox with every agent CLI installed; pick
the agent inside the sandbox. Ensure the cluster can pull it, then
apply:

```sh
kubectl --context kind-agent-sandbox apply -f k8s/snapshot-pool.yaml
# local kind builds instead:
make snapshot
```

For local builds, `make snapshot` builds `images/base` and the snapshot
image from this checkout and loads them into kind. Build for the node's
architecture. Every agent image also carries `nightshift-acp-worker`,
built from the repository root (`--build-context nightshift=.`).

The workspace, agent configuration, and Herdr state are ephemeral by
default. Each sandbox pod defaults to a 2Gi memory limit; heavier
workloads may need more.
