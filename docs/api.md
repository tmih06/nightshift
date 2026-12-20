# The Nightshift services API

Nightshift is two programs with one contract between them.

- **nightshift-services** (`cmd/nightshiftd`) is the core stack. It owns
  everything that touches Kubernetes: the sandbox fleet, claims, volumes and
  checkouts, runs, the terminals inside sandboxes, and the coding-agent
  accounts.
- **nightshift-tui** (`cmd/nightshift`, built as `nsh`) is one frontend. It draws screens and
  turns key presses into API calls. It runs no `kubectl`, reads no cluster
  state, and imports no service code.

Anyone can write another frontend: a web page, a chat bot, a script, an IDE
panel. The contract they build against is `api/openapi.yaml`, with the same
bodies as Go types in `api/v1`.

```mermaid
flowchart LR
  TUI[nightshift TUI] -->|HTTP and JSON| API
  Web[A web frontend] -->|HTTP and JSON| API
  Bot[A bot or script] -->|HTTP and JSON| API
  subgraph Services[nightshiftd]
    API[API server] --> Fleet[fleet, claims, checkouts]
    API --> Terms[terminals]
    API --> Accts[accounts]
  end
  Fleet --> K8s[(Kubernetes API)]
  Terms -->|exec| K8s
  Accts --> Auth[nightshift-auth]
  Accts --> Proxy[egress proxy]
```

## Where the services run

The services act on one cluster, through whatever `kubectl` is allowed to do.
Nothing in them knows which Kubernetes provider that cluster is, so the same
build serves kind, GKE, EKS, AKS, k3s, or a bare-metal cluster. Two ways to run
them, with one API either way:

| Mode | Where | How it reaches the cluster |
| --- | --- | --- |
| Local | A laptop or a CI job, started by `nightshift` or by hand | The kubeconfig context in `NIGHTSHIFT_CONTEXT` (default `kind-agent-sandbox`) |
| In-cluster | A Deployment in the `nightshift` namespace | Its ServiceAccount, with the least privilege that covers the API |

In-cluster is what makes Nightshift distributed. The services live next to the
sandboxes, many people and many machines connect to one address, and nobody
needs a kubeconfig. Locally, the services reach nightshift-auth and the egress
proxy through port-forwards; in-cluster they use the Services' own addresses.
The choice is configuration, not code: `--auth-url` and `--proxy-url` replace
the port-forwards.

A frontend can talk to several servers, one per cluster. `GET /v1` says which
cluster a server acts on, so a frontend can label them. Nothing in the API
assumes there is only one.

State the services keep is small and rebuilt from the cluster: the fleet is
read from Kubernetes on every request, volumes, runs (`Worker` custom
resources), and accounts live in the cluster, and a checkout in progress is a
Kubernetes volume and sandbox whether or not any server remembers it. What a
server holds in memory is only the progress of running checkouts and its
connections into sandboxes. So run one replica per cluster; a restart loses
nothing but the progress display.

## Reaching the services

- **Address.** `NIGHTSHIFT_API` on the frontend, `--listen` on the server.
  Default `http://127.0.0.1:7777`.
- **Authentication.** Every endpoint but `/v1/healthz` needs
  `Authorization: Bearer <token>`, always, even on loopback. The API can open a
  shell in a sandbox, so it is never open. The server reads the token from
  `--token-file` (or `NIGHTSHIFT_TOKEN`), and compares in constant time.
- **Network.** The server refuses a non-loopback `--listen` unless it also has
  `--tls-cert` and `--tls-key`, or is told with `--plain-http` that something else
  protects the traffic: a ClusterIP Service reached through `kubectl
  port-forward`, or an ingress that terminates TLS. It checks the `Host` header
  against loopback and the names given with `--allow-host`, which defeats DNS
  rebinding from a web page; behind a gateway with names of its own,
  `--any-host` turns that check off and the token still guards everything. It
  sends no CORS headers; the bundled web control panel is served on the same
  origin, and any other browser frontend needs its own same-origin proxy or a
  gateway that adds CORS headers.
