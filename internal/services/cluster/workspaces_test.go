package cluster

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const testStandby = "t3-small-pool-standby"

const workspaceKubectl = `
set -eu
while [ "$1" != "-n" ]; do shift; done
shift 2
[ "${WORKSPACE_POOL:-}" = warm ] && standby=t3-small-pool-standby || standby=
cd "$WORKSPACE_FIXTURE"
missing() { echo '(NotFound)' >&2; exit 1; }
owner() { printf '{"controller":true,"kind":"%s","name":"%s","uid":"%s"}' "$@"; }
case "$1 $2" in
  "get sandboxwarmpools.extensions.agents.x-k8s.io")
    [ -n "$standby" ] && echo '{"status":{"readyReplicas":1}}' || echo '{"status":{"readyReplicas":0}}'
    exit ;;
  "create -f")
    manifest=$(cat)
    case "$manifest" in
      *'"kind":"SandboxClaim"'*)
        printf '%s' "$manifest" > claim
        sed -n 's/.*"name":"\(workspace-[0-9a-f]*\)".*/\1/p' claim > id
        echo Running > mode ;;
      *'"kind":"PersistentVolumeClaim"'*)
        printf '%s' "$manifest" > pvc
        sed -n 's/.*"name":"\(workspace-[0-9a-f]*\)".*/\1/p' pvc > id ;;
      *'"kind":"Sandbox"'*)
        printf '%s' "$manifest" > sandbox
        echo Running > mode ;;
      *) exit 1 ;;
    esac
    exit ;;
esac
id=$(cat id)
box="${standby:-$id}"
pvc_name="$id"
[ -z "$standby" ] || pvc_name="workspace-$standby"
pod() {
  label="$id"
  [ -z "$standby" ] || label=t3-pool
  printf '{"metadata":{"name":"%s","uid":"pod-uid","labels":{"nightshift.dev/workspace-session":"%s"},"ownerReferences":[%s]},"status":{"podIP":"10.0.0.30","conditions":[{"type":"Ready","status":"True"}]}}' \
    "$box" "$label" "$(owner Sandbox "$box" box-uid)"
}
volume() {
  if [ ! -f record ] && [ -f pvc ]; then
    sed 's/"metadata":{/"metadata":{"creationTimestamp":"2025-01-01T00:00:00Z",/' pvc
    return
  fi
  printf '{"metadata":{"name":"%s","creationTimestamp":"2025-01-01T00:00:00Z","labels":{"nightshift.dev/workspace-session":"%s"},"annotations":{"nightshift.dev/workspace-record":"%s"},"ownerReferences":[%s]}}' \
    "$pvc_name" "$id" "$(sed 's/"/\\"/g' record)" "$(owner Sandbox "$box" box-uid)"
}
case "$1 $2" in
  "get pvc")
    case "$3" in
      -l) [ "$4" = nightshift.dev/workspace-session ]; printf '{"items":[%s]}' "$(volume)" ;;
      "$pvc_name")
        if [ -n "$standby" ] && [ ! -f record ]; then
          printf '{"metadata":{"name":"%s","ownerReferences":[%s]}}' \
            "$pvc_name" "$(owner Sandbox "$box" "${WORKSPACE_PVC_OWNER:-box-uid}")"
        else volume
        fi ;;
      *) missing ;;
    esac ;;
  "get sandboxclaims.extensions.agents.x-k8s.io")
    [ "$3" = "$id" ] && [ -f claim ] || missing
    printf '{"metadata":{"uid":"claim-uid"},"status":{"sandbox":{"name":"%s"}}}' "$box" ;;
  "get sandboxes.agents.x-k8s.io")
    [ "$3" = "$box" ] && [ -f mode ] || missing
    printf '{"metadata":{"name":"%s","uid":"box-uid","resourceVersion":"7","labels":{"nightshift.dev/workspace-session":"%s"},"ownerReferences":[%s]},"spec":{"operatingMode":"%s"}}' \
      "$box" "$id" "$(owner SandboxClaim "$id" claim-uid)" "$(cat mode)" ;;
  "get pod")
    [ "$3" = "$box" ] && [ -f mode ] || missing
    [ "$(cat mode)" = Running ] || [ "${WORKSPACE_KEEP_POD:-}" = yes ] || missing
    pod ;;
  "get pods")
    [ "$3 $4" = "-l nightshift.dev/workspace-session" ]
    printf '{"items":[%s]}' "$(if [ -f mode ] && [ "$(cat mode)" = Running ]; then pod; fi)" ;;
  "patch pvc")
    [ "$3" = "$pvc_name" ]
    printf '%s' "$6" > registration
    sed -n 's/.*"nightshift.dev\/workspace-record":"\(.*\)"},"labels".*/\1/p' registration | sed 's/\\"/"/g' > record
    [ -s record ] ;;
  "patch sandboxes.agents.x-k8s.io")
    [ "$3" = "$box" ]
    printf '%s' "$6" > mode-patch
    sed -n 's/.*"operatingMode":"\([^"]*\)".*/\1/p' mode-patch > mode ;;
  "annotate pvc")
    [ "$3" = "$pvc_name" ]
    printf '%s' "${5#nightshift.dev/workspace-record=}" > record ;;
  "delete sandboxes.agents.x-k8s.io")
    [ "$3 $4 $5" = "$id --ignore-not-found --wait=false" ]
    rm mode ;;
  "delete sandboxclaims.extensions.agents.x-k8s.io")
    [ "$3 $4 $5" = "$id --ignore-not-found --wait=false" ]
    rm claim ;;
  "exec $box")
    if [ "$4" = sh ]; then
      [ "$5" = -ec ] && [ "$7" = checkout ]
      printf '%s\n' "$8" "$9" > checkout
      [ "${WORKSPACE_CHECKOUT_FAIL:-}" != yes ] || { echo 'git fetch failed' >&2; exit 1; }
    else
      [ "$4 $5" = "node /opt/t3code/apps/server/dist/bin.mjs" ]
      case "$6 $7" in
        "auth pairing") [ "$8 $9 ${10} ${11}" = "create --ttl 2m --json" ]; echo '{"credential":"test-pairing-code"}' ;;
        "project add") [ "$8" = /home/node/workspace/project ]; echo 'An active project already exists' >&2; exit 1 ;;
        *) exit 1 ;;
      esac
    fi ;;
  "exec -i")
    [ "$3 $4 $5 $6 $7 $8 $9" = "$box -- node /opt/t3code/apps/server/dist/bin.mjs thread start --json" ]
    [ "${10} ${11} ${12} ${13} ${14} ${15}" = '--provider opencode --model opencode/muse-ember-1.1-free /home/node/workspace/project -' ]
    cat > prompt
    echo '{"threadId":"native-thread"}' ;;
  *) echo "unexpected kubectl operation: $*" >&2; exit 1 ;;
esac
`

