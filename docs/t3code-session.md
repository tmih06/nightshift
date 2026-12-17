# T3 Code session on kind

Nightshiftd's `/v1/workspace-sessions` API creates, lists, renames, stops,
and reopens workspace sandboxes. Each session has its own PVC; stopping a
session removes its sandbox but keeps its workspace and registry entry.
The API supports public GitHub repositories and a ref (or the default
branch), OpenCode Ember 1.1 Free, and Small (1 CPU, 4 GiB) and Medium
(2 CPU, 8 GiB) limits. Load the local T3 image into kind before creating
sessions. The browser gateway is not part of this API yet.

## Standalone smoke test

This is a single-session development fixture, not the Nightshift session API.
It builds the T3 Code server and web client from the same pinned upstream
commit. There is no fork; see [the patch workflow](../web/t3code-patches/README.md)
for Nightshift-specific changes.

With kind v0.30.0 and kubectl v1.34.0 on PATH, create the cluster and install
the sandbox controller if they don't already exist:

```sh
kind create cluster --name agent-sandbox --image kindest/node:v1.34.0
kubectl --context kind-agent-sandbox apply -f https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.11/sandbox-with-extensions.yaml
kubectl --context kind-agent-sandbox -n agent-sandbox-system rollout status deploy/agent-sandbox-controller
```

Run `make up` with `OPENCODE_API_KEY` supplied securely to the setup process
if using a key. The egress setup stores it at the proxy; the sandbox receives
only the placeholder and the proxy's public CA. Do not put credentials in the
manifest, image, or T3 Code settings.

```sh
git submodule update --init web/t3code
make t3code-image
kind load docker-image nightshift-t3:phase1 --name agent-sandbox
kubectl --context kind-agent-sandbox apply -f k8s/t3code-session.yaml
kubectl --context kind-agent-sandbox -n nightshift wait --for=condition=Ready pod/t3-phase1 --timeout=120s
kubectl --context kind-agent-sandbox -n nightshift port-forward pod/t3-phase1 3773:3773
```

Use T3 Code's one-time pairing flow to open the browser session. The fixture
enables OpenCode; select `opencode/muse-ember-1.1-free` in T3 Code before
sending a prompt. Use `/home/node/workspace/project` for the project; the PVC
also stores T3 Code and OpenCode state outside that project directory.
Deleting the pod, but not the Sandbox or PVC, lets the controller replace it
with the same data. Stop the port-forward and start it again after replacement.

To clean up, delete the Sandbox and then the PVC. Deleting the PVC removes the
session's transcript and working files:

```sh
kubectl --context kind-agent-sandbox -n nightshift delete sandbox t3-phase1
kubectl --context kind-agent-sandbox -n nightshift delete pvc t3-phase1
```