- **In the cluster.** `k8s/nightshiftd.yaml` runs the services as a Deployment
  with a service account of the least privilege they need (pinned by
  `TestTheServicesHaveLeastPrivilege`), `NIGHTSHIFT_CONTEXT=-` so `kubectl` uses
  that account instead of a kubeconfig, and `--auth-url` and `--proxy-url` set to
  the Services' addresses. `k8s/nightshiftd-setup.sh` installs it on any
  provider: it builds and loads the image on kind and pulls it anywhere else
  (`NIGHTSHIFTD_IMAGE` and `NIGHTSHIFTD_BUILD=1` point it at your registry),
  makes the token, and binds log access only in namespaces the cluster has.
  The API Service is a ClusterIP. Reach it with `kubectl port-forward`, or put
  the ingress of your provider in front of it. Nightshift ships no
  provider-specific load balancer, on purpose.

## Rules of the contract

- The API is versioned in the path: `/v1`. Inside v1 a field is only ever
  added. Removing or renaming one, or changing what one means, is v2, which
  runs beside v1 for as long as v1 has a user.
- A client ignores fields it does not know. A server ignores request fields it
  does not know.
- Optional parts are announced in `GET /v1` as capabilities, so a frontend
  built for a larger server still works against a smaller one.
- Enumerations are lowercase strings. A client treats a value it does not know
  as "other".
- Times are RFC 3339 in UTC.
- Errors are `application/problem+json` with a stable `code`; a frontend
  branches on the code, never on the text.
- No response carries a credential. Accounts have no token fields, the
  management key never leaves the server, and `GET /v1/fleet` shows manifests
  but no Secret.
- Streams are server-sent events. They need nothing but HTTP, work through
  proxies, and every language reads them.
- Anything that takes longer than a request (a checkout clones a repository)
  runs in the server. The request returns a resource; its progress is a
  stream. A frontend that closes does not stop the work.

## What the API offers

| Area | Endpoints | Implemented by |
| --- | --- | --- |
| Meta | `GET /v1`, `/v1/healthz`, `/v1/openapi.yaml` | `internal/services/server` |
| Fleet | `GET /v1/fleet`, `/v1/fleet/watch`, `/v1/pods/{ns}/{name}/logs` | `internal/services/cluster`, through `live` |
| Claims | `POST /v1/claims`, `GET` and `DELETE /v1/claims/{name}` | `internal/services/cluster` |
| Checkouts | `POST /v1/checkouts`, `GET /v1/checkouts/{id}`, `/events`, `GET /v1/volumes`, `DELETE /v1/volumes/{name}`, `DELETE /v1/sandboxes/{name}` | `internal/services/checkout` |
| Runs | `POST` and `GET /v1/runs`, `GET` and `DELETE /v1/runs/{id}`, `/events`, `/transcript`, `/diff`, `GET /v1/runs/watch`, `POST /v1/runs/{id}/messages`, `POST /v1/link/{worker}`, `POST /v1/mcp` | `internal/services/runs` |
| Sessions | `GET /v1/sessions`, `/v1/sessions/{parent}/thread`, `/thread/events` | `internal/services/runs` |
| Terminals | `/v1/sandboxes/{name}/terminals`, `.../{address}/screen`, `.../input` | `internal/services/session` |
| Accounts | `/v1/accounts` and its sub-resources | `internal/services/accounts` |

A fleet read takes `include`: `configs` for manifests, `live` for CPU and memory
read from each pod's cgroup, `versions` for each agent's version, and
`terminals` for each claimed sandbox's terminals, so a frontend gets what a
screen shows in one call. Each pool says which agent it runs and which models it
takes, and volume names (`api/v1/volumes.go`) are part of the contract, so a
frontend can show a volume before it exists and recognise it afterwards.

The GitHub side of the TUI, pull requests, issues, and notifications, is not
part of the services. It talks to GitHub with the person's own `gh` login, as
gh-dash does, and stays in the frontend. Runs are the first part of the ticket
to merge workflow. Reading tickets stays outside the services, in adapters.

## Runs

A run hands a task to a coding agent and reports how it ended. It is the gate
for an issue tracker, or anything else that has work to give: the services learn
no tracker's name and hold none of its credentials.

```mermaid
flowchart LR
  Tracker[Issue tracker] <--> Adapter[Adapter, one per tracker]
  Adapter -->|POST /v1/runs, events| API[nightshiftd]
  API --> Volume[Clone on its own volume]
  Volume --> Sandbox[Sandbox running the pool's agent]
```

