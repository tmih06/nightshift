package manifest

import (
	"bytes"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestT3SessionUsesARestrictedPodAndPersistentWorkspace(t *testing.T) {
	raw, err := openRoot(t, "../../../k8s").ReadFile("t3code-session.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var pvc document
	if err := dec.Decode(&pvc); err != nil {
		t.Fatal(err)
	}
	if pvc.Kind != "PersistentVolumeClaim" || pvc.Metadata.Namespace != "nightshift" || pvc.Metadata.Name == "" {
		t.Fatalf("expected a named PVC in nightshift, got %s %+v", pvc.Kind, pvc.Metadata)
	}

	var sandbox struct {
		Kind     string `yaml:"kind"`
		Metadata struct {
			Namespace string `yaml:"namespace"`
		} `yaml:"metadata"`
		Spec struct {
			PodTemplate struct {
				Metadata struct {
					Labels map[string]string `yaml:"labels"`
				} `yaml:"metadata"`
				Spec struct {
					AutomountToken *bool `yaml:"automountServiceAccountToken"`
					Containers     []struct {
						VolumeMounts []struct {
							Name string `yaml:"name"`
							Path string `yaml:"mountPath"`
						} `yaml:"volumeMounts"`
					} `yaml:"containers"`
					Volumes []struct {
						Name string `yaml:"name"`
						PVC  struct {
							ClaimName string `yaml:"claimName"`
						} `yaml:"persistentVolumeClaim"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"podTemplate"`
		} `yaml:"spec"`
	}
	if err := dec.Decode(&sandbox); err != nil {
		t.Fatal(err)
	}
	if sandbox.Kind != "Sandbox" || sandbox.Metadata.Namespace != pvc.Metadata.Namespace {
		t.Fatalf("expected a Sandbox in the PVC's namespace, got %s in %q", sandbox.Kind, sandbox.Metadata.Namespace)
	}
	pod := sandbox.Spec.PodTemplate
	if pod.Metadata.Labels["nightshift.dev/volume"] == "" {
		t.Error("sandbox pod must be selected by sandbox-volume-egress")
	}
	if pod.Spec.AutomountToken == nil || *pod.Spec.AutomountToken {
		t.Error("sandbox pod must not mount a service account token")
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("expected one container, got %d", len(pod.Spec.Containers))
	}
	for _, mount := range pod.Spec.Containers[0].VolumeMounts {
		if mount.Path != "/home/node/workspace" {
			continue
		}
		for _, volume := range pod.Spec.Volumes {
			if volume.Name == mount.Name && volume.PVC.ClaimName == pvc.Metadata.Name {
				return
			}
		}
	}
	t.Error("workspace is not mounted from the session PVC")
}
