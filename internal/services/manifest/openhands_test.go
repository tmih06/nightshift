package manifest

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type openhandsDocument struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Replicas           int `yaml:"replicas"`
		SandboxTemplateRef struct {
			Name string `yaml:"name"`
		} `yaml:"sandboxTemplateRef"`
		NetworkPolicy struct {
			Ingress []struct {
				Ports []struct {
					Port int `yaml:"port"`
				} `yaml:"ports"`
			} `yaml:"ingress"`
			Egress []any `yaml:"egress"`
		} `yaml:"networkPolicy"`
		PodTemplate struct {
			Spec struct {
				Containers []struct {
					Name    string   `yaml:"name"`
					Image   string   `yaml:"image"`
					Command []string `yaml:"command"`
					Env     []struct {
						Name      string `yaml:"name"`
						Value     string `yaml:"value"`
						ValueFrom struct {
							SecretKeyRef struct {
								Name string `yaml:"name"`
								Key  string `yaml:"key"`
							} `yaml:"secretKeyRef"`
						} `yaml:"valueFrom"`
					} `yaml:"env"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"podTemplate"`
		Template struct {
			Spec struct {
				Containers []struct {
					Name    string   `yaml:"name"`
					Image   string   `yaml:"image"`
					Command []string `yaml:"command"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

func openhandsDocuments(t *testing.T) map[string]openhandsDocument {
	t.Helper()
	f, err := os.Open("../../../k8s/openhands.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close openhands.yaml: %v", err)
		}
	}()
	out := map[string]openhandsDocument{}
	dec := yaml.NewDecoder(f)
	for {
		var doc openhandsDocument
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		out[doc.Kind+"/"+doc.Metadata.Name] = doc
	}
	return out
}

func TestOpenHandsSandboxPoolUsesThePinnedAgentServer(t *testing.T) {
	docs := openhandsDocuments(t)
	tpl := docs["SandboxTemplate/openhands-template"]
	pool := docs["SandboxWarmPool/openhands-pool"]
	if pool.Spec.Replicas != 2 || pool.Spec.SandboxTemplateRef.Name != "openhands-template" {
		t.Errorf("pool: %+v", pool.Spec)
	}
	if len(tpl.Spec.PodTemplate.Spec.Containers) != 1 {
		t.Fatalf("template containers: %+v", tpl.Spec.PodTemplate.Spec.Containers)
	}
	c := tpl.Spec.PodTemplate.Spec.Containers[0]
	if c.Image != "ghcr.io/openhands/agent-server:1.71.1-python" {
		t.Errorf("agent image = %q", c.Image)
	}
	if len(c.Command) != 3 || !strings.Contains(c.Command[2], "openhands-agent-server") || !strings.Contains(c.Command[2], "--host 0.0.0.0") {
		t.Errorf("agent command does not start the server for nightshiftd: %#v", c.Command)
	}
	keys := map[string]string{}
	for _, env := range c.Env {
		keys[env.Name] = env.ValueFrom.SecretKeyRef.Key
		if env.Value != "" {
			t.Errorf("%s is a literal in the image environment", env.Name)
		}
	}
	if keys["OH_SESSION_API_KEYS_0"] != "session-key" || keys["OH_SECRET_KEY"] != "encryption-key" {
		t.Errorf("secret refs = %#v", keys)
	}
	ports := map[int]bool{}
	for _, rule := range tpl.Spec.NetworkPolicy.Ingress {
		for _, port := range rule.Ports {
			ports[port.Port] = true
		}
	}
	if !ports[8000] || !ports[8001] || len(tpl.Spec.NetworkPolicy.Egress) != 1 {
		t.Errorf("network policy = %+v", tpl.Spec.NetworkPolicy)
	}
}

func TestOpenHandsCanvasIsAStaticFrontendProxiedToNightshiftd(t *testing.T) {
	docs := openhandsDocuments(t)
	dep := docs["Deployment/openhands-canvas"]
	if len(dep.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("canvas containers: %+v", dep.Spec.Template.Spec.Containers)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if c.Image != "ghcr.io/tmih06/nightshift-openhands-canvas:latest" {
		t.Errorf("canvas image = %q", c.Image)
	}
	command := strings.Join(c.Command, "\n")
	for _, want := range []string{
		"/opt/agent-canvas/static-server.mjs",
		"/api=http://nightshiftd.nightshift.svc:7777",
		"/sockets=http://nightshiftd.nightshift.svc:7777",
		"/server_info=http://nightshiftd.nightshift.svc:7777",
	} {
		if !strings.Contains(command, want) {
			t.Errorf("canvas command lacks %s", want)
		}
	}
}