func workspaceFixture(t *testing.T, pool string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WORKSPACE_FIXTURE", dir)
	t.Setenv("WORKSPACE_POOL", pool)
	stubKubectl(t, workspaceKubectl)
	return dir
}

func workspaceInput() v1.WorkspaceRequest {
	return v1.WorkspaceRequest{
		Name: "  Review the project  ", Repo: "octocat/Hello-World", Ref: "master",
		Size: "Small", Agent: "opencode", Model: "opencode/muse-ember-1.1-free",
	}
}

func readWorkspaceFixture(t *testing.T, dir, name string) string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Errorf("open workspace fixture: %v", err)
		return ""
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Errorf("close workspace fixture: %v", err)
		}
	}()
	data, err := root.ReadFile(name)
	if err != nil {
		t.Errorf("read %s: %v", name, err)
	}
	return string(data)
}

func checkWorkspaceState(t *testing.T, workspace v1.Workspace, err error, want v1.Workspace) {
	t.Helper()
	if err != nil || workspace.ID != want.ID || workspace.Status != want.Status || workspace.Spec != want.Spec ||
		workspace.Resources != want.Resources || !workspace.CreatedAt.Equal(want.CreatedAt) {
		t.Errorf("workspace = %+v, %v; want %+v", workspace, err, want)
	}
}

