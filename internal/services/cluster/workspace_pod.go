package cluster

import v1 "github.com/tmih06/nightshift/api/v1"

const (
	wsAnnotations        = "annotations"
	workspaceFailedPhase = "Failed"
	wsName               = "name"
	wsPullNever          = "Never"
	wsValue              = "value"
	wsResources          = "resources"
	wsRequests           = "requests"
	wsCPU                = "cpu"
	wsMemory             = "memory"
	wsPVC                = "persistentVolumeClaim"
	wsClaim              = "claimName"
	wsAPIVersion         = "apiVersion"
	wsKind               = "kind"
	wsSandbox            = "Sandbox"
	wsSpec               = "spec"
)

const workspaceCheckout = `
if [ ! -d /home/node/workspace/project ]; then
  checkout=$(mktemp -d /home/node/workspace/.checkout.XXXXXXXX)
  trap 'rm -rf -- "$checkout"' EXIT
  export GIT_TERMINAL_PROMPT=0
  git -C "$checkout" init
  git -C "$checkout" remote add origin "https://github.com/$WORKSPACE_REPO"
  git -C "$checkout" fetch --depth 1 origin "${WORKSPACE_REF:-HEAD}"
  git -C "$checkout" checkout --detach FETCH_HEAD
  mv "$checkout" /home/node/workspace/project
  trap - EXIT
fi
`

const workspaceStartup = `
mkdir -p "$T3CODE_HOME/userdata" "$XDG_DATA_HOME" "$XDG_CONFIG_HOME"
settings="$T3CODE_HOME/userdata/settings.json"
if [ ! -f "$settings" ]; then
  printf '%s\n' '{"providerInstances":{"opencode":{"driver":"opencode","enabled":true,"config":{}},"codex":{"driver":"codex","enabled":true,"config":{}}}}' > "$settings"
fi
` + workspaceCheckout + `
cd /home/node/workspace/project
exec node /opt/t3code/apps/server/dist/bin.mjs serve --host 0.0.0.0 --port 3773
`

func workspaceSandboxManifest(id string, spec v1.WorkspaceRequest) map[string]any {
	labels := map[string]string{workspaceLabel: id, "nightshift.dev/volume": id}
	size := workspaceSize(spec.Size)
	container := map[string]any{
		wsName: "t3", "image": "nightshift-t3:phase1", "imagePullPolicy": wsPullNever,
		"workingDir": "/home/node/workspace",
		"command":    []string{"sh", "-ec", workspaceStartup},
		"envFrom":    []any{map[string]any{"configMapRef": map[string]string{wsName: "sandbox-egress-env"}}},
		"env": []map[string]string{
			{wsName: "T3CODE_HOME", wsValue: "/home/node/workspace/.t3"},
			{wsName: "CODEX_HOME", wsValue: "/home/node/workspace/.codex"},
			{wsName: "XDG_DATA_HOME", wsValue: "/home/node/workspace/.local/share"},
			{wsName: "XDG_CONFIG_HOME", wsValue: "/home/node/workspace/.config"},
			{wsName: "OPENCODE_DISABLE_AUTOUPDATE", wsValue: "true"},
			{wsName: "OPENCODE_CONFIG_CONTENT", wsValue: `{"enabled_providers":["opencode"],"model":"opencode/muse-ember-1.1-free","small_model":"opencode/muse-ember-1.1-free"}`},
			{wsName: "WORKSPACE_REPO", wsValue: spec.Repo},
			{wsName: "WORKSPACE_REF", wsValue: spec.Ref},
		},
		"ports":          []map[string]any{{wsName: "t3", "containerPort": 3773}},
		"readinessProbe": map[string]any{"tcpSocket": map[string]string{"port": "t3"}},
		wsResources: map[string]any{
			wsRequests: map[string]string{wsCPU: "250m", wsMemory: "2Gi"},
			"limits":   map[string]string{wsCPU: size.CPU, wsMemory: size.Memory},
		},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false, "capabilities": map[string][]string{"drop": {"ALL"}},
		},
		"volumeMounts": []map[string]any{
			{wsName: "workspace", keyMountPath: "/home/node/workspace"},
			{wsName: EgressCAConfigMap, keyMountPath: egressCAMountDir, "readOnly": true},
		},
	}
	pod := map[string]any{
		"automountServiceAccountToken": false,
		"securityContext": map[string]any{
			"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000,
			"seccompProfile": map[string]string{"type": "RuntimeDefault"},
		},
		"containers": []any{container},
		"volumes": []map[string]any{
			{wsName: "workspace", wsPVC: map[string]string{wsClaim: id}},
			{wsName: EgressCAConfigMap, "configMap": map[string]string{wsName: EgressCAConfigMap}},
		},
	}
	return map[string]any{
		wsAPIVersion: "agents.x-k8s.io/v1beta1", wsKind: wsSandbox,
		metadataField: map[string]any{wsName: id, labelsKey: labels},
		wsSpec: map[string]any{"podTemplate": map[string]any{
			metadataField: map[string]any{labelsKey: labels}, wsSpec: pod,
		}},
	}
}
