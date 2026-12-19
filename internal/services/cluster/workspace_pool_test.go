package cluster

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func workspaceTestReply(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Error(err)
	}
}

func TestWorkspacePoolRequiresReadyStandby(t *testing.T) {
	for _, tc := range []struct {
		name, size, pool, body, want string
		code                         int
	}{
		{"small ready", "Small", "t3-small-pool", `{"status":{"readyReplicas":1}}`, "t3-small-pool", http.StatusOK},
		{"medium empty", "Medium", "t3-medium-pool", `{"status":{"readyReplicas":0}}`, "", http.StatusOK},
		{"pool not installed", "Small", "t3-small-pool", "{}", "", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := WorkspaceRegistry{kube: watchClient(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != workspaceExtensionsAPI+"sandboxwarmpools/"+tc.pool {
					t.Errorf("unexpected pool path: %s", req.URL.Path)
				}
				w.WriteHeader(tc.code)
				workspaceTestReply(t, w, tc.body)
			})}
			pool, err := r.workspaceWarmPool(t.Context(), tc.size)
			if err != nil || pool != tc.want {
				t.Fatalf("pool = %q, %v; want %q", pool, err, tc.want)
			}
			if pool == "" {
				return
			}
			spec, err := json.Marshal(workspaceClaimManifest("workspace-id", pool)[wsSpec])
			if err != nil {
				t.Fatal(err)
			}
			if string(spec) != `{"warmPoolRef":{"name":"`+pool+`"}}` {
				t.Fatalf("claim configuration would bypass warm adoption: %v", spec)
			}
		})
	}
}

func TestPooledWorkspaceGatewayChecksOwnership(t *testing.T) {
	const id = "workspace-111111111111111111111111"
	const sandbox = "t3-small-pool-abcde"
	for _, tc := range []struct {
		name, recordUID, boxOwner, podOwner, mode string
		want                                      error
	}{
		{"registered", "claim-uid", "claim-uid", "box-uid", "Running", nil},
		{"different claim", "other", "claim-uid", "box-uid", "Running", v1.ErrWorkspaceNotFound},
		{"unclaimed standby", "claim-uid", "pool-uid", "box-uid", "Running", v1.ErrWorkspaceNotReady},
		{"different sandbox", "claim-uid", "claim-uid", "old-box-uid", "Running", v1.ErrWorkspaceNotReady},
		{"suspended", "claim-uid", "claim-uid", "box-uid", "Suspended", v1.ErrWorkspaceNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record, err := encodeWorkspaceRecord(workspaceRecord{Sandbox: sandbox, ClaimUID: tc.recordUID})
			if err != nil {
				t.Fatal(err)
			}
			r := WorkspaceRegistry{kube: watchClient(t, func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case workspaceCoreAPI + "persistentvolumeclaims/" + id:
					w.WriteHeader(http.StatusNotFound)
				case workspaceExtensionsAPI + "sandboxclaims/" + id:
					workspaceTestReply(t, w, `{"metadata":{"uid":"claim-uid"},"status":{"sandbox":{"name":"`+sandbox+`"}}}`)
				case workspaceCoreAPI + "persistentvolumeclaims/workspace-" + sandbox:
					pvc := workspacePVC{}
					pvc.Metadata.Labels = map[string]string{workspaceLabel: id}
					pvc.Metadata.Annotations = map[string]string{workspaceAnnotation: record}
					if err := json.NewEncoder(w).Encode(pvc); err != nil {
						t.Error(err)
					}
				case workspaceSandboxAPI + sandbox:
					workspaceTestReply(t, w, `{"metadata":{"name":"`+sandbox+`","uid":"box-uid","ownerReferences":[{"kind":"SandboxClaim","name":"`+id+`","uid":"`+tc.boxOwner+`","controller":true}]},"spec":{"operatingMode":"`+tc.mode+`"}}`)
				case workspaceCoreAPI + "pods/" + sandbox:
					workspaceTestReply(t, w, `{"metadata":{"name":"`+sandbox+`","uid":"pod-uid","labels":{"`+workspaceLabel+`":"t3-pool"},"ownerReferences":[{"kind":"Sandbox","name":"`+sandbox+`","uid":"`+tc.podOwner+`","controller":true}]},"status":{"podIP":"10.0.0.30","conditions":[{"type":"Ready","status":"True"}]}}`)
				default:
					t.Errorf("unexpected resource: %s", req.URL.Path)
					http.NotFound(w, req)
				}
			})}
			target, uid, err := r.WorkspaceTarget(t.Context(), id)
			if !errors.Is(err, tc.want) {
				t.Fatalf("target %q, UID %q, error %v; want %v", target, uid, err, tc.want)
			}
			if tc.want == nil && (target != "10.0.0.30:3773" || uid != "pod-uid") {
				t.Errorf("wrong target: %q, %q", target, uid)
			}
		})
	}
}
