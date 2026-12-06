# E2B and boat.dev compared with Nightshift

Research note, December 2026; every source was read on 2026-12-06. Questions:
what are E2B and boat.dev, how does each isolate a sandbox, limit its network,
and hand it credentials, how does a program or an agent drive it, what does it
cost, and what should Nightshift take from either?

The short answer: **neither replaces Nightshift's sandbox fleet or its egress
proxy, and Nightshift should not depend on either.** boat.dev is a hosted-only
cloud-VM product with no self-hosting story. E2B is an Apache-2.0 Firecracker
runtime with a hosted cloud, but its self-hosted form is one machine, and its
credential injection is weaker than Nightshift's. A few of their ideas are
worth copying; see [Recommendation](#recommendation).

## What boat.dev is

boat.dev is real and it is a sandbox product, so it gets the same treatment as
E2B. Its home page calls it "Cheapest, Most Powerful Sandboxes for Agents" and
says boat gives AI agents full Linux VMs
([boat.dev](https://boat.dev), [llms.txt](https://boat.dev/llms.txt)). The docs
live at [docs.boat.dev](https://docs.boat.dev/llms.txt), built on Mintlify.

- **Name history.** The docs say "Box is now Boat, and a box is now a
  sandbox"; old Box paths, keys, and SDK packages still work
  ([Migrating from Box](https://docs.boat.dev/migrating-from-box.md)).
- **Who runs it.** The docs do not name a company on the pages I read. The
  GitHub organization [ariana-dot-dev](https://github.com/ariana-dot-dev) lists
  boat.dev as its site and holds boat's CLI, SDK release, and skill repos, and
  the license file in
  [ariana-dot-dev/agent-server](https://github.com/ariana-dot-dev/agent-server)
  names "Ariana". The home page says "Backed by Y Combinator"
  ([boat.dev](https://boat.dev)). I take Ariana to be the operator; that link
  is inferred from the organization's site field, not stated on a boat page.
- **Not a mistyped name.** Nothing suggests another product was meant. The
  requester's view that it is very good is not something these sources can
  confirm; vendor comparison pages on boat.dev are the vendor's own claims and
  are not used below as evidence about E2B.

## E2B

### What it is and who runs it

E2B is "the AI agent cloud": isolated sandboxes an agent starts through an
SDK, run by FoundryLabs, Inc. (dba E2B) as E2B Cloud, with US, EU, and APAC
regions, and a claimed SOC 2 Type II and HIPAA status
([e2b.dev](https://e2b.dev)). The company also sells Bring Your Own Cloud
(E2B operates the runtime in your cloud account) and a "private cloud" that the
Embed guide marks "in development"
([embed README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/embed/README.md)).

### What is open source, and under what license

I read the runtime repository at commit
[7b18274](https://github.com/e2b-dev/runtime/commit/7b1827407392da6a4c05c39ff282c057d1bbbefa)
(2026-12-06; I cloned it as `e2b-dev/infra`, which now redirects to
`e2b-dev/runtime`) and the SDK monorepo at commit
[bb00968](https://github.com/e2b-dev/E2B/commit/bb009687cd184fedbce9d88836efc6a1fe40d968).

| Part | Where | License (from the LICENSE file) |
| --- | --- | --- |
| Runtime: API, orchestrator, client-proxy, `envd`, template builder | [e2b-dev/runtime](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/LICENSE) | Apache-2.0 |
| JavaScript and Python SDKs, CLI, Desktop and Code Interpreter packages | [e2b-dev/E2B `packages/js-sdk`](https://github.com/e2b-dev/E2B/blob/bb009687cd184fedbce9d88836efc6a1fe40d968/packages/js-sdk/LICENSE) and siblings | MIT (FoundryLabs, Inc.) |
| ACP and Dockerfile-utils packages; the monorepo root | [e2b-dev/E2B `LICENSE`](https://github.com/e2b-dev/E2B/blob/bb009687cd184fedbce9d88836efc6a1fe40d968/LICENSE) | Apache-2.0 |
| The old MCP server | [e2b-dev/mcp-server](https://github.com/e2b-dev/mcp-server/blob/dba87432cacaa7a5af1326d72e37e2d770628a0b/README.md) at `dba8743` | Apache-2.0; README says "Deprecated: no longer actively maintained" |

The runtime README says the same code "serves the public cloud, dedicated
enterprise deployments, and the single-machine Embed package"
([README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/README.md)).
One piece I could not find in the open tree is the Secret Store backend and the
TLS-intercepting proxy that injects secrets (see
[Network egress and secrets](#network-egress-and-secrets)); the open code only
parses and validates the placeholders. Whether a self-hosted install can use
secrets is unverified.

### Self-hosting

What it needs and whether it runs on Kubernetes, from the repo:

- **Needs.** Linux with KVM (hardware virtualization), because each sandbox is a
  Firecracker microVM, plus PostgreSQL, Redis, ClickHouse, and object storage
  for templates and snapshots. The orchestrator runs directly on each sandbox
  node as root, because it needs Firecracker, namespaces, NBD, and cgroups
  ([ARCHITECTURE.md, Deployment topology](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/docs/ARCHITECTURE.md#L1599-L1640),
  [README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/README.md)).
- **Terraform, Docker Compose, Kubernetes.** The Embed package runs the whole
  stack on one machine: Docker Compose on a Linux host, Terraform modules for
  GCP, AWS, and Azure that create one VM, or a Kubernetes StatefulSet
  ([embed README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/embed/README.md)).
- **Nomad.** Not required. Service discovery supports Kubernetes, DNS, or a
  static list, and "the legacy Nomad backend the code still carries"
  ([ARCHITECTURE.md](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/docs/ARCHITECTURE.md#L1599-L1640)).
- **Kubernetes.** Yes, but only as one node. The guide calls it "a single-node
  package rather than a Kubernetes deployment pattern". It needs Kubernetes 1.29
  or newer, one Linux node with `/dev/kvm`, kernel 6.8 or newer, 12 GiB
  RAM, 4 GiB of 2 MiB hugepages reserved before the kubelet starts, and a node
  label `e2b.dev/single-node=true`
  ([kubernetes README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/embed/kubernetes/README.md)).
  The StatefulSet sets `hostNetwork: true`, `hostPID: true`, and
  `privileged: true` on its containers
  ([statefulset.yaml](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/embed/kubernetes/statefulset.yaml#L19-L45)).
  A multi-node Kubernetes deployment is something the repo points to
  [e2b.dev/enterprise](https://e2b.dev/enterprise) for; I found no open
  multi-node install guide. Running it inside a kind cluster is unverified.

### Isolation, startup, persistence, and session limits

- **Isolation.** One Firecracker microVM per sandbox with its own kernel, in its
  own cgroup and network namespace
  ([README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/README.md),
  [e2b.dev](https://e2b.dev)).
- **Startup.** "A sandbox is a resumed snapshot": templates are pre-booted VMs,
  memory pages load lazily through `userfaultfd`, and the root filesystem
  is a copy-on-write overlay
  ([README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/README.md)).
  The site says sandboxes boot "at container speed" but gives no number on the
  pages I read ([e2b.dev](https://e2b.dev)); a millisecond figure is unverified.
- **Pause, resume, fork.** Pause keeps filesystem and memory, so running
  processes survive; the docs say pausing takes about 4 seconds per GiB of RAM
  and resuming about 1 second
  ([persistence](https://docs.e2b.dev/sandbox/persistence.md)). A paused
  sandbox is kept indefinitely unless a retention is set. `fork()`
  snapshots a running sandbox in place and starts up to 20 copies from it, with
  files, processes, and memory
  ([fork](https://docs.e2b.dev/sandbox/fork.md)). `lifecycle.autoResume`
  wakes a paused sandbox when traffic arrives
  ([auto-resume](https://docs.e2b.dev/sandbox/auto-resume.md)). Volumes persist
  independently of sandboxes ([volumes](https://docs.e2b.dev/volumes.md)).
- **Session length.** Maximum continuous runtime is 1 hour on Hobby and 24 hours
  on Pro, and pausing and resuming resets it
  ([billing](https://docs.e2b.dev/billing.md),
  [sandbox lifetime](https://docs.e2b.dev/faq/sandbox-lifetime.md)).

### Network egress and secrets

I read the options in the SDK source,
[`sandboxApi.ts`](https://github.com/e2b-dev/E2B/blob/bb009687cd184fedbce9d88836efc6a1fe40d968/packages/js-sdk/src/sandbox/sandboxApi.ts#L262-L300)
and the
[internet access docs](https://docs.e2b.dev/network/internet-access.md).

- **Egress is open by default.** `allowInternetAccess: false` equals
  `network.denyOut: ['0.0.0.0/0']`.
- **Allow and deny lists.** `network.allowOut` and `network.denyOut`
  take IPs, CIDR blocks, and (in `allowOut` only) hostnames with
  `*.example.com` wildcards. Domain rules need `denyOut` to cover
  everything else, and they work only by HTTP `Host` on port 80 and TLS
  SNI on port 443; other ports and QUIC are filtered by CIDR only. Names resolve
  through `8.8.8.8`, which then receives all traffic, unless
  `dnsServers` says otherwise. A denied TCP connection can still look
  open from inside, and each sandbox is capped at 1,500 outbound connections.
  `updateNetwork` changes the policy on a running sandbox.
- **Enforcement point.** The host: a per-sandbox nftables firewall plus an
  SNI and Host inspecting TCP proxy
  ([ARCHITECTURE.md, Networking](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/docs/ARCHITECTURE.md#L703-L704),
  [proxy.go](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/packages/orchestrator/pkg/tcpfirewall/proxy.go)).
- **Bring your own proxy.** `network.egressProxy` (`address`,
  `username`, `password`) tunnels allowed TCP through a SOCKS5
  proxy you run; it fails closed
  ([BYOP](https://docs.e2b.dev/network/byop.md)).
- **Plain environment variables.** Values in `envs` are "readable by any
  code in the sandbox"
  ([ACP guide](https://docs.e2b.dev/agents/acp.md)).
- **Secrets with injection (public beta for transforms).** `Secret.create(name, value)` stores a write-only value; `Secret.fill(name)` returns the
  reference `${e2b.secrets.<name>}`
  ([secret.ts](https://github.com/e2b-dev/E2B/blob/bb009687cd184fedbce9d88836efc6a1fe40d968/packages/js-sdk/src/secret.ts#L156-L175), with `fill` at line 388).
  A reference goes into a per-host header rule under `network.rules`, and
  "the egress proxy injects the real value into matching outbound HTTPS requests
  outside the sandbox"; the sandbox configuration holds only the reference
  ([secrets](https://docs.e2b.dev/secrets.md),
  [inject](https://docs.e2b.dev/secrets/inject.md)). Updates apply to running
  sandboxes on their next request
  ([rotate](https://docs.e2b.dev/secrets/rotate.md)).
- **What the secret feature does not do, per its own docs.** It rewrites
  headers on HTTPS only; plain HTTP gets nothing. It is keyed on the
  destination host, so "every process in the sandbox that sends an HTTPS
  request to that host gets the secret". The destination "could expose it in its
  response to the sandbox"; the docs describe no response scrubbing. A secret
  that fails to resolve "fails open for traffic": the request goes out with the
  header removed. Limits: 10 domains per sandbox, one rule per domain, 20
  headers per rule, and 10 secrets on Hobby or 100 on paid plans
  ([internet access](https://docs.e2b.dev/network/internet-access.md#per-host-request-transforms),
  [secret limits](https://docs.e2b.dev/secrets/limits.md)).
- **Workload identity.** `iam.tokens` registers tokens the proxy mints per
  request and injects through the same rules, so no long-lived key is stored
  ([workload identity](https://docs.e2b.dev/iam/workload-identity.md)).
- **Open-source status of the injector.** The parser for the two placeholder
  prefixes is in
  [networktransform/placeholders.go](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/packages/shared/pkg/networktransform/placeholders.go)
  and the API handler in `packages/api/internal/handlers/secrets.go`. I found no
  code that terminates TLS and substitutes a value, and ARCHITECTURE.md says the
  orchestrator "resolves runtime markers at sandbox egress" through a Secret
  Store gRPC backend
  ([ARCHITECTURE.md](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/docs/ARCHITECTURE.md#L248-L262)).
  Where that backend lives is unverified.

### Programmatic API

- **Surfaces.** A REST control-plane API (OpenAPI in the repo's `spec/`),
  and `envd`, an agent inside every VM that serves processes, PTYs,
  filesystem operations, and port forwarding over Connect RPC and REST; the SDK
  talks to it on port 49983
  ([README](https://github.com/e2b-dev/runtime/blob/7b1827407392da6a4c05c39ff282c057d1bbbefa/README.md),
  [sandbox/index.ts](https://github.com/e2b-dev/E2B/blob/bb009687cd184fedbce9d88836efc6a1fe40d968/packages/js-sdk/src/sandbox/index.ts#L114)).
- **SDK.** JavaScript and Python packages named `e2b` (2.67.1 at the commit
  I read) and a CLI. The loop is `Sandbox.create()`,
  `sandbox.commands.run(...)`, `sandbox.files.*`, then
  `sandbox.kill()` or `sandbox.pause()`
  ([quickstart](https://docs.e2b.dev/quickstart.md),
  [sandbox lifecycle](https://docs.e2b.dev/sandbox.md)). Templates are built
  from a Dockerfile-like definition
  ([templates](https://docs.e2b.dev/template/quickstart.md)).
- **Agents and MCP.** An ACP package (`@e2b/acp`, `e2b-acp`) runs
  goose, OpenCode, or Claude Code inside a sandbox and drives it from your code
  ([ACP](https://docs.e2b.dev/agents/acp.md)). An "MCP gateway" runs 200+ MCP
  tool servers from the Docker MCP Catalog inside a sandbox and exposes one URL
  ([MCP gateway](https://docs.e2b.dev/mcp-gateway.md)). The docs host a
  read-only docs MCP server at `https://docs.e2b.dev/mcp`
  ([docs home](https://docs.e2b.dev/index.md)). The standalone E2B MCP server
  is deprecated (above). I found no lead and worker orchestration layer:
  the caller makes its own sandboxes and decides how agents coordinate.

### Pricing and hard limits

From the vendor's pages
([billing](https://docs.e2b.dev/billing.md),
[pricing](https://e2b.dev/pricing)), accessed 2026-12-06:

| | Hobby | Pro | Enterprise |
| --- | --- | --- | --- |
| Base price | $0 per month, $100 one-time credit | $150 per month | Custom |
| Max continuous runtime | 1 hour | 24 hours | Custom |
| Concurrent sandboxes | 10 | 100 to 1,100 (500 more per $500 add-on) | 1,100+ |
| Sandbox creation rate | 1 per second | 5 per second | Custom |
| Max vCPU and memory | 8 vCPU, 8 GiB | 8+ vCPU, 8+ GiB on request | Custom |
| Secrets per project | 10 | 100 | 100 |

Compute is billed per second at $0.000014 per vCPU and $0.0000045 per GiB of
RAM, with disk free up to 10 GiB (Hobby) or 20 GiB (Pro) for template builds;
the default sandbox is 2 vCPU and 512 MiB. By my arithmetic from those rates, a
4 vCPU and 8 GiB sandbox costs about $0.33 per hour. A paused sandbox is not
billed for compute.

## boat.dev

### What boat is and who runs it

A hosted service: "persistent Linux (Ubuntu) virtual machines" with SSH, Docker
inside, a public IPv6 address and outbound IPv4, a 60 fps virtual desktop, and
disk-level fork from a snapshot
([boat.dev](https://boat.dev)). Operator: see
[What boat.dev is](#what-boatdev-is).

### Open source and self-hosting

The platform is not open source as far as I could establish. The only repository
named as boat's own that holds code is a releases repo,
[agent-server](https://github.com/ariana-dot-dev/agent-server) ("Boat sandbox
agent, CLI and SDK releases"), whose tree at commit
[8196c07](https://github.com/ariana-dot-dev/agent-server/commit/8196c072f5b08dcc6df9dfa5ba70d828edbadfb1)
holds only an MIT `LICENSE` file. The SDK packages are listed as MIT on
npm (`@boatdev/sdk` 1.15.0) and as `boat-sdk` on PyPI
([SDKs](https://docs.boat.dev/sdks/overview.md)). The docs I searched describe
no self-hosted or own-cloud deployment, and sandboxes run only in Germany,
Finland, and France ([compliance](https://docs.boat.dev/compliance.md)). That
no self-hosted option exists anywhere is unverified; I found none.

### Isolation, startup, persistence, and session limits at boat

- **Isolation.** Each sandbox is its own virtual machine with its own kernel,
  disk, and IP; the user has passwordless `sudo`, and "the security
  boundary is between sandboxes and between accounts"
  ([security](https://docs.boat.dev/security.md)). Hosts are AMD Ryzen 7 9700X
  and Ryzen 9 9950X machines "dedicated to boat" with nested virtualization, so
  `/dev/kvm` works inside a sandbox
  ([virtualization](https://docs.boat.dev/machines/virtualization.md)). The
  hypervisor is not named on the pages I read.
- **Startup.** No general start-time figure is published on the pages I read
  ([readiness](https://docs.boat.dev/readiness.md)). A Wine test with 16 GB of
  data resumes in 20 to 32 seconds on a new machine
  ([llms-full.txt](https://docs.boat.dev/llms-full.txt)).
- **Persistence.** There is no pause. The disk is saved every minute and at each
  stop; the disk of a stopped sandbox is kept for at least 14 days; memory and
  processes are kept only for a resume within 10 minutes, usually on the same
  machine ([snapshots](https://docs.boat.dev/snapshots.md),
  [concepts](https://docs.boat.dev/concepts.md)). A "saved snapshot" is a named
  template, and `boat fork` copies the newest snapshot.
- **Session length.** Auto-stop defaults to 1 hour; a paid plan can set up to 30
  days or turn it off; the trial caps it at 2 hours
  ([limits](https://docs.boat.dev/limits.md)). A running agent prompt pushes the
  deadline out ([docs index](https://docs.boat.dev/llms.txt)).

### Network egress and secrets at boat

- **Outbound policy.** `open` (default), `deny`, or `allow` with at
  most 100 domain or IP entries (a domain allows TCP 80 and 443 only; an IP
  range allows every protocol). Set at create or later with
  `boat network set`, through `PUT /sandboxes/{id}/network`, or per
  environment. It is "enforced on the host, outside the sandbox, also against
  root", and DNS answers only for allowed names
  ([outbound](https://docs.boat.dev/network-policy/outbound.md),
  [docs index](https://docs.boat.dev/llms.txt)). Inbound has `boat-only` and
  address-list modes
  ([security](https://docs.boat.dev/security.md)).
- **Where egress is weaker.** A sandbox with `deny` still reaches the boat
  API, so boat binds it with `apiBound`: code inside can act only as that
  sandbox ([outbound](https://docs.boat.dev/network-policy/outbound.md#the-boat-api)).
- **Credentials.** By default a sandbox receives your environment variables,
  secret files, GitHub login, and AI logins, and the docs say to "treat
  everything inside a sandbox as readable and changeable by its user"
  ([security](https://docs.boat.dev/security.md)). An environment marked "safe
  for third parties" passes none of them.
- **A credential-swapping proxy exists, for AI keys.** With the "AI credentials
  proxy" on, a sandbox gets placeholder keys and a proxy base URL, "the real keys
  and sign-ins" stay with boat, a placeholder changes at each start, a
  provider's key goes only to its own host, and only in the `Authorization`
  or `x-api-key` header, so a provider that echoes a placeholder cannot
  return the real key. It also renews Claude, ChatGPT, and Grok logins. It does
  not cover AWS Bedrock, the Kimi Code login, or a Google AI Studio key. It
  costs $1 per day while on plus $1 per 1,000 requests
  ([AI credentials](https://docs.boat.dev/ai-credentials.md#the-ai-credentials-proxy),
  [pricing](https://docs.boat.dev/pricing.md)). A general-purpose swap for
  other credentials is limited to its "custom APIs" feature (a secret in any
  request header or the query string, never the path).

### Programmatic API at boat

- **Surfaces.** REST at `https://boat.dev/api/v1` with an OpenAPI file,
  Python (`boat-sdk`) and TypeScript (`@boatdev/sdk`) SDKs, the `boat`
  CLI with `--json`, and signed webhooks
  ([API](https://docs.boat.dev/api/v1.md),
  [SDKs](https://docs.boat.dev/sdks/overview.md)). The loop is `create`,
  wait until ready, `command`, then `stop`. Waiting commands time out at
  30 seconds by default, 600 at most; detached commands have no limit
  ([limits](https://docs.boat.dev/limits.md)). Keys start with `boat_`, can
  be scoped to one sandbox, and an agent can register itself
  ([API keys](https://docs.boat.dev/api-keys.md),
  [agent sign-up](https://docs.boat.dev/agent-auth.md)).
- **Agents.** `boat prompt` runs one of seven harnesses inside a sandbox
  (Codex, Claude Code, pi, OpenCode, Prime Agent, Kimi Code, Mistral Vibe);
  conversations keep memory, and `boat steer` adds a message to a running
  turn
  ([steering](https://docs.boat.dev/integrated-agents/steering.md),
  [harnesses](https://docs.boat.dev/integrated-agents/harnesses-and-models.md)).
  Parallel work means forking one prepared sandbox N times
  ([recipe](https://docs.boat.dev/recipes/parallel-agents.md)).
- **MCP.** boat runs a docs-only MCP server at `https://docs.boat.dev/mcp`;
  a coding agent drives sandboxes through the CLI
  ([use from your coding agent](https://docs.boat.dev/ai-tools.md)). I found no
  official MCP server that controls sandboxes. A third-party SDK repo that
  advertises one says it is "not affiliated with Boat" and is not used here.

### Pricing and hard limits at boat

From [pricing](https://docs.boat.dev/pricing.md) and
[limits](https://docs.boat.dev/limits.md), accessed 2026-12-06. Billing is per
second while a sandbox runs; a stopped sandbox has no compute charge; network
traffic is not billed.

| Size | vCPU, RAM, disk | Per hour |
| --- | --- | --- |
| small | 2, 4 GB, 51 GB | $0.018 |
| default | 4, 8 GB, 51 GB | $0.036 |
| large | 8, 16 GB, 111 GB | $0.072 |
| xlarge (needs the $100 plan) | 16, 32 GB, 251 GB | $0.200 |

| Plan | Sandboxes at once | Included starts per minute, hour, day |
| --- | --- | --- |
| Free trial (7 days, card, 25 hours) | 2 | 5, 25, 75 |
| $20 per month | 100 | 12, 60, 200 |
| $100 per month | 300 | 30, 210, 840 |
| $500 per month | 1,000 | 65, 420, 1,680 |
| $2000 per month | 2,000 | 90, 600, 2,400 |

A plan's price comes back as VM time at the rates above and does not roll over.
Starts above the included number cost $0.03 to $0.07 each up to a ceiling, then
fail with HTTP 429; "boat never queues a start". There is no GPU and no US or
Asia region. SOC 2 is "in progress"
([compliance](https://docs.boat.dev/compliance.md)).

## Side by side

| | E2B | boat.dev | Nightshift |
| --- | --- | --- | --- |
| Run by | FoundryLabs (E2B) | Ariana (inferred) | You, in your cluster |
| Source | Runtime Apache-2.0, SDKs MIT | Closed platform; SDK and CLI releases MIT | This repository |
| Self-host | One machine; multi-node via sales | None found | Kubernetes only |
| Isolation | Firecracker microVM | Full VM, hypervisor not named | Pod on the cluster's runtime |
| Memory pause and resume | Yes | Only within 10 minutes of a stop | No; disk and journal |
| Default egress | Open | Open | Default-deny, proxy only |
| Secrets | Header injection, HTTPS only, no placeholder | Placeholders for AI keys | Placeholders, swap, scrub |
| Session cap | 1 h Hobby, 24 h Pro | 1 h default, 30 days or off | No sandbox lifetime cap in the repo docs |

## Comparison with Nightshift

Nightshift's facts here come from
[CONTEXT.md](../CONTEXT.md), [ARCHITECTURE.md](../ARCHITECTURE.md),
[lead-and-workers.md](lead-and-workers.md), and
[sandbox-egress-and-secrets.md](sandbox-egress-and-secrets.md).

### Where Nightshift is ahead

- **Credentials never enter the sandbox, and the CLIs still work.** The sandbox
  holds placeholders in the variables CLIs expect, the proxy swaps them on the
  right host, scrubs reflected secrets from replies, and swaps inside protobuf
  bodies; [AGENTS.md](../AGENTS.md) names the tests. E2B injects a header
  with no placeholder, on HTTPS only, for every process that talks to the host,
  fails open, and documents no scrubbing. boat's proxy covers only AI keys and
  leaves its other secrets as plain files and variables.
- **Default-deny.** Both products open the internet by default and make you
  restrict it per sandbox. Nightshift's templates reach only the proxy.
- **A lead and worker layer.** The Worker resource, the six MCP tools, durable
  resident workers, and Sessions threads have no counterpart in either product,
  which stop at "create a machine, run a command".
- **Your cluster, your data.** E2B Embed needs a privileged, host-networked
  pod on one KVM node; boat is hosted in the EU only.

### Where they are ahead

- **Kernel isolation.** A Firecracker or full VM does not share the node kernel.
  Nightshift's pods run on the cluster's default runtime: I found no
  `runtimeClassName` in the `k8s/` manifests, and the egress note lists
  gVisor or Kata only as a later phase.
- **Memory-preserving pause and fork.** E2B resumes a sandbox with processes
  alive and forks a running one. Nightshift resumes a worker from its journal
  and volume, not from memory.
- **Per-sandbox, API-set network policy that changes while running.** Both
  products have it. Nightshift's policy is per template and per proxy rule.
- **Smaller extras.** Public URLs for ports, a desktop stream (boat), webhooks
  and lifecycle events (both), start-rate limits that answer 429 with a retry
  time (boat).

## Recommendation

**Do not adopt either as a runtime, and do not add either to the path that
carries credentials.** Reasons:

1. [lead-and-workers.md](lead-and-workers.md) settles "Kubernetes only";
   boat has no self-hosting and E2B's Kubernetes form is a one-node,
   privileged install, which does not fit kind-agent-sandbox or the
   agent-sandbox warm pools.
2. Nightshift's egress design is stricter than what either vendor documents
   (see above). Moving to either would lose placeholders for CLI logins,
   response scrubbing, and default-deny.
3. A hosted sandbox puts the repository checkout and the model traffic in a
   third party's cloud, which Nightshift's design avoids.

**Do borrow, in this order:**

1. **A per-worker allowlist, set at spawn and changeable while the worker
   runs,** carried by the proxy and keyed to the worker's link identity. This is
   E2B's `allowOut`, `denyOut`, and `updateNetwork` idea, and it is
   Phase 3 of [sandbox-egress-and-secrets.md](sandbox-egress-and-secrets.md)
   already. It is the cheapest gain.
2. **Start-rate limits that answer with a retry time, never a queue,** for
   `spawn_worker`, as boat's 429 with `nextStartAt` and `Retry-After`
   does ([limits](https://docs.boat.dev/limits.md)); today's "workers per lead"
   cap fits this.
3. **A key bound to one object,** like boat's key limited to one sandbox; it
   matches the lead token's `workers` scope and the per-worker link token.
4. **Per-run cost in the result,** as `boat run` prints; the proxy already
   attributes usage to each worker.
5. **Idle stop with wake on demand for resident workers,** as E2B's auto-pause
   and auto-resume do, if idle workers hold pods too long.

**Do not copy:** fail-open secret resolution (a missing credential must stop the
request, not strip the header), injection keyed only on a host, which hands the
credential to every process that talks to it.

**If kernel isolation becomes a requirement,** try `runtimeClassName` with
gVisor or Kata first, as the egress note proposes. Treat E2B Embed as reading
material, or try it on a throwaway KVM machine outside the
`kind-agent-sandbox` cluster; do not apply its manifest to the project's
cluster.

## What I could not verify

- Who operates boat.dev (Ariana is inferred from the GitHub organization).
- Whether any part of boat's platform is open source, and whether any
  self-hosted or own-cloud option exists; I found neither.
- boat's hypervisor and any general start-time figure.
- E2B's start-time number; the site gives none on the pages I read.
- Where E2B's secret injector and Secret Store backend live, and whether a
  self-hosted install can use secrets.
- Whether E2B Embed runs in a kind cluster, or on a node without privileged
  pods.
- Their SOC 2, HIPAA, and uptime claims; I read only the vendors' statements.

## Sources

All accessed 2026-12-06. Commits read: `e2b-dev/runtime` (cloned as
`e2b-dev/infra`) `7b1827407392da6a4c05c39ff282c057d1bbbefa`; `e2b-dev/E2B`
`bb009687cd184fedbce9d88836efc6a1fe40d968` (SDK `e2b` 2.67.1);
`e2b-dev/mcp-server` `dba87432cacaa7a5af1326d72e37e2d770628a0b`;
`ariana-dot-dev/agent-server` `8196c072f5b08dcc6df9dfa5ba70d828edbadfb1`.

E2B:

- [e2b.dev home page](https://e2b.dev) and [pricing](https://e2b.dev/pricing).
- [E2B docs index](https://docs.e2b.dev/llms.txt), and the pages cited above:
  [billing](https://docs.e2b.dev/billing.md),
  [sandbox lifecycle](https://docs.e2b.dev/sandbox.md),
  [persistence](https://docs.e2b.dev/sandbox/persistence.md),
  [fork](https://docs.e2b.dev/sandbox/fork.md),
  [auto-resume](https://docs.e2b.dev/sandbox/auto-resume.md),
  [sandbox lifetime](https://docs.e2b.dev/faq/sandbox-lifetime.md),
  [internet access](https://docs.e2b.dev/network/internet-access.md),
  [BYOP](https://docs.e2b.dev/network/byop.md),
  [secrets](https://docs.e2b.dev/secrets.md),
  [inject](https://docs.e2b.dev/secrets/inject.md),
  [rotate](https://docs.e2b.dev/secrets/rotate.md),
  [secret limits](https://docs.e2b.dev/secrets/limits.md),
  [workload identity](https://docs.e2b.dev/iam/workload-identity.md),
  [MCP gateway](https://docs.e2b.dev/mcp-gateway.md),
  [ACP](https://docs.e2b.dev/agents/acp.md),
  [quickstart](https://docs.e2b.dev/quickstart.md).
- [e2b-dev/runtime](https://github.com/e2b-dev/runtime): README, LICENSE,
  `docs/ARCHITECTURE.md`, `embed/README.md`, `embed/kubernetes/README.md`,
  `embed/kubernetes/statefulset.yaml`, `packages/shared/pkg/networktransform`,
  `packages/orchestrator/pkg/tcpfirewall`.
- [e2b-dev/E2B](https://github.com/e2b-dev/E2B): `packages/js-sdk/src/sandbox/sandboxApi.ts`,
  `packages/js-sdk/src/secret.ts`, and the LICENSE files.
- [e2b-dev/mcp-server](https://github.com/e2b-dev/mcp-server).

boat.dev:

- [boat.dev home page](https://boat.dev) and [llms.txt](https://boat.dev/llms.txt).
- [boat docs index](https://docs.boat.dev/llms.txt) and
  [full text](https://docs.boat.dev/llms-full.txt), and the pages cited above:
  [pricing](https://docs.boat.dev/pricing.md),
  [limits](https://docs.boat.dev/limits.md),
  [concepts](https://docs.boat.dev/concepts.md),
  [snapshots](https://docs.boat.dev/snapshots.md),
  [readiness](https://docs.boat.dev/readiness.md),
  [security](https://docs.boat.dev/security.md),
  [outbound network policy](https://docs.boat.dev/network-policy/outbound.md),
  [AI credentials](https://docs.boat.dev/ai-credentials.md),
  [virtualization](https://docs.boat.dev/machines/virtualization.md),
  [compliance](https://docs.boat.dev/compliance.md),
  [SDKs](https://docs.boat.dev/sdks/overview.md),
  [API](https://docs.boat.dev/api/v1.md),
  [API keys](https://docs.boat.dev/api-keys.md),
  [agent sign-up](https://docs.boat.dev/agent-auth.md),
  [steering](https://docs.boat.dev/integrated-agents/steering.md),
  [harnesses](https://docs.boat.dev/integrated-agents/harnesses-and-models.md),
  [parallel agents](https://docs.boat.dev/recipes/parallel-agents.md),
  [use from your coding agent](https://docs.boat.dev/ai-tools.md),
  [migrating from Box](https://docs.boat.dev/migrating-from-box.md).
- [ariana-dot-dev on GitHub](https://github.com/ariana-dot-dev) and
  [agent-server](https://github.com/ariana-dot-dev/agent-server).
- npm `@boatdev/sdk` 1.15.0 metadata (license MIT) and PyPI `boat-sdk`
  1.15.0, read through their registry APIs.