An adapter is an ordinary client of this API. It reads tickets, creates a run
for each, follows it, and writes the result back to its tracker:

```sh
curl -H "Authorization: Bearer $NIGHTSHIFT_TOKEN" "$NIGHTSHIFT_API/v1/runs" -d '{
  "source": {"cloneUrl": "https://github.com/owner/name.git"},
  "prompt": "Fix the crash described below. ...",
  "pool": "claude-code-pool",
  "externalRef": "linear:ENG-42",
  "idempotencyKey": "linear:ENG-42:1"
}'
curl -N -H "Authorization: Bearer $NIGHTSHIFT_TOKEN" "$NIGHTSHIFT_API/v1/runs/$ID/events"
```

Go adapters use `api/client`: `CreateRun`, `FollowRun`, `MessageRun`, `Runs`,
`RunTranscript`, `RunDiff`, `WatchRuns`, `StopRun`, and `DeleteRun`.

- **States** are `queued`, `cloning`, `starting`, `working`, `waiting`, `moving`,
  then `done` or `failed`. `done` means the agent exited with status zero.
  `waiting` means a resident worker finished its turn and is idle until a
  message arrives (with `question` set when it needs an answer, or empty when
  it reported and is ready for the next instruction).
- **Resident workers.** Setting `resident: true` starts a multi-turn durable
  worker backed by a `Worker` custom resource
  (`workers.nightshift.dev`). `POST /v1/runs/{id}/messages` (`{text, id?}`)
  appends a sequenced message to the worker's inbox; repeating the same `id`
  returns the existing message with its original `seq`. Optional `parent` and
  `name` fields give a worker a deterministic DNS-1123 name and let callers
  filter `GET /v1/runs?parent=...`.
