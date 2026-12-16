# OpenHands Canvas on Nightshift

Nightshift serves the MIT-licensed OpenHands Agent Canvas while Nightshift
owns the sandboxes underneath it. `web/openhands-canvas` is a git submodule
pinned to upstream OpenHands `v1.54.0`, not a copied snapshot in Nightshift's
diff. `images/openhands-canvas/Dockerfile` builds it into Nightshift's own
static frontend and reverse-proxy image, and `k8s/openhands-setup.sh` builds
and loads `nightshift-openhands-canvas:local` on kind. Outside kind it uses
`ghcr.io/tmih06/nightshift-openhands-canvas:latest` unless `CANVAS_IMAGE`
names another image; `CANVAS_BUILD=1` builds and pushes that image locally.
Its API, runtime, and socket routes point at `nightshiftd`, which implements
the Agent Server-compatible control plane.

The setup script initializes the submodule automatically when needed. For
deep UI or behavior changes, fork OpenHands, point the submodule's `origin`
at that fork, commit the customization in the fork, then commit the updated
submodule gitlink in Nightshift. That keeps Nightshift small while preserving
full control over the Canvas source.

## Run it

```sh
make up
# or, after the rest of Nightshift is installed:
make openhands
```

Then forward the Canvas Service and open the printed address:

```sh
kubectl --context kind-agent-sandbox -n nightshift port-forward \
  svc/openhands-canvas 8080:8080
```

Open <http://127.0.0.1:8080/canvas/>.

`make up` creates the `openhands-session` Secret once. `session-key` is the
key Canvas injects into the frontend and every Agent Server accepts;
`encryption-key` encrypts OpenHands settings and secrets at rest. The key is
scoped to the OpenHands API surface. It is not Nightshift's `/v1` bearer token.
Keep the Canvas behind `kubectl port-forward` or put authenticated TLS in
front of it: the upstream local-deployment model embeds that session key in
the served page.

## Sandbox lifecycle

```mermaid
flowchart LR
  Browser -->|static files| Canvas[OpenHands Canvas pod]
  Browser -->|/api and /sockets| Canvas
  Canvas --> Nightshiftd
  Nightshiftd --> Control[control sandbox]
  Nightshiftd --> One[conversation sandbox A]
  Nightshiftd --> Two[conversation sandbox B]
  One --> Egress[Nightshift egress proxy]
  Two --> Egress
```

1. Server-global pages such as settings, profiles, secrets, skills, plugins,
   and marketplaces are proxied to one `openhands-control` sandbox.
2. Creating a conversation gives it a deterministic `SandboxClaim` in
   `openhands-pool`. The warm-pool controller adopts or starts one upstream
   `ghcr.io/openhands/agent-server:1.71.1-python` pod.
3. Before the create call is forwarded, nightshiftd copies the control
   sandbox's `/home/openhands/.openhands` tree into the conversation sandbox.
   That tree carries user settings, LLM profiles, agent profiles, provider
   connections, secrets, MCP configuration, and plugin choices with their
   original IDs.
4. Conversation-scoped REST calls and `/sockets/session/{id}` or
   `/sockets/events/{id}` are routed by conversation ID to the owning sandbox.
   Batch, search, count, and unload calls are merged across sandboxes.
5. Forks and child conversations stay on the parent's sandbox and are recorded
   on the same claim. Deleting the final conversation on a claim deletes the
   claim; its `shutdownPolicy: Delete` destroys the sandbox and the warm pool
   restocks.

The OpenHands sandboxes use the same `agent-creds` placeholders and
`sandbox-egress-env` proxy configuration as Nightshift's other agent
sandboxes. Their NetworkPolicy admits only nightshiftd to the Agent Server and
editor ports and sends other workload traffic only to the egress proxy.
`openhands-pool` is exempt from nightshift-auth's account-count scaling: its
size belongs to `k8s/openhands.yaml`, because Canvas can also use keys entered
in its own settings.

## OpenCode Go

`k8s/egress-setup.sh` copies a host `OPENCODE_API_KEY` into the proxy's
`egress-secrets` object. Sandbox pods receive only
`OPENCODE_API_KEY=nightshift:secret:OPENCODE_API_KEY`; an OpenCode ACP
subprocess inherits that placeholder, and the proxy replaces it only on
`opencode.ai/inference/`. The public `models.opencode.ai` catalogue is
reachable without a token. OpenCode model IDs are named as the CLI names
them. Nightshift offers only the free `opencode/muse-ember-1.1-free` model,
which runs with the OpenCode key.

The upstream Agent Server image does not preinstall OpenCode, and npm 12
blocks the `opencode-ai` package's postinstall script there. Each sandbox
entrypoint writes `/tmp/opencode-acp`, a launcher that installs the pinned
package on first use and runs its postinstall explicitly. The facade uses
that launcher for OpenCode's default `npx` command in conversation creation
and `/api/acp/models`; an explicitly custom command is left untouched.

## Scope and limits

- The integration uses the MIT-licensed Agent Canvas source and the pinned
  upstream Agent Server image. It does not use OpenHands Cloud or Enterprise
  code, accounts, organizations, billing, hosted automation, or the
  automation service.
- Control-plane state is pod-local. Replacing the control sandbox loses
  settings and profiles that have not been copied into an existing
  conversation sandbox. Durable OpenHands profile storage is future work.
- A conversation sandbox is ephemeral by design. Work that must outlive it
  should be committed or pushed before the conversation is deleted.
- The facade distributes conversations over sandboxes; it is not a general
  OpenHands Cloud implementation.