func TestWorkspaceRegistryLifecycle(t *testing.T) {
	for _, pool := range []string{"cold", "warm"} {
		t.Run(pool, func(t *testing.T) {
			dir := workspaceFixture(t, pool)
			ctx := t.Context()
			r := &WorkspaceRegistry{}
			input := workspaceInput()
			created, err := r.CreateWorkspace(ctx, input)
			if err != nil || !workspaceID.MatchString(created.ID) || created.Status != workspaceReady {
				t.Errorf("create workspace = %+v, %v", created, err)
				return
			}
			if created.Spec.Name != "Review the project" || created.Spec.Repo != input.Repo ||
				created.Resources.CPU != "1" || created.Resources.Memory != "8Gi" || created.CreatedAt.IsZero() {
				t.Errorf("created workspace = %+v", created)
			}
			checkWorkspaceStorage(t, dir, created.ID, pool, input)
			checkWorkspaceGateway(t, r, dir, created.ID)

			const renamed = "Review again"
			got, err := r.RenameWorkspace(ctx, created.ID, " "+renamed+" ")
			want := created
			want.Spec.Name = renamed
			checkWorkspaceState(t, got, err, want)
			list, err := (&WorkspaceRegistry{}).Workspaces(ctx)
			if err != nil || len(list.Sessions) != 1 || len(list.Sizes) != 2 {
				t.Errorf("list = %+v, %v", list, err)
			} else {
				checkWorkspaceState(t, list.Sessions[0], nil, want)
			}

			checkWorkspaceStopAndReopen(t, r, dir, want, pool)
		})
	}
}

func checkWorkspaceStorage(t *testing.T, dir, id, pool string, spec v1.WorkspaceRequest) {
	t.Helper()
	if pool == "warm" {
		checkClaimedWorkspaceStorage(t, dir, id, spec)
		return
	}
	createdPVC := readWorkspaceFixture(t, dir, "pvc")
	if !strings.Contains(createdPVC, `"storage":"5Gi"`) {
		t.Errorf("cold workspace PVC did not request 5Gi: %s", createdPVC)
	}
	sandbox := readWorkspaceFixture(t, dir, "sandbox")
	for _, want := range []string{`"claimName":"` + id + `"`, `"automountServiceAccountToken":false`,
		`"name":"WORKSPACE_REPO","value":"` + spec.Repo + `"`, `"name":"WORKSPACE_REF","value":"` + spec.Ref + `"`} {
		if !strings.Contains(sandbox, want) {
			t.Errorf("cold sandbox manifest missing %q", want)
		}
	}
}

func checkClaimedWorkspaceStorage(t *testing.T, dir, id string, spec v1.WorkspaceRequest) {
	t.Helper()
	claim := readWorkspaceFixture(t, dir, "claim")
	if !strings.Contains(claim, `"warmPoolRef":{"name":"t3-small-pool"}`) {
		t.Errorf("claim did not request the Small warm pool: %s", claim)
	}
	if got := readWorkspaceFixture(t, dir, "checkout"); got != spec.Repo+"\n"+spec.Ref+"\n" {
		t.Errorf("claimed pod checkout = %q", got)
	}
	var registered workspacePVC
	if err := json.Unmarshal([]byte(readWorkspaceFixture(t, dir, "registration")), &registered); err != nil {
		t.Errorf("decode pooled volume registration: %v", err)
	}
	record, err := workspaceRecordOf(registered)
	if err != nil || registered.Metadata.Labels[workspaceLabel] != id || record.Sandbox != testStandby || record.ClaimUID != "claim-uid" {
		t.Errorf("volume registration = %+v, record = %+v, %v", registered, record, err)
	}
}

func checkWorkspaceGateway(t *testing.T, r *WorkspaceRegistry, dir, id string) {
	t.Helper()
	ctx := t.Context()
	target, uid, err := r.WorkspaceTarget(ctx, id)
	if err != nil || target != "10.0.0.30:3773" || uid != "pod-uid" {
		t.Errorf("gateway target = %q, %q, %v", target, uid, err)
	}
	if _, err := r.WorkspacePair(ctx, id, "old-pod"); !errors.Is(err, v1.ErrWorkspaceNotReady) {
		t.Errorf("pair with stale pod UID: %v", err)
	}
	if credential, err := r.WorkspacePair(ctx, id, uid); credential != "test-pairing-code" || err != nil {
		t.Errorf("pairing = %q, %v", credential, err)
	}
	const prompt = "Review the changes\nKeep the repository intact."
	if thread, err := r.WorkspaceThread(ctx, id, prompt); thread.ID != "native-thread" || err != nil {
		t.Errorf("start thread = %+v, %v", thread, err)
	}
	if got := readWorkspaceFixture(t, dir, "prompt"); got != prompt {
		t.Errorf("prompt forwarded to T3 = %q, want %q", got, prompt)
	}
}

