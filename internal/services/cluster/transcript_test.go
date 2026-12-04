package cluster

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestStateMountIsAddedToACopy(t *testing.T) {
	pod := map[string]any{"spec": map[string]any{
		"containers": []any{map[string]any{"name": "agent", "image": "ghcr.io/x/slim:latest"}},
	}}
	mounted, err := WithStateMount(pod, "/home/node/workdesk")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := volumeSandboxManifest("slim-template", mounted, "wk-1", "/home/node/workspace/rocket")
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, raw)
	mounts, ok := dig(m, "spec", "podTemplate", "spec", "containers", 0, "volumeMounts").([]any)
	if !ok || len(mounts) != 2 || dig(mounts[0], "subPath") != VolumeStateDir || dig(mounts[0], "mountPath") != "/home/node/workdesk" ||
		dig(mounts[1], "subPath") != VolumeRepoDir {
		t.Errorf("mounts = %v", mounts)
	}
	volumes, ok := dig(m, "spec", "podTemplate", "spec", "volumes").([]any)
	if !ok {
		t.Fatalf("no volumes: %v", m)
	}
	for _, mount := range mounts {
		if dig(mount, "name") != dig(volumes[0], "name") {
			t.Errorf("mount %v names no volume of %v", mount, volumes)
		}
	}
	untouched, ok := dig(pod, "spec", "containers", 0).(map[string]any)
	if _, touched := untouched["volumeMounts"]; !ok || touched {
		t.Error("the template's pod was changed")
	}
}

// The reader holds a volume read-only, under the volume sandboxes'
// NetworkPolicy, and does not outlive its few reads. It mounts no subPath:
// kubelet makes a missing one as root, which no agent can then write.
func TestTranscriptReaderIsAReadOnlyShortLivedJob(t *testing.T) {
	m := decode(t, transcriptJobManifest("wk-1", "ghcr.io/x/slim:latest"))
	if dig(m, "metadata", "name") != readerJobName("wk-1") || readerJobName("wk-1") == readerJobName("wk-2") {
		t.Errorf("job name = %v", dig(m, "metadata", "name"))
	}
	if dig(m, "spec", "template", "metadata", "labels", VolumeLabel) != "wk-1" {
		t.Error("the sandbox-volume-egress policy does not select the reader's pod")
	}
	if dig(m, "spec", "activeDeadlineSeconds") != float64(readerDeadlineSeconds) {
		t.Error("the reader has no deadline")
	}
	spec := dig(m, "spec", "template", "spec")
	if dig(spec, "automountServiceAccountToken") != false {
		t.Error("the reader holds a service account token")
	}
	mount := dig(spec, "containers", 0, "volumeMounts", 0)
	mountPath, ok := dig(mount, "mountPath").(string)
	if dig(mount, "readOnly") != true || dig(mount, "subPath") != nil || !ok || ReaderStateDir != mountPath+"/"+VolumeStateDir {
		t.Errorf("mount = %v, read from %s", mount, ReaderStateDir)
	}
}

func TestReaderPodPicksTheRunningOne(t *testing.T) {
	for out, want := range map[string]struct {
		pod      string
		finished bool
	}{
		"":                                       {},
		"transcript-a-1 Pending \n":              {},
		"transcript-a-1 Running \n":              {pod: "transcript-a-1"},
		"old Running 2026-01-01T00:00:00Z\n":     {},
		"old Succeeded \n":                       {finished: true},
		"old Failed \ntranscript-a-2 Running \n": {pod: "transcript-a-2"},
	} {
		pod, finished := parseReaderPods(out)
		if pod != want.pod || finished != want.finished {
			t.Errorf("parseReaderPods(%q) = %q, %v", out, pod, finished)
		}
	}
}

func TestOnlyKeptVolumesHaveTombstones(t *testing.T) {
	raw := `{"items":[
		{"metadata":{"name":"wk-kept","labels":{"nightshift.dev/kept":"wk-kept"},"annotations":{"nightshift.dev/kept-worker":"{}"}}},
		{"metadata":{"name":"wk-live","annotations":{"nightshift.dev/kept-worker":"{}"}}},
		{"metadata":{"name":"wk-going","deletionTimestamp":"2026-01-01T00:00:00Z","labels":{"nightshift.dev/kept":"wk-going"},
			"annotations":{"nightshift.dev/kept-worker":"{}"}}}]}`
	got, err := parseKeptVolumes([]byte(strings.TrimSpace(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, []string{"wk-kept"}) {
		t.Errorf("kept = %v", names)
	}
}
