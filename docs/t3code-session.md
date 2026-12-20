# T3 Code session on kind

## Guided first-boot setup

After you enter the Nightshift API bearer for the first time, the web app
opens guided setup. You can skip it or reopen it under **Settings → General →
Nightshift setup**. Completion and the public address belong to the Nightshift
installation and survive a daemon restart.

Connect sandbox accounts individually, including multiple accounts from the
same provider. Setup checks a token with a read-only usage call before saving
it. The AI accounts step uses Nightshift's existing provider sign-ins.

For remote workspaces, publish Nightshift through an HTTPS ingress or tunnel
and enter its origin (no path). The browser checks that the URL reaches the
same Nightshift instance before saving it. Verify that your ingress also
forwards workspace tunnel upgrades; the setup probe checks HTTPS reachability,
not WebSockets. Continue without an address to use local Kubernetes only.

Point `NIGHTSHIFT_REMOTE_BUNDLE_FILE` at the built runtime archive (mount it
read-only in the daemon container). Nightshiftd hashes the archive at startup
and serves that version over the same public HTTPS origin used by the tunnel.
The archive is public and must contain no credentials or workspace data.
With a bundle and public address configured, the snapshots step queues a build for
each connected InstaBox account. It uses the existing root-only builder, which
only starts a temporary machine on an idle free-tier account with a snapshot
slot. Status survives daemon restarts for the current runtime checksum. Queued
or running builds are marked interrupted after restart; retrying looks for a
matching ready snapshot before attempting a new build. A killed build may
leave a temporary machine to inspect or remove in the provider console.

## Workspace sessions

Nightshiftd's `/v1/workspace-sessions` API creates, lists, renames, stops,
and reopens workspace sandboxes. Each session has its own PVC; stopping a
session removes its pod but keeps its workspace and registry entry.
Selecting a running session opens its latest active T3 thread, or the native
T3 composer if no thread exists. Stopping a session disconnects its T3
environment; reopening reconnects it without deleting the thread history.
To create a session, choose the repository and optional ref from the
composer's repository chip, choose a sandbox size, and send the first message.
The API supports public GitHub repositories and a ref (or the default
branch), OpenCode Ember 1.1 Free or Codex GPT-6 Luna, and Small (1 CPU, 8 GiB) and Medium
(2 CPU, 12 GiB) limits. Load the local T3 image into kind before creating
sessions.

For faster startup, apply `k8s/t3code-warmpools.yaml` after loading the
T3 image. The pools keep one idle T3 server per size, each with a fresh
5 GiB PVC. Creating a session claims a standby of the selected size and
checks out the requested repository before exposing the session. If its
pool is absent or has no ready standby, creation starts a dedicated
sandbox and PVC from scratch.

Stopping a pooled session suspends its sandbox instead of deleting it.
Reopening starts a new pod with the same PVC and does not take another
standby. A claimed sandbox never returns to the pool. For deliberate
permanent removal, delete the SandboxClaim (named after the session ID);
Kubernetes also deletes that sandbox and its PVC.

## Browser sessions

Connect Codex accounts through Nightshift-auth before choosing Codex in the
composer. **AI account → Auto** pins the published primary account when you
create the workspace; choosing a name pins that account instead. The choice
is independent of the sandbox provider, and changing the primary later
doesn't change the workspace pin. OpenCode stays on Auto.

The workspace gets a signed proxy placeholder, not the upstream access
token. A Codex HTTP 429 pauses AI requests to the pinned account until its
cooldown expires; the workspace and its files remain open. Open **Settings**
→ **General** to view account cooldowns and active workspaces under **AI
accounts**, or connect sandbox accounts under **Sandbox providers**.
**Allow failover** is off by default. Enable it only where your provider
permits fallback to another connected account; it allows the proxy to use
an eligible alternative without changing the workspace pin.

Claude accounts remain visible under **AI accounts**; a Claude workspace runtime
and picker are deferred.

After loading the T3 image and deploying nightshiftd, configure the public
browser origin and forward the service on kind:

~~~sh
kubectl --context kind-agent-sandbox apply -f k8s/t3code-warmpools.yaml
make t3code-web-image
kind load docker-image nightshift-t3-web:local --name agent-sandbox
kubectl --context kind-agent-sandbox apply -f k8s/t3code-web.yaml
kubectl --context kind-agent-sandbox -n nightshift set env deployment/nightshiftd NIGHTSHIFT_WORKSPACE_ORIGIN=http://nightshift.localhost:7777
kubectl --context kind-agent-sandbox -n nightshift rollout status deployment/nightshiftd
kubectl --context kind-agent-sandbox -n nightshift port-forward svc/t3code-web 7777:8080
~~~

Open <http://nightshift.localhost:7777> in Chromium and enter the Nightshift
API bearer. Create a session with a prompt, then use **Add agent** in the
session menu for another thread in the same sandbox. **Copy link** copies the
session's control-plane URL, not a browser attachment. Reloading that URL
opens the session again; if it was stopped, select **Reopen session**.

Each sandbox uses its own subdomain. For a TLS deployment, set
`NIGHTSHIFT_WORKSPACE_ORIGIN` to the HTTPS browser origin and route that host
and its wildcard subdomains to the T3 web service. It serves the T3 bundle
on the browser host and forwards registry and sandbox traffic to nightshiftd.
The gateway authenticates HTTP and WebSocket requests with a workspace-scoped
cookie and does not forward the Nightshift bearer. Attachments expire after
a minute; the workspace cookie lasts 15 minutes.

## Standalone smoke test

This is a single-session development fixture, not the Nightshift session API.
It builds the T3 Code server and web client from the same pinned upstream
commit. There is no fork; see [the patch workflow](../web/t3code-patches/README.md)
for Nightshift-specific changes.

With kind v0.30.0 and kubectl v1.34.0 on PATH, create the cluster and install
the sandbox controller if they don't already exist:

~~~sh
kind create cluster --name agent-sandbox --image kindest/node:v1.34.0
kubectl --context kind-agent-sandbox apply -f https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.11/sandbox-with-extensions.yaml
kubectl --context kind-agent-sandbox -n agent-sandbox-system rollout status deploy/agent-sandbox-controller
~~~

Run `make up` with `OPENCODE_API_KEY` supplied securely to the setup process
if using a key. The egress setup stores it at the proxy; the sandbox receives
only the placeholder and the proxy's public CA. Do not put credentials in the
manifest, image, or T3 Code settings.

~~~sh
git submodule update --init web/t3code
make t3code-image
kind load docker-image nightshift-t3:phase1 --name agent-sandbox
kubectl --context kind-agent-sandbox apply -f k8s/t3code-session.yaml
kubectl --context kind-agent-sandbox -n nightshift wait --for=condition=Ready pod/t3-phase1 --timeout=120s
kubectl --context kind-agent-sandbox -n nightshift port-forward pod/t3-phase1 3773:3773
~~~

Use T3 Code's one-time pairing flow to open the browser session. The fixture
enables OpenCode; select `opencode/muse-ember-1.1-free` in T3 Code before
sending a prompt. Use `/home/node/workspace/project` for the project; the PVC
also stores T3 Code and OpenCode state outside that project directory.
Deleting the pod, but not the Sandbox or PVC, lets the controller replace it
with the same data. Stop the port-forward and start it again after replacement.

To clean up, delete the Sandbox and then the PVC. Deleting the PVC removes the
session's transcript and working files:

~~~sh
kubectl --context kind-agent-sandbox -n nightshift delete sandbox t3-phase1
kubectl --context kind-agent-sandbox -n nightshift delete pvc t3-phase1
~~~

## Outbound workspace agent

Kubernetes workspace leases continue to attach directly unless opted into
tunneling. Run `go build ./cmd/nightshift-sandbox-agent` to build the agent.
Copy it into the workspace alongside T3 and launch it as the T3 process's user
with the same `T3CODE_HOME`. T3 must listen on `127.0.0.1:3773`.

1. Generate 32 cryptographically random bytes encoded as unpadded base64url.
2. With the operator API credential, send
   `PUT /v1/workspace-sessions/{id}/tunnel-token` with a JSON body containing
   only `token`. This opts the workspace into tunnel-only attach.
3. Deliver the token to the sandbox in a private file (mode 0600). Start
   `nightshift-sandbox-agent --url wss://API/v1/workspace-sessions/ID/tunnel --token-file FILE`.
   The API hostname must allow WebSocket upgrades. Plain WebSocket is accepted
   on loopback; use `--plain-http` only over an already protected network.