func checkWorkspaceStopAndReopen(t *testing.T, r *WorkspaceRegistry, dir string, want v1.Workspace, pool string) {
	t.Helper()
	ctx := t.Context()
	id := want.ID
	if pool == "warm" {
		t.Setenv("WORKSPACE_KEEP_POD", "yes")
	}
	stopped, err := r.StopWorkspace(ctx, id)
	if pool == "warm" {
		want.Status = "stopping"
		checkWorkspaceState(t, stopped, err, want)
		if patch := readWorkspaceFixture(t, dir, "mode-patch"); !strings.Contains(patch, `"resourceVersion":"7"`) ||
			!strings.Contains(patch, `"operatingMode":"Suspended"`) {
			t.Errorf("stop must suspend the claimed sandbox: %s", patch)
		}
		if _, err := r.ReopenWorkspace(ctx, id); !errors.Is(err, v1.ErrWorkspaceStopping) {
			t.Errorf("reopen while suspended pod remains: %v", err)
		}
		t.Setenv("WORKSPACE_KEEP_POD", "")
		stopped, err = r.Workspace(ctx, id)
	}
	want.Status = "stopped"
	checkWorkspaceState(t, stopped, err, want)
	if _, _, err := r.WorkspaceTarget(ctx, id); !errors.Is(err, v1.ErrWorkspaceNotReady) {
		t.Errorf("gateway routed to stopped workspace: %v", err)
	}
	reopened, err := (&WorkspaceRegistry{}).ReopenWorkspace(ctx, id)
	want.Status = workspaceReady
	checkWorkspaceState(t, reopened, err, want)
	if pool == "warm" {
		if patch := readWorkspaceFixture(t, dir, "mode-patch"); !strings.Contains(patch, `"operatingMode":"Running"`) {
			t.Errorf("reopen did not resume the adopted sandbox: %s", patch)
		}
	}
}

func TestWorkspaceRegistryRejectsInvalidRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*v1.WorkspaceRequest)
	}{
		{"blank name", func(s *v1.WorkspaceRequest) { s.Name = "  " }},
		{"repository URL", func(s *v1.WorkspaceRequest) { s.Repo = "https://other.test/org/repo" }},
		{"relative repository", func(s *v1.WorkspaceRequest) { s.Repo = "../repo" }},
		{"untrusted ref", func(s *v1.WorkspaceRequest) { s.Ref = "--upload-pack=other" }},
		{"unknown size", func(s *v1.WorkspaceRequest) { s.Size = "Large" }},
		{"agent too long", func(s *v1.WorkspaceRequest) { s.Agent = strings.Repeat("a", 121) }},
		{"model too long", func(s *v1.WorkspaceRequest) { s.Model = strings.Repeat("m", 201) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := workspaceInput()
			tc.edit(&input)
			if _, err := (&WorkspaceRegistry{}).CreateWorkspace(t.Context(), input); !errors.Is(err, v1.ErrInvalidWorkspace) {
				t.Errorf("invalid request returned %v", err)
			}
		})
	}
	if _, err := (&WorkspaceRegistry{}).RenameWorkspace(t.Context(), "not-a-session", " "); !errors.Is(err, v1.ErrInvalidWorkspace) {
		t.Errorf("invalid rename returned %v", err)
	}
	if _, err := (&WorkspaceRegistry{}).Workspace(t.Context(), "not-a-session"); !errors.Is(err, v1.ErrWorkspaceNotFound) {
		t.Errorf("invalid ID lookup returned %v", err)
	}
}

func TestWorkspaceWarmClaimCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, env, value, message string
	}{
		{"foreign PVC", "WORKSPACE_PVC_OWNER", "foreign-box", "no unused sandbox volume"},
		{"failed checkout", "WORKSPACE_CHECKOUT_FAIL", "yes", "git fetch failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workspaceFixture(t, "warm")
			t.Setenv(tc.env, tc.value)
			created, err := (&WorkspaceRegistry{}).CreateWorkspace(t.Context(), workspaceInput())
			if err == nil || !strings.Contains(err.Error(), tc.message) || created.ID != "" {
				t.Errorf("failed warm allocation = %+v, %v; want %q", created, err, tc.message)
			}
			for _, path := range []string{"claim", "registration"} {
				if _, err := os.Stat(filepath.Join(dir, path)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("failed allocation left %s: %v", path, err)
				}
			}
			if tc.env == "WORKSPACE_PVC_OWNER" {
				if _, err := os.Stat(filepath.Join(dir, "checkout")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("attempted checkout on another sandbox's PVC: %v", err)
				}
			}
		})
	}
}
