package manifest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

// A NetworkPolicy with an empty podSelector isolates every pod in the
// namespace for the policy's types. sandbox-egress-proxy-access once selected
// everything, which silently cut the credential refresher off from DNS and
// the internet. Policies in nightshift must name the pods they cover.
func TestNamespacePoliciesNeverSelectEveryPod(t *testing.T) {
	root, err := os.OpenRoot("../../../k8s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Errorf("close k8s root: %v", err)
		}
	})
	for _, file := range []string{"egress.yaml", "auth.yaml", "warmpool.yaml", "nightshiftd.yaml", "openhands.yaml"} {
		raw, err := root.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		for {
			var doc struct {
				Kind     string `yaml:"kind"`
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
				Spec struct {
					PodSelector struct {
						MatchLabels      map[string]string `yaml:"matchLabels"`
						MatchExpressions []any             `yaml:"matchExpressions"`
					} `yaml:"podSelector"`
				} `yaml:"spec"`
			}
			if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			sel := doc.Spec.PodSelector
			if doc.Kind == "NetworkPolicy" && len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0 {
				t.Errorf("%s: NetworkPolicy %q selects every pod in its namespace", file, doc.Metadata.Name)
			}
		}
	}
}

// Every SandboxTemplate must override agent-sandbox's default 0.0.0.0/0 egress
// policy so warm-pool sandboxes can reach only the egress proxy on TCP 8080
// (matching sandbox-volume-egress).
func TestWarmPoolTemplatesRestrictEgressToTheProxy(t *testing.T) {
	raw, err := os.ReadFile("../../../k8s/warmpool.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	templates := 0
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				NetworkPolicyManagement string `yaml:"networkPolicyManagement"`
				NetworkPolicy           *struct {
					Ingress []any `yaml:"ingress"`
					Egress  []struct {
						To []struct {
							IPBlock           any            `yaml:"ipBlock"`
							NamespaceSelector map[string]any `yaml:"namespaceSelector"`
							PodSelector       map[string]any `yaml:"podSelector"`
						} `yaml:"to"`
						Ports []struct {
							Protocol string `yaml:"protocol"`
							Port     int    `yaml:"port"`
						} `yaml:"ports"`
					} `yaml:"egress"`
				} `yaml:"networkPolicy"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if doc.Kind != "SandboxTemplate" {
			continue
		}
		templates++
		name := doc.Metadata.Name
		if doc.Spec.NetworkPolicyManagement != "Managed" {
			t.Errorf("%s: networkPolicyManagement = %q, want Managed", name, doc.Spec.NetworkPolicyManagement)
		}
		np := doc.Spec.NetworkPolicy
		if np == nil {
			t.Errorf("%s: missing spec.networkPolicy (controller default allows 0.0.0.0/0)", name)
			continue
		}
		if len(np.Ingress) != 0 {
			t.Errorf("%s: spec.networkPolicy.ingress = %v, want empty", name, np.Ingress)
		}
		if len(np.Egress) != 1 || len(np.Egress[0].To) != 1 || len(np.Egress[0].Ports) != 1 {
			t.Errorf("%s: spec.networkPolicy.egress = %+v, want single proxy rule", name, np.Egress)
			continue
		}
		to := np.Egress[0].To[0]
		port := np.Egress[0].Ports[0]
		nsLabels, nsOK := to.NamespaceSelector["matchLabels"].(map[string]any)
		podLabels, podOK := to.PodSelector["matchLabels"].(map[string]any)
		if to.IPBlock != nil || !nsOK || !podOK ||
			nsLabels["kubernetes.io/metadata.name"] != "nightshift-egress" ||
			podLabels["app"] != "egress-proxy" ||
			port.Protocol != "TCP" || port.Port != 8080 {
			t.Errorf("%s: egress rule = %+v, want only nightshift-egress/egress-proxy TCP 8080", name, np.Egress[0])
		}
	}
	if templates == 0 {
		t.Fatal("k8s/warmpool.yaml has no SandboxTemplate")
	}
}