4. Point the sandbox's `HTTPS_PROXY` and `HTTP_PROXY` at
   `http://127.0.0.1:18080` and install the Nightshift egress CA and the
   usual placeholder credentials. Set daemon `--tunnel-egress` to the
   proxy's public listener within the cluster, never its admin listener.

The agent reconnects with capped exponential backoff and rereads the token
file before each attempt. Tokens expire after 15 minutes. Before expiration,
register a freshly generated token and atomically replace the agent's file.
Rotation cancels old streams; stopping the workspace revokes the token.
After daemon restart, register a new token. Never copy the operator API
credential or real provider credentials into the sandbox.

The tunnel transports only local T3 HTTP/WebSocket connections, T3 pairing,
and requests to the configured Nightshift egress proxy. It doesn't enforce
off-cluster network isolation: the provider must separately block direct
egress if necessary. The T3 gateway does not fall back to direct routing for
a tunnel lease. Thread creation still uses the workspace provider adapter.

## Remote provider sessions

Create a provider account through `POST /v1/sandbox-provider-accounts` with an
`instabox` API key or a `github-codespaces` credential and set
`sandboxAccountId` on the workspace create request. Nightshift stores the
credential in its own account-ID entry in `nightshift-sandbox-accounts` and
loads it inside the daemon. To pool three InstaBox accounts, open **Settings →
General → Sandbox providers**, connect each key separately, and give each
connection a distinct name. The composer lists those names and their own
quota hints. A workspace keeps its original provider account for its whole
lifecycle, including stop, reopen, and delete.
Codespaces requires a GitHub `owner/repo` and a token supported by both the
GitHub Codespaces REST API and `gh codespace ssh` (for example, a classic PAT
with `codespace` scope that can access the repository). Use the default
Codespaces dev container or a custom container with its SSH server running.
GitHub's [Codespaces prebuilds](https://docs.github.com/en/codespaces/prebuilding-your-codespaces/about-github-codespaces-prebuilds)
can prepare repository dependencies ahead of time. They are configured in
GitHub per repository, branch, dev-container configuration, and region, not
as an account-wide runtime base. Nightshift does not configure prebuilds or
use them to seed its runtime. Workspace tokens and sign-in state are still
installed at attach and should not be included in any prebuild.
InstaBox uses the free-compatible `agent-browser` template and clones the
public GitHub repository without borrowing the provider account credential.
Use x86-64 guests with Bash, curl, Git, tar, flock, and a Node-compatible glibc
and libatomic. The remote adapters use their default machine and currently
accept Small only.

Omit `sandboxAccountId` for Auto, or send the ID of a connected account
(`local` for Kubernetes). Nightshift first checks its unassigned standbys,
preferring running over paused. Auto then checks the size-matched Kubernetes
warm pool, verified free remote capacity, and cold Kubernetes, in that order.
It skips full or rate-limited accounts and tries the next connection, even
when they use the same provider. The workspace's `sandboxDecision` records
which accounts it skipped and why. If compatible remote capacity is
exhausted and no warm workspace is available, Auto reports the exhausted
accounts instead of silently creating a cold local workspace. Pick
**Kubernetes (local)** explicitly to launch locally, or choose an eligible
remote account. Auto does not opt into paid capacity.

To reserve a standby, send `standby: true` and an explicit account ID to
`POST /v1/workspace-sessions`. The existing stop action can pause the
reservation. The next eligible create with the same repository, ref, size,
agent and model assigns it to the session. Standbys cannot be attached to
or run commands before assignment. Delete an unused reservation with
`DELETE /v1/workspace-sessions/{id}`. Stop on an assigned workspace does
not make it a standby, and Nightshift never imports arbitrary machines
into the standby pool.

Account creation can set a `policy` with `paidFallback`, `maxConcurrent`, and
`monthlyBudgetUsd`. An explicit remote selection still needs the paid opt-in
if the provider cannot verify that it is free. When configured, the monthly
budget rejects new paid allocations at the reported spend threshold; it does
not cap the spend of a running machine. Configure a hard cap at the provider
where one is available.

Build the runtime bundle from the pinned T3 image and the **public**
egress CA certificate (not its private key). Serve it from a host that can
deliver the whole bundle to the sandbox within 100 seconds; the first attach
also needs time to verify and extract it:

~~~sh
make t3code-image
bash scripts/dev/remote-workspace-bundle.sh "$HOME/nightshift-remote.tgz" /path/to/egress-ca.crt
~~~

Mount the archive in nightshiftd and set `NIGHTSHIFT_REMOTE_BUNDLE_FILE`. The
sandbox bootstrap and the InstaBox snapshot builder both verify the SHA-256
before extracting the archive. Alternatively, publish the archive on a trusted
HTTPS artifact server and set `NIGHTSHIFT_REMOTE_BUNDLE_URL` and
`NIGHTSHIFT_REMOTE_BUNDLE_SHA256` instead. Set the address in guided setup or
with `NIGHTSHIFT_REMOTE_TUNNEL_ORIGIN`. The tunnel origin is the
public HTTPS **API** origin; it must forward the workspace tunnel WebSocket
endpoint. Also configure `--workspace-origin` and `--tunnel-egress` as above.
The first attach or thread start installs and launches T3 and the agent
using a short-lived credential delivered on stdin. Runtime and project state
are kept under persistent `/data` on InstaBox or `/workspaces` in Codespaces.
The agent and T3 only listen on loopback; no provider port is made public.
After a tunnel expires or a workspace restarts, attach again to recreate
its tunnel. Do not assume egress enforcement outside Kubernetes.

For faster first attach on InstaBox, prepare an optional runtime base with
the same URL and SHA-256 configured in nightshiftd:

~~~sh
bash scripts/dev/instabox-runtime-snapshot.sh "$BUNDLE_URL" "$BUNDLE_SHA256"
~~~

Run this once per connected InstaBox account when changing the runtime
bundle. For each invocation, set `INSTABOX_API_KEY` to that account's key
without putting it in the command line. The builder looks up, creates, and
prunes snapshots only in the account authenticated by that key. Use a free
account with no active allocations. The key needs machine and snapshot
management scopes. The builder uses the plan's one box
temporarily and needs a spare snapshot slot (the free plan allows five).
It saves software only from a dedicated builder, discards its `/data` disk,
and prunes older Nightshift runtime bases only after the new one is ready.
Nightshift selects only a matching private, root-only snapshot. If none is
available or the create is rejected before allocation, bootstrap downloads
the bundle as before. Workspace checkouts, tunnel tokens, and account logins
are still created separately on attach. See the
[InstaBox snapshot documentation](https://instabox.sh/docs/snapshots.md).

InstaBox reports its published machine/storage usage and quota; the daemon
limits its own starts to 3/minute, 50/hour and 100/day per connected account.
Other clients also consume these budgets; honor the provider's retry guidance.
Codespaces reports its visible allocation count and current-month usage
by SKU when its token can read GitHub's enhanced billing report. It does not
infer included personal quota or remaining credits.
Stopping Codespaces preserves its disk subject to the provider's configured
retention; GitHub does not offer VM suspension.

If a create remains `create_unresolved`, inspect the provider's console
using the same account. Codespaces will never replay an uncertain create.
Startup recovery can adopt a unique marker and repository match. Otherwise
use the authenticated `POST /v1/workspace-sessions/{id}/resolve`:

- `{"action":"adopt","externalId":"MY-CODESPACE-NAME"}` binds the named
  allocation after checking that the same account can access it and it belongs
  to the requested repository.
- `{"action":"abandon"}` removes the pending record only. Verify and clean up
  any provider-side allocation first; abandoning never deletes it.

### Live smoke test

With the daemon configured and the bearer token and provider key loaded into
the environment, run:

~~~sh
export NIGHTSHIFT_API=https://api.example.com
bash scripts/dev/remote-workspace-smoke.sh instabox OWNER/PUBLIC-REPO
bash scripts/dev/remote-workspace-smoke.sh github-codespaces OWNER/REPO
~~~

The script requires `NIGHTSHIFT_TOKEN` and `NIGHTSHIFT_SANDBOX_KEY` and uses
the provider account Secret path. To explicitly allow a potentially paid
launch (including Codespaces, whose free balance isn't reported), set
`NIGHTSHIFT_SMOKE_ALLOW_PAID=1`. It creates, runs a command, attaches,
stops, resumes and reattaches, then deletes its test allocation. These
commands can consume quota or incur charges. No live provider credentials
were available for development; the live smoke tests were not run.