- **The link.** Each resident worker runs its worker program beside its agent;
  the program (Devin's `nightshift-acp-worker`) calls `POST /v1/link/{worker}`.
  It is not for frontends: it
  takes that worker's own token, not the API token, and sandboxes reach it only
  as `https://nightshiftd.link.internal` through the egress proxy. The sandbox
  holds a placeholder derived from the token, which the proxy swaps, so one
  worker cannot speak for another. A request carries `after` (the highest inbox
  `seq` the worker applied), up to 256 `events` (1 MiB) each with its `offset`
  in the worker's events file, and the worker's durable `status`. The answer
  carries `ackedOffset` (the highest event offset received, recorded on the
  Worker before it is sent), the inbox `messages` above `after`, and `stop`
  once the worker has finished or failed. A request with no events and no new
  messages is held for up to 25 seconds. The events themselves stay in the
  worker's events file; the Worker records only the offset. `401` ends the
  link; any other failure it retries. `from` says at which byte of the file the
  first event starts.
- **Diffs.** `GET /v1/runs/{id}/diff?stat=` reads the worker's git diff from
  its sandbox. The patch is bounded to 256 KiB.
- **The result** is `exitCode` and `output` (the last 16 KiB printed) for
  finished runs, plus `turn`, `question`, `report`, `progress`, `branch`,
  `diffStat`, and `node` for resident workers. The changes stay on the run's
  volume. The sandbox has no git credential helper, so Nightshift does not push
  them or open a pull request.
- **Cleaning up** is the caller's job. The sandbox keeps running, and the
  volume keeps its disk, until `DELETE /v1/runs/{id}`, which destroys the
  sandbox, volume, and `Worker` object. The TUI's Pods tab shows a run's
  sandbox, and its shell shows the agent working.
- **Keeping the transcript.** `DELETE /v1/runs/{id}?keep=true` destroys the
  sandbox and `Worker` but keeps the volume, so the run's transcript and thread
  still read. The run no longer shows in `/v1/runs`, and its name cannot be used
  again until it is deleted without `keep`. Deleting the volume through
  `/v1/volumes` takes the transcript with it.
- **Asking twice** is safe with an `idempotencyKey` (or `parent` + `name`): it
  names the Worker object, so the same identity returns the same run until it
  is deleted. A different request under the same identity returns `conflict`.
- **Approvals are off.** The agent runs with its skip-permissions flag, as
  nobody is there to answer, so the sandbox is what contains it. A prompt built
  from a ticket is untrusted text: an adapter decides whose tickets may start
  runs. The API token has full access. A `workers` token minted for a parent
  reaches only the worker routes and `/v1/mcp`, and only for that parent's
  workers.
- **Other git hosts** are accepted by the contract, but sandboxes reach the
  network only through the egress proxy. A host other than GitHub needs a rule
  in `k8s/egress.yaml`, or the clone fails with a 403. Private repositories on
  such a host also need their credential handling added; only GitHub has it.
- **A restart or failover** keeps every run and resident worker in Kubernetes
  `Worker` objects. A `coordination.k8s.io` Lease
  (`nightshift-worker-controller`) elects one active controller at a time, so a
  restarted or newly elected leader reconciles every non-terminal Worker from
  the Kubernetes objects alone. Before upgrading a cluster that has
  pre-existing PVC-annotation runs to `Worker` CR mode, drain or delete those
  runs via `/v1/runs` and confirm with
  `kubectl -n nightshift get pvc -l nightshift.dev/run` that none remain
  unmanaged.
- **Limits.** Three runs are set up at a time and the rest wait as `queued`.
  Working resident workers share a bounded, rate-limited status reader only
  once their link has been silent for 60 seconds; until then the controller
  execs nothing in them and only enforces the turn timeout. Idle `waiting`
  workers run no status execs.

## Transcripts and session threads

Announced as the `sessions` capability. Both are read from the events file on
each resident worker's volume, so every server replica answers alike, restarts
lose nothing, and a replaced pod keeps its history.

`GET /v1/runs/{id}/transcript?after=&limit=` pages a worker's committed events
in order: `input` (a message to the worker), `text`, `tool_call`,
`tool_result`, and `usage`. `after` is the `next` of the page before, a byte
offset into the events file; 0 starts at the beginning. A page holds at most
`limit` events (100 at most) and about 64 KiB, and `truncated` says more wait
now. Content and output over 16 KiB are cut, input over 16 KiB is left out, and
such an event says `truncated`. While a worker's link is live a page ends at
what the link has reported. A run that is not resident has no events.

A **session** is a `parent` and the workers that name it. `GET /v1/sessions`
lists them. `GET /v1/sessions/{parent}/thread?after=` is one page of the
session as a single versioned document (`version`, currently 1), built from at
most 200 events:

- `participants`: the lead and every worker, all of them on every page, with
  state, model, and whether it was deleted. A lead is only the `parent` string.
- `entries`: `message`, `answer`, `question`, `text`, `tool_call`,
  `tool_result`, `turn_start`, `turn_end`, and `usage`, each naming the worker
  whose conversation it is (`thread`) and who it is `from` and `to`. A reader
  ignores kinds and fields it does not know. Each worker's entries are in the
  order it committed them.
- `next` is an opaque cursor; pass it as `after`. An entry's `id` is the same
  however the thread is paged. A reader drops what it holds of a participant
  whose `createdAt` changed or that is no longer listed: a new worker of that
  name starts over.

`GET /v1/sessions/{parent}/thread/events` streams the same pages as `thread`
events: everything after the cursor, then each addition or change of a
participant. The event's `id` is the cursor, so reconnecting with
`Last-Event-ID` (or `after`) misses and repeats nothing. `parent` is
percent-encoded as one path segment. Go clients use `RunTranscript`,
`Sessions`, `SessionThread`, and `FollowThread`.

## Lead workers over MCP

A lead agent needs the API address and a `workers` token. Each token grants
access to one parent's workers. Requests for another parent's worker return
`404`. Workers tokens cannot access accounts, terminals, or the fleet.
Mint one locally from the full API token:

```sh
nsh workers token --parent my-lead
```

Configure the lead's MCP client with the URL ending in `/v1/mcp` and the
`Authorization: Bearer <workers-token>` header. Deploy a resident worker
agent (Devin, via `nightshift-acp-worker`) with `ask_lead` to use worker
questions. Worker volumes use the cluster's
default StorageClass. Set it to Longhorn for the multi-node setup.

`POST /v1/mcp` is a stateless streamable-HTTP MCP endpoint. It speaks one
JSON-RPC message per POST and exposes six tools: `spawn_worker`,
`message_worker`, `wait_for_workers`, `get_worker`, `list_workers`, and
`stop_worker`. `wait_for_workers` blocks up to 300 seconds. Tool results are
bounded so a lead can keep them in context.

`spawn_worker` takes a `role` and no agent or model. The user owns the
mapping from each role to an agent, a model, and an effort: `GET /v1/roles`
reads it and `PUT /v1/roles` replaces it (a full token only, never a lead's
workers token), or `nsh roles list|set|remove` does the same from a
shell, or the Roles tab of the TUI. It is kept in the `nightshift-roles` ConfigMap and read on every call,
so a change applies to the next spawn with nothing restarted, and the tool's
own list of roles follows it. A cluster starts with one `task` role; the first
role is the one a spawn that names none gets, and a call that passes `agent`
or `model` is refused. `POST /v1/runs`
still takes an `agent`: the agent's name, as its
warm pool is named without `-pool`. The server picks that agent's pool, and
a resident request that names none runs on the server's default worker agent.
An agent that cannot host a resident worker is refused with the agents that
can. `pool` still works and wins when both are given.

`GET /v1/runs/watch?parent=&after=` streams Kubernetes Worker changes. With no
cursor, the stream starts with a snapshot and a `bookmark` event. Each `run`
event uses the Worker object's `resourceVersion` as its SSE `id`. Removed
Workers carry `deleted: true`. Bookmark IDs advance the cursor when no Worker
has changed. Reconnect with the last received `id` as `after` or as the
`Last-Event-ID` header. If Kubernetes has expired the cursor and the stream
returns an error, reconnect without a cursor to get a new snapshot.

The `nsh workers` CLI mirrors the MCP tools for a lead that only has a
shell: `spawn`, `message`, `wait`, `get`, `list`, and `stop`.

## Terminals

A terminal belongs to its sandbox. It keeps running when a frontend goes away,
and another frontend can pick it up. The API gives a frontend what it needs to
draw one without knowing how it is hosted:

- `GET .../screen?cols=&rows=&wait=&viewer=&scroll=` returns the rendered screen,
  as lines with ANSI styling, waiting up to `wait` ms for a change. `scroll` is how
  many lines back from the live screen's bottom the viewport sits (0, the default),
  and the answer's `back` counts the scrollback lines above the live screen, up to
  1000. Each `viewer` id has its own view, so two frontends can watch one terminal,
  each at its own size, without taking each other's changes.
- `POST .../input?viewer=` presses keys, in order. A terminal takes the size of
  whoever typed last, so a frontend sends the `viewer` id it watches with.
  Without one, the terminal keeps the size it has.
- `POST .../terminals` and `DELETE` open and stop terminals.

A frontend with a real terminal widget gets raw bytes by decoding the ANSI;
one without draws the lines. A raw byte stream (a WebSocket) is not in v1; when
it is added it arrives as a capability, `terminal.raw`.

## Changing the contract

1. Edit `api/openapi.yaml` and `api/v1` together.
2. `api/contract_test.go` fails until they agree: every schema property is a Go
   field and the other way round, `required` matches `omitempty`, and no field
   can carry a credential.
3. `internal/services/server`'s route test fails until the server implements
   exactly the paths and methods the document lists.
4. A change that is not an addition is a new version, not an edit.

## Using it

```sh
# The services run in the cluster, as the nightshiftd pod. Deploy them once.
k8s/nightshiftd-setup.sh

# Reach it from your machine: a port-forward, or an ingress with TLS
# (NIGHTSHIFTD_HOST=nightshift.example.com k8s/nightshiftd-setup.sh).
kubectl -n nightshift port-forward svc/nightshiftd 7777:7777 &
export NIGHTSHIFT_API=http://127.0.0.1:7777
export NIGHTSHIFT_TOKEN=$(kubectl -n nightshift get secret nightshiftd-token \
  -o jsonpath='{.data.token}' | base64 -d)

# Any client: list the fleet.
curl -H "Authorization: Bearer $NIGHTSHIFT_TOKEN" "$NIGHTSHIFT_API/v1/fleet"

# The terminal UI, a client of the same server (see docs/nsh.md).
nsh
```
