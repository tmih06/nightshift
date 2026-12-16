# OpenHands free-use research

Checked 2026-12-15 against the OpenHands repositories and first-party docs.
This is a licensing and reuse map, not legal advice.

## Bottom line

The useful core of OpenHands is genuinely free software under the MIT license:
Agent Canvas, the Software Agent SDK, Agent Server, the automation service,
the extensions registry, benchmarks, and the archived CLI. MIT permits use,
copying, modification, merging, publishing, distribution, sublicensing, and
commercial use; the practical obligation is to keep the copyright and license
notice with copied or substantial portions of the software. See the license in
[`OpenHands/OpenHands`](https://github.com/OpenHands/OpenHands/blob/729b3b25fa3c1b6e5dbbb5856f624e04f2c995ea/LICENSE)
and [`OpenHands/software-agent-sdk`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/LICENSE).

The commercial control plane is not open source. `OpenHands/enterprise` and
`OpenHands/OpenHands-Cloud` are source-available under the PolyForm Free Trial
License: usage is limited to 30 days per calendar year without a commercial
license, copies may not be distributed, and the terms are explicit that this is
not an open-source license. Do not copy implementation code from those repos
into Nightshift. Free use of the open-source parts also does not include the
machine they run on or model inference: the product is bring-your-own-LLM-key.
Sources:
[`enterprise/LICENSE`](https://github.com/OpenHands/enterprise/blob/main/LICENSE),
[`enterprise/README.md`](https://github.com/OpenHands/enterprise#readme),
[`OpenHands-Cloud/LICENSE`](https://github.com/OpenHands/OpenHands-Cloud/blob/main/LICENSE),
[`OpenHands-Cloud/README.md`](https://github.com/OpenHands/OpenHands-Cloud#readme).

OpenHands itself warns not to assume one license across the ecosystem: each
public repository carries its own license. Source:
[OpenHands introduction, component map](https://docs.openhands.dev/overview/introduction).

## Repository and component map

| Component | License | Can reuse code freely? | What it is | Caveats |
| --- | --- | --- | --- | --- |
| [`OpenHands/OpenHands`](https://github.com/OpenHands/OpenHands) | MIT | Yes | Agent Canvas: React/TypeScript control-center UI, backend selection, local-stack orchestration, Docker/Electron packaging | Mostly frontend/local product shell, not the multi-user cloud control plane |
| [`OpenHands/software-agent-sdk`](https://github.com/OpenHands/software-agent-sdk) | MIT | Yes | Python SDK, agent loop, tools, events/conversations, MCP/skills/plugins, ACP support, Agent Server, TypeScript client, workspace backends | Python-centric; LLM/provider costs and third-party agent licenses are separate |
| [`OpenHands/automation`](https://github.com/OpenHands/automation) | MIT | Yes | Automation definitions, cron scheduling, webhooks, run history, dispatching, sandbox lifecycle orchestration | Beta; its Cloud backend expects OpenHands Cloud/Enterprise APIs even though the backend code itself is MIT |
| [`OpenHands/extensions`](https://github.com/OpenHands/extensions) | MIT | Yes | Public reusable skills, plugins, automation templates, integrations catalog, Canvas apps | Treat executable plugins/apps as untrusted code until reviewed; external services keep their own terms |
| [`OpenHands/sandbox-server`](https://github.com/OpenHands/sandbox-server) | Mixed: MIT outside `enterprise/`; `enterprise/` under its own license | Yes, outside `enterprise/` | Standalone OpenHands API and sandbox control plane extracted from the old monorepo; Docker, process, remote, and Kubernetes sandbox services | Community-supported extraction. The current checkout has no top-level `enterprise/` directory, but the license is path-split, so re-check before vendoring. Sources: [LICENSE](https://github.com/OpenHands/sandbox-server/blob/main/LICENSE), [README](https://github.com/OpenHands/sandbox-server#readme) |
| [`OpenHands/benchmarks`](https://github.com/OpenHands/benchmarks) | MIT | Yes | SWE-bench, GAIA, and other evaluation infrastructure | Evaluation tooling, not the product core |
| [`OpenHands/OpenHands-CLI`](https://github.com/OpenHands/OpenHands-CLI) | MIT | Yes, but prefer current SDK | Terminal UI, headless mode, ACP mode, web/GUI launchers | Explicitly no longer actively maintained; use Agent Canvas/SDK for current work |
| [`OpenHands/OpenHands-Server`](https://github.com/OpenHands/OpenHands-Server) | MIT | Yes, but mostly historical | Early REST/WebSocket OpenHands server | Archived and superseded by Agent Server in `software-agent-sdk` |
| [`OpenHands/legacy`](https://github.com/OpenHands/legacy) | Mixed: MIT outside `enterprise/`; PolyForm inside `enterprise/` | Yes only outside `enterprise/` | Permanent snapshot of the old monorepo | Archived; take current code from the split repositories instead. Sources: [root LICENSE](https://github.com/OpenHands/legacy/blob/main/LICENSE), [`enterprise/LICENSE`](https://github.com/OpenHands/legacy/blob/main/enterprise/LICENSE) |
| [`OpenHands/enterprise`](https://github.com/OpenHands/enterprise) | PolyForm Free Trial | No | Commercial backend: orgs, RBAC, auth, billing, budgets, enterprise integrations, license enforcement, scalable cloud sandbox integration | Source-available; not open source; no distribution; use over 30 days/year needs a commercial license |
| [`OpenHands/OpenHands-Cloud`](https://github.com/OpenHands/OpenHands-Cloud) | PolyForm Free Trial | No | Helm charts/deployment for hosted/self-hosted Cloud | Same license boundary as Enterprise |
| Hosted OpenHands Cloud / Runtime API | Commercial service | Service use is separate from code reuse | Hosted sandboxes, one-click integrations, account/org administration | The MIT SDK includes clients for these APIs, but the server-side implementation is not open source |

The official product comparison draws the same boundary: Agent Canvas local/VM
backends are open source; hosted Cloud is commercial SaaS; self-hosted
Enterprise is commercial. Multi-user organizations, RBAC, SAML, budgeting,
one-click integrations, scalable always-on agents, and enterprise observability
are Cloud/Enterprise features. Sources:
[Enterprise vs. Open Source](https://docs.openhands.dev/enterprise/enterprise-vs-oss),
[pricing](https://www.openhands.dev/pricing).

## Highest-value reusable pieces for Nightshift

### 1. Kubernetes agent-sandbox workspace logic — MIT, directly relevant

`software-agent-sdk` contains `AgentSandboxWorkspace`, a drop-in remote
workspace that runs the OpenHands Agent Server inside a pod managed by
`kubernetes-sigs/agent-sandbox` — the same underlying CRD system Nightshift
uses. It claims from a `SandboxWarmPool`, supports `port_forward` and direct
in-cluster connections, and pauses/resumes through the Sandbox
`operatingMode`. Its docs also call out gVisor/Kata through `runtimeClass` and
persistent volumes through `volumeClaimTemplates`.

Sources:
[`agent_sandbox/README.md`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-workspace/openhands/workspace/agent_sandbox/README.md),
[`agent_sandbox/workspace.py`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-workspace/openhands/workspace/agent_sandbox/workspace.py).

This is Python, so Nightshift cannot import it directly in its Go services.
It is still free to copy, port, or use as a reference under MIT with notice.

### 2. Kubernetes sandbox control plane — MIT outside `enterprise/`

`OpenHands/sandbox-server` has a fuller control-plane implementation:
`KubernetesSandboxService` creates `SandboxClaim` objects, labels them for
lookup, hashes per-sandbox session keys into labels, maps claim/sandbox
conditions into running/paused/error states, creates exposed URLs, pauses old
sandboxes over a concurrency cap, suspends/resumes by patching
`spec.operatingMode`, and deletes claims. It also ships the Kubernetes
`SandboxTemplate`, warm-pool manifest, RBAC, and an operations README.

Sources:
[`kubernetes_sandbox_service.py`](https://github.com/OpenHands/sandbox-server/blob/f56858646fa8732ff673d71baaac325aa90f2341/openhands/app_server/sandbox/kubernetes_sandbox_service.py),
[`deploy/kubernetes/README.md`](https://github.com/OpenHands/sandbox-server/blob/f56858646fa8732ff673d71baaac325aa90f2341/deploy/kubernetes/README.md),
[`sandboxtemplate.yaml`](https://github.com/OpenHands/sandbox-server/blob/f56858646fa8732ff673d71baaac325aa90f2341/deploy/kubernetes/sandboxtemplate.yaml),
[`rbac.yaml`](https://github.com/OpenHands/sandbox-server/blob/f56858646fa8732ff673d71baaac325aa90f2341/deploy/kubernetes/rbac.yaml).

Important warm-pool caveat: the sandbox-server deployment notes say its claims
carry `spec.env` for webhook/port/session configuration, and agent-sandbox
cold-starts any claim with `spec.env`; therefore those pre-warmed replicas are
not used in that deployment path. The SDK's lower-level `AgentSandboxWorkspace`
path is simpler and can claim warm pods when it does not need that env
injection. This distinction matters for Nightshift because warm-pool behavior
is one of its core advantages.

### 3. Agent Server API and conversation runtime — MIT

The Agent Server is a FastAPI REST/WebSocket server for conversations and
agent execution. Its feature set includes conversation CRUD, event search,
real-time event streaming, bash and file APIs, session-key/JWT authentication,
secret encryption, webhooks, local or per-conversation Docker runtimes, and
idle runtime suspension/resume. In Docker mode, each conversation runs in an
isolated container with its own workspace and credential boundary; stopped
runtimes preserve persisted history/workspace and can be recreated on the next
request.

Sources:
[`agent_server/README.md`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-agent-server/openhands/agent_server/README.md),
[remote Agent Server overview](https://docs.openhands.dev/sdk/guides/agent-server/overview),
[Docker sandbox guide](https://docs.openhands.dev/sdk/guides/agent-server/docker-sandbox).

Potential reuse: run this server inside Nightshift sandbox images as a standard
agent execution API, or port its event/conversation schema and lifecycle rules
into `nightshiftd`. The first option is direct reuse; the second is a design
port.

### 4. Agent tools and terminal implementation — MIT

`openhands-tools` contains reusable implementations for terminal execution,
file editing, glob/grep, task tracking, browser use, workflows, delegation,
sub-agents, reactions, and project/task utilities. The terminal tool includes
a tmux-backed implementation with a pane pool for parallel command execution,
plus subprocess and PowerShell backends.

Sources:
[`openhands-tools` tree](https://github.com/OpenHands/software-agent-sdk/tree/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-tools/openhands/tools),
[`terminal/impl.py`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-tools/openhands/tools/terminal/impl.py),
[`tmux_pane_pool.py`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-tools/openhands/tools/terminal/terminal/tmux_pane_pool.py).

Potential reuse: command execution semantics, terminal recovery behavior,
tool schemas, and event shapes. Because Nightshift/ompig-slim are Go, this is
mostly reference/port material rather than importable code.

### 5. ACP and multi-agent integration — MIT

The SDK includes ACP agent contracts, provider/model discovery, ACP file
credential handling, tracing, and an Agent Server ACP router. Agent Canvas is
built to run OpenHands plus third-party ACP-compatible coding agents such as
Claude Code, Codex, Gemini, Pi, and OpenCode.

Sources:
[`sdk/agent/acp_agent.py`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-sdk/openhands/sdk/agent/acp_agent.py),
[`agent_server/acp_router.py`](https://github.com/OpenHands/software-agent-sdk/blob/df6cba543ebcec55a84c563fe2a4f93d1c0aea2a/openhands-agent-server/openhands/agent_server/acp_router.py),
[`OpenHands/OpenHands` README](https://github.com/OpenHands/OpenHands/blob/729b3b25fa3c1b6e5dbbb5856f624e04f2c995ea/README.md).

Potential reuse: protocol details and edge cases for driving heterogeneous
coding agents. The third-party agents themselves are not automatically free or
open source merely because OpenHands integrates them.

### 6. Automation service — MIT but beta

The automation service owns automation definitions, cron scheduling, webhook
ingest, conditional event matching, run history, dispatch, callbacks, presets,
git sync, and sandbox lifecycle orchestration. Its dispatcher is explicit
about using database row locking (`FOR UPDATE SKIP LOCKED` on PostgreSQL) for
multi-worker safety and asynchronous completion callbacks rather than blocking
a worker for the whole run.

Sources:
[`automation/README.md`](https://github.com/OpenHands/automation/blob/acb051d31307df52a09bd20adcb88c32675ee408/README.md),
[`dispatcher.py`](https://github.com/OpenHands/automation/blob/acb051d31307df52a09bd20adcb88c32675ee408/openhands/automation/dispatcher.py),
[`backends/base.py`](https://github.com/OpenHands/automation/blob/acb051d31307df52a09bd20adcb88c32675ee408/openhands/automation/backends/base.py),
[`backends/local.py`](https://github.com/OpenHands/automation/blob/acb051d31307df52a09bd20adcb88c32675ee408/openhands/automation/backends/local.py).

Potential reuse: design for ticket/PR automation, run state machines,
callback acknowledgement, webhook event schemas, retries, and isolation of
per-run workspaces. The Cloud backend is a client of OpenHands Cloud or
Enterprise, so copying it does not recreate the commercial sandbox control
plane.

### 7. Extensions registry — MIT

The extensions repo is a catalog of reusable skills, plugins, automation
templates, integrations, and Canvas Apps. Skills are mostly Markdown guidance;
plugins can contain executable hooks/scripts; Canvas Apps execute trusted
JavaScript in the Agent Canvas browser context.

Sources:
[`extensions/README.md`](https://github.com/OpenHands/extensions/blob/dbc9ea7d5809949c93b4d8eae2fb07fe1bcb981a/README.md),
[`extensions/LICENSE`](https://github.com/OpenHands/extensions/blob/dbc9ea7d5809949c93b4d8eae2fb07fe1bcb981a/LICENSE).

Potential reuse: mine the skills for review, migration, package-management,
and repo-maintenance procedures. Review plugins/apps before executing or
copying them.

## What not to copy

1. **Enterprise backend code** — authentication, orgs, RBAC, billing,
   budgeting, license enforcement, enterprise integrations, and related SaaS
   modules are under PolyForm Free Trial, not MIT.
2. **OpenHands-Cloud deployment code** — also PolyForm Free Trial.
3. **Anything under `enterprise/` in `legacy` or future mixed repos** — the
   root license explicitly carves that directory out of the MIT grant.
4. **Hosted Runtime API/server-side sandbox infrastructure** — SDK clients for
   it are MIT, but the hosted service implementation is commercial.
5. **Enterprise secret-proxy implementation** — the enterprise repo contains
   `server/secret_proxy`, but it is inside the commercially licensed repo.
   I did not find an equivalent first-party network egress/credential-injection
   proxy in the MIT repositories. Nightshift's egress proxy is therefore not
   something OpenHands open source obviously replaces.
6. **Documentation text** — the separate `OpenHands/docs` repository did not
   show a license in GitHub's repository metadata at the time checked. Read and
   cite it, but avoid copying substantial text verbatim.

## Practical conclusion

For Nightshift, the best free reuse candidates are:

1. `sandbox-server`'s Kubernetes sandbox service and manifests — closest match
   to Nightshift's fleet control plane, MIT outside `enterprise/`.
2. `software-agent-sdk`'s `AgentSandboxWorkspace` — clean reference for warm
   pools, pause/resume, direct/port-forward connectivity, PVCs, and runtime
   classes.
3. Agent Server's API/event model and Docker conversation runtime — useful if
   Nightshift wants a standard in-sandbox execution API or better transcripts.
4. Automation service — useful design/code reference for ticket-to-PR
   scheduling, dispatch, callbacks, and run history.
5. Extensions skills — immediately reusable operational knowledge, with care
   around executable plugins.

The biggest things OpenHands does **not** give freely are the enterprise
multi-user control plane, hosted scalable sandbox infrastructure, integrated
auth/RBAC/billing/budgeting, and the commercial Cloud deployment code.
