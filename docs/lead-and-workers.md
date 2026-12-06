# Lead and worker agents

A design for letting one long-lived **lead** agent talk to a person and
orchestrate many **worker** agents, each in its own Nightshift sandbox on
whichever node has room. The lead plans, delegates, reviews, and reports; it
barely edits code. Workers do the coding. Nightshift owns everything between
them that is not judgement: placement, sandboxes, clones, credentials,
transport, durability, notifications, diffs, and cleanup.

Nothing here is built yet. The runs API (`docs/api.md`) is the starting point.

## Requirements

- **Many nodes.** Workers land on any node of the cluster, and a node can
  disappear while its workers are mid-turn.
- **Many servers.** `nightshiftd` runs as several replicas. Any replica
  answers any request, including a lead waiting on workers that a different
  replica started.
- **Leads anywhere.** A lead runs on a laptop, in a Nightshift sandbox, or in
  another cluster, and reaches Nightshift over HTTPS through a load balancer.
- **Many clusters, later.** IDs and the lead's tools assume more than one
  cluster from the start, so adding a second needs no new contract.
- **Kubernetes only.** Every place a worker runs is a Kubernetes node.
  Machines outside a cluster do not join as worker hosts.

## What the protocols offer

| Protocol | Shape | Status (December 2026) | Fit for Nightshift |
| --- | --- | --- | --- |
| [MCP](https://modelcontextprotocol.io) | Model ↔ tools, JSON-RPC over stdio or streamable HTTP | 2026-07-28 spec: stateless protocol layer, Tasks moved to an extension, multi-round-trip requests replace server-held streams, sampling/roots/logging deprecated | **Lead → Nightshift.** Every coding agent speaks it, and a stateless endpoint load-balances across replicas |
| [A2A](https://a2a-protocol.org) | Agent ↔ agent, task-oriented; JSON-RPC, gRPC, or HTTP+JSON | 1.0.0. AgentCard at `/.well-known/agent-card.json`; `SendMessage`, `SendStreamingMessage`, `GetTask`, `ListTasks`, `CancelTask`, `SubscribeToTask`, push-notification configs; states include `INPUT_REQUIRED` and `AUTH_REQUIRED` | **The resource model.** A worker is an A2A task. Expose A2A itself later, for orchestrators that are not coding agents |
| [ACP (Agent Client Protocol)](https://agentclientprotocol.com) | Editor ↔ coding agent, JSON-RPC over **stdio** | v1 stable; v2 in Preview (subagents as child sessions, `session/resume`, `idempotencyKey`). Streamable HTTP/WebSocket transport is an RFD, not shipped | **In-sandbox adapter**, later: one way to drive every pool's CLI (Claude Code, Codex, OpenCode, Grok Build, and PiG through `pig-acp` all speak it) |
| ACP (IBM Agent Communication Protocol) | REST agent ↔ agent | Merged into A2A under the Linux Foundation in August 2025; no longer developed | None |
| [AG-UI](https://docs.ag-ui.com) | Agent → user-interface event stream | Stable event set (lifecycle, text, tool call, state, activity) | None now. Only if a web frontend shows workers live |

What the products do:

- **Devin's managed Devins** (March 2026): a coordinator session scopes the
  work, starts children that each have their own VM, messages them mid-task,
  sleeps or stops them, schedules check-ins to itself, watches each child's
  compute, and compiles the results. Each child has its own link that a human
  can open. The v3 API records `parent_session_id` and child session IDs.
- **Grok Build**: subagents run in parallel with their own context and
  worktree on one machine. It supports ACP, MCP, and a headless `-p` mode.
- **Claude Code agent teams**: one lead and several full teammate sessions,
  with a shared task list and an inbox for messages between them.
- **ompig-slim subagents**: `Agent` returns a pending receipt, and a
  `<task-notification>` turn wakes the parent when a child finishes. Every
  result leads with its outcome (`completed`, `failed`, `exhausted`).

The pattern to copy is Devin's: hub and spoke, one machine per worker, the
lead messages any worker at any time, and the platform wakes the lead instead
of the lead polling.

## Architecture

```mermaid
flowchart LR
  Lead[Lead agent, anywhere] -->|MCP over HTTPS| LB[Load balancer]
  LB --> A1[nightshiftd replica]
  LB --> A2[nightshiftd replica]
  A1 & A2 <-->|watch and write| KAPI[(Kubernetes API: Worker objects)]
  Ctl[Worker controller, leader-elected] <--> KAPI
  Ctl -->|sandbox, clone, volume| KAPI
  subgraph NodeA[Node A]
    W1[Worker sandbox: ompig-slim + link]
  end
  subgraph NodeB[Node B]
    W2[Worker sandbox: ompig-slim + link]
  end
  W1 & W2 -->|outbound link| Proxy[Egress proxy]
  Proxy --> A1 & A2
```

## Decisions

1. **The Kubernetes API is the shared state and the event bus.** Each worker
   is a `Worker` custom resource (`workers.nightshift.dev`). Its spec is the
   immutable assignment, its status is state, turn, question, report, progress,
   and diff summary, and its inbox is a bounded list of sequenced messages. etcd
   orders concurrent writes through `resourceVersion`, and every replica runs
   an informer over Workers, so any replica can answer `wait_for_workers` for
   any worker. Nightshift already depends on agent-sandbox's resources, so one
   more resource adds no new kind of dependency. Transcripts and diffs stay on
   the worker's volume, because etcd is for small, hot state.
2. **API replicas hold no state; one controller drives the workers.**
   `nightshiftd` serves the API from any number of replicas. A
   leader-elected controller, using a `coordination.k8s.io` Lease, reconciles
   Workers: it claims sandboxes, clones, delivers messages, and marks lost
   workers. When the leader dies, another replica takes over from the objects,
   with nothing held in memory. Sharding by Lease per worker group comes later,
   if one controller becomes the limit.
3. **The worker dials out.** A small `link` process in each worker sandbox
   holds one outbound HTTP connection to `nightshiftd` through the egress
   proxy. It long-polls for inbox messages and posts committed events,
   sequenced and replayed from the last acknowledged offset after any
   reconnect. A dial-out works from any node, across NAT, and from another
   cluster. It needs no `kubectl exec` per check, so the per-worker cost to
   the control plane is one idle request, not one exec every five seconds.
   The proxy carries plain HTTP and refuses WebSockets, so the link uses
   long-polling. It is authenticated with a per-worker placeholder that the
   proxy swaps for that worker's real token, as it does for model logins. A
   one-shot `kubectl exec` of `durable status` remains the fallback when the
   link is down.
4. **The lead talks to Nightshift through MCP.** A stateless streamable-HTTP
   MCP endpoint behind the load balancer, plus the same operations as
   `nightshift workers` CLI commands for agents that only have a shell. A lead
   needs a URL and a token, and nothing else.
5. **A worker asks the lead; it never asks a person.** Approvals stay off, and
   the sandbox and egress proxy contain the worker. When it needs a decision,
   it ends its turn with a question, and the Worker waits (A2A's
   `INPUT_REQUIRED`).
6. **Hub and spoke.** Workers do not talk to each other. The lead relays what
   one worker needs from another, as Devin's coordinator does.

ACP is not the worker wire, because it is stdio only. Driving it from outside
the pod needs a live process holding the stream: the kept `kubectl`
connection that OOM-killed `nightshiftd` before. Inside the pod, the link can
drive any agent over ACP, which is how the other six agents reach the same
contract (Phase 3).

## Delivery and failure

Every hop is at least once, and every receiver deduplicates, so a crash
anywhere repeats a step without doubling its effect.

| Hop | Identity that deduplicates | After a crash |
| --- | --- | --- |
| Lead → `spawn_worker` | Lead ID and `name` give the Worker's object name | The retry returns the same Worker |
| Lead → `message_worker` | Lead-supplied or derived message ID, stored with its `seq` | The retry finds the message already in the inbox |
| Inbox → worker | `seq` becomes the Durable request ID | ompig-slim's Durable store admits each `seq` once |
| Worker → events | Event offset in the events file | The link resends from the last offset `nightshiftd` acknowledged |
| Status → lead | Worker `uid` and `resourceVersion` | A watch that reconnects resumes from its last version |

**Losing a node.** The controller sees the sandbox's pod gone and its node
`NotReady`. What it can do next depends on the worker's storage:

- **Network block storage** (Longhorn, Ceph RBD, a cloud disk): the volume
  reattaches on another node. The controller starts a new sandbox on it, and
  `durable resume` continues the turn. It is the default for workers, and
  Longhorn is the chosen class.
  ompig-slim's `docs/durable.md` warns that the storage class must honor
  SQLite locking and flushes, so test the chosen class before relying on it.
- **`local-path`** (kind, single-machine clusters): the volume is gone with
  its node. Each turn ends with a push of the worker's branch to the repository
  under `refs/nightshift/<worker>`, so the controller re-clones there on
  another node and starts a new turn with the last report and progress. The
  work of the turn in flight is lost; earlier turns are not.

A resident worker's journal and events file are on its volume too, so a pod
that is replaced resumes the same conversation, and the events file serves the
transcript and the session thread (see `docs/api.md`).

**Losing a replica or the leader.** Leads reconnect through the load balancer
to another replica, whose informer already holds every Worker. A new leader
takes the Lease within its lease duration and reconciles from the objects.

**Losing the link.** Messages wait in the Worker's inbox, and events wait in
the worker's events file. Nothing is lost, only delayed until the link
reconnects or the controller falls back to exec.

## The worker

`Worker` replaces the in-memory run manager for conversation work. A plain run
keeps today's API and becomes a Worker that ends after one turn.

| State | Meaning | A2A |
| --- | --- | --- |
| `queued`, `cloning`, `starting` | As for runs today | `SUBMITTED` |
| `working` | A turn is running | `WORKING` |
| `waiting` | The turn ended. `question` set means the worker asked something; empty means it reported and is idle | `INPUT_REQUIRED` |
| `moving` | Its node was lost, and it is being placed on another | `WORKING` |
| `done` | The lead closed it | `COMPLETED` |
| `failed` | It cannot go on; `error` says why | `FAILED` |

What the lead sees of a Worker, through the runs API and MCP:

- `id`: `<cluster>/<name>`, where the cluster is what `GET /v1` reports, so
  an ID stays unique when a lead uses several clusters.
- `parent`: the lead's ID. `name`: a short handle the lead chooses.
- `node`: where it runs now, for people and for debugging.
- `report`, `question`, `progress` (the worker's latest `update_progress`
  checkpoint), `branch`, `diffStat`, `turn`.

New endpoints (additions to v1):

- `POST /v1/runs/{id}/messages` `{text, id?}`: steers a working worker, which
  reads the message after its current tool call, or starts the next turn of a
  waiting one.
- `GET /v1/runs/{id}/transcript?after=&limit=`: committed events, paged by
  cursor, served by the replica that holds the link or read from the volume.
- `GET /v1/runs/{id}/diff?stat=`: the diff of `branch` against its base.
- `GET /v1/runs/watch?parent=&after=`: SSE from any replica's informer,
  resumable from a `resourceVersion`.
- `POST /v1/link/{worker}`: the link's long-poll and event upload, reachable
  only from sandboxes through the proxy.

## The lead's tools

Tool results are for a model's context: bounded, outcome first, and never a raw
log unless asked for.

| Tool | Does | Returns |
| --- | --- | --- |
| `spawn_worker` | `repo`, `task`, optional `role`, `name`, `branch`, `cluster`. The role picks the agent, model, and effort from the user's own mapping (`nightshift roles`, `GET`/`PUT /v1/roles`), read on every call; Nightshift picks the node, pool, clone, branch, credentials, timeout, and idempotency key | `id` at once |
| `message_worker` | Steers or answers a worker | The message's `seq` |
| `wait_for_workers` | Blocks up to `timeout` (at most 300 s) until any, or all, of the named workers wait, finish, fail, or move | Each changed worker's state, question or report, and progress |
| `get_worker` | `view`: `summary`, `transcript` (paged), or `diff` | That view, bounded |
| `list_workers` | This lead's workers, on every cluster it is configured for | Name, state, node, one line each |
| `stop_worker` | Ends a worker; `keep` keeps its volume | Its final state |

`wait_for_workers` is what makes orchestration cheap: one call covers the time
a lead would otherwise spend polling, and because it is served from the
informer, the replica it lands on does not matter. A lead whose harness wakes
it on events needs no call: in ompig-slim, a Nightshift extension turns the
watch stream into the same `<task-notification>` turns local subagents use;
in Claude Code, the lead runs `nightshift workers wait` in the background. A
lead that is not connected at all gets a webhook, which the controller sends at
least once and signs, A2A push-notification shaped.

The token a lead holds has the `workers` scope. It can create, message, read,
and stop only Workers whose `parent` is that lead. It cannot reach accounts,
terminals, or other leads' Workers. Today's token is unscoped, so scopes arrive
with the MCP endpoint.

## What Nightshift covers so the lead does not

- Placement: picking a node with room, a warm sandbox there, and moving the
  worker when its node is lost.
- Cloning, naming the branch, checking out a base, and checkpointing each turn.
- Credentials: the worker's model login and its link token through the proxy,
  and in Phase 2 a GitHub push token, so a worker can push and open a pull
  request.
- Idempotency and delivery as in the table above.
- Limits: the number of workers per lead, the timeout of each turn, and usage
  the egress proxy attributes to each worker.
- Visibility for people: each worker is a sandbox in the Pods tab, with its
  terminal, so a person can watch or step in, like Devin's per-child link.
- Cleanup: `stop_worker`, or the lead's own end, deletes the sandbox and,
  unless kept, the volume and checkpoint ref.

## Prerequisites in the rest of Nightshift

The parts the workers lean on are single instances today and must not be the
limit once workers spread:

- **Egress proxy.** Every worker's model calls and its link pass through one
  pod with a SQLite usage database. It needs several replicas behind its
  Service, usage written to a store they share (or per-replica databases merged
  when read), and cooldowns that each replica learns on its own.
- **nightshift-auth** stays one replica, as it holds the refresh tokens. It is
  off the data path: the proxies read published Secrets, so its outage delays
  renewals, not work.
- **Internal route.** Sandboxes reach nothing private but the proxy, and the
  proxy dials no private address. The link needs a proxy rule that routes one
  internal host to the `nightshiftd` Service, and that rule only.
- **Least privilege.** `nightshiftd`'s service account gains Workers and
  Leases, pinned by `TestTheServicesHaveLeastPrivilege`.

## The worker contract

A worker is whatever hosts one agent's conversation in a sandbox. Nightshift
does not know which agent it is; it knows a **worker program** and the
commands that program answers. An agent is a worker agent when its entry in
`internal/services/agent/catalogue.go` has a `Worker`: the program on the
image's `PATH`, and the extension pin it takes, if any. Nothing else in the
services, the MCP tools, or the CLI names an agent;
`TestNoCodeNamesAnAgentOutsideTheCatalogue` fails when one does.

The controller drives the program only through these commands and files, in
the state directory (`workdesk/` on the worker's volume):

- `durable run --resident [--extension X] --state D --cwd W --model M
  --request-id ID --events-file D/events.jsonl --control-file D/control.jsonl
  -- PROMPT` starts the conversation and stays up between turns.
  `durable resume --state D` carries on after a pod was replaced.
  `durable enable --extension X --state D` migrates an older state to a pin,
  and is run before `resume` only when the agent has an extension.
- `durable status --state D` prints one JSON receipt without starting
  anything: `status`, `turn`, `waiting`, `question`, `answer`,
  `last_seq`, `events_offset`, and `progress`.
- `events.jsonl` is the committed conversation, one record per line:
  `input`, `text`, `tool_call`, `tool_result`, and a `usage` record whose
  `stop_reason` ends the turn. A tool call named `ask_lead` whose input has a
  `question` is how a worker asks its lead.
- `control.jsonl` is where the lead's messages arrive, each with a `seq`, and
  `{"stop":true}` ends the worker.
- `link --state D --url U --token-file F` is the outbound long poll to
  `nightshiftd` described under "The worker".

A new agent runs behind the same contract, and the controller needs no change:
add its catalogue entry with a `Worker`, and put a program that answers the
commands above in its image. The `Worker`'s `Args` go right after the
program on every command, for a program that hosts several agents.

### Agents that speak ACP

Most coding agents speak the Agent Client Protocol (JSON-RPC over stdio), so
one program, `nightshift-acp-worker` (`cmd/nightshift-acp-worker`, library
`internal/services/acpworker`), answers the whole contract for all of them.
It starts the agent, opens a session in bypass mode, sends each turn as a
prompt, and writes what the agent streams back to `events.jsonl`. It serves
two tools to the agent over HTTP on loopback, which it hands the agent in the
session's `mcpServers`: `ask_lead` ends the turn on a question, and
`update_progress` writes a checkpoint the receipt carries. A replaced pod
resumes with `session/load`, and what the agent replays is not recorded again.
The link is the same outbound long poll as above.

Hosting another ACP agent is one row in `profiles()` (`profile.go`): its
command, the flag that picks a model, its mode, and the provider its usage is
recorded under. Devin is the first, with `--agent devin` in its catalogue
entry. Pass a model the agent's CLI knows (`swe-2-flash-medium`, say).

## What ompig-slim needs

1. **Resident durable mode.** `durable run --resident` does not exit after
   its answer. It writes its report, marks itself waiting in `status`, and
   turns the next inbox message into a new turn of the same conversation, with
   the message's `seq` as its request ID, so a replayed inbox admits nothing
   twice.
2. **`ask_lead` tool.** It ends the turn with `{"question": ...}` in the
   status receipt. The next inbox message is the answer.
3. **Status that names the turn.** `durable status` adds `turn`, `waiting`,
   `question`, the last admitted `seq`, and the events-file offset.
4. **The link.** `ompig-nightshift-worker link` moves inbox messages to the
   control file and sends committed events to `nightshiftd`. The separate
   binary carries the worker tools. Nightshift selects `nightshift-worker@1`
   when it starts a workdesk.
5. **A Nightshift extension for the lead** (Phase 2): the six tools above as
   native tools, with watch events delivered as task notifications.

## Phases

1. **Workers across nodes, ompig-slim pool only.** ompig-slim items 1 to 4. In
   Nightshift: the `Worker` resource and leader-elected controller, the link
   endpoint and its proxy route, messages, transcript, diff, watch, the
   `workers` scope, the MCP endpoint, `nightshift workers`, several
   `nightshiftd` replicas, and per-turn checkpoint refs. The proxy's own
   replication is the same phase's last step.
2. **Ship and wake.** Proxy-injected push credentials and an `open_pr` tool,
   webhooks to wake a lead that is not connected, the ompig-slim lead
   extension, and a `lead` pool so the lead itself is a Worker that moves when
   its node is lost.
3. **Every agent, every cluster, every client.** The link drives any pool's
   CLI over ACP, so all seven pools can be workers. Leads use several clusters
   through the `cluster` part of IDs. An A2A endpoint serves the same Workers
   to orchestrators that are not coding agents.

## Settled questions

Settled on 2026-12-02. Phase 1 is tracked as issues #17 to #21.

- A lead is only the `parent` string its token is bound to, not a
  Nightshift object. It can become an object later without breaking IDs.
- A worker keeps its context across turns. A worker that moved after node
  loss starts fresh from `progress` and its branch.
- Merging is the lead's call. Nightshift owns no merge step in Phase 1.
- Workers use Longhorn. Whether it passes ompig-slim's SQLite locking and
  flush checks is proven in the plan's qualification step.
