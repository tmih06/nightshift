package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A deleted run may keep its volume, with the transcript on it. The volume then
// carries a tombstone: what is needed to describe the run once its Worker is
// gone.
const (
	// KeptLabel marks a volume kept after its run was deleted.
	KeptLabel      = "nightshift.dev/kept"
	keptAnnotation = "nightshift.dev/kept-worker"

	// readerLabel marks the Job that reads a volume no sandbox mounts.
	readerLabel = "nightshift.dev/transcript-reader"
	// readerMount is where that Job mounts the volume: all of it, never a
	// subPath, which kubelet would create as root when it is not there yet.
	readerMount = "/volume"
	// A reader serves the reads that come while it lives, then goes away.
	readerSleepSeconds    = 120
	readerDeadlineSeconds = 150
	readerTTLSeconds      = 10
	readerStartTimeout    = 60 * time.Second
	readerStartPoll       = 500 * time.Millisecond
)

// ReaderStateDir is where a transcript reader's pod sees the state directory.
const ReaderStateDir = readerMount + "/" + VolumeStateDir

type keptPatch struct {
	Metadata struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
}

// KeepRunVolume marks a run's volume kept, with its tombstone.
func KeepRunVolume(name string, tombstone []byte) error {
	var patch keptPatch
	patch.Metadata.Labels = map[string]string{KeptLabel: name}
	patch.Metadata.Annotations = map[string]string{keptAnnotation: string(tombstone)}
	_, err := bounded(mustJSON(patch), patchVerb, "pvc", name, "--type=merge", patchFile)
	return err
}

type keptList struct {
	Items []keptVolume `json:"items"`
}

type keptVolume struct {
	Metadata struct {
		Name              string            `json:"name"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
	} `json:"metadata"`
}

func (v keptVolume) tombstone() []byte {
	if v.Metadata.DeletionTimestamp != "" || v.Metadata.Labels[KeptLabel] == "" {
		return nil
	}
	return []byte(v.Metadata.Annotations[keptAnnotation])
}

// KeptRunVolume is the tombstone on a run's volume, or nil when there is no
// such volume or it is not a kept one.
func KeptRunVolume(name string) ([]byte, error) {
	out, err := bounded(nil, kubectlGet, "pvc", name, "--ignore-not-found", "-o", kubectlJSON)
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return nil, err
	}
	var volume keptVolume
	if err := json.Unmarshal(out, &volume); err != nil {
		return nil, fmt.Errorf("parse pvc %s: %w", name, err)
	}
	return volume.tombstone(), nil
}

// KeptRunVolumes is the tombstone of every kept volume, by volume name.
func KeptRunVolumes() (map[string][]byte, error) {
	out, err := bounded(nil, kubectlGet, "pvc", "-l", KeptLabel, "-o", kubectlJSON)
	if err != nil {
		return nil, err
	}
	return parseKeptVolumes(out)
}

func parseKeptVolumes(raw []byte) (map[string][]byte, error) {
	var list keptList
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse kept volumes: %w", err)
	}
	out := make(map[string][]byte, len(list.Items))
	for _, volume := range list.Items {
		if tombstone := volume.tombstone(); len(tombstone) > 0 {
			out[volume.Metadata.Name] = tombstone
		}
	}
	return out, nil
}

// readerJobName is the same for every replica, so that they share one reader.
func readerJobName(volume string) string {
	sum := sha256.Sum256([]byte(volume))
	return "transcript-" + hex.EncodeToString(sum[:8])
}

// The reader Job's manifest, as much of one as it uses.
type (
	readerJob struct {
		APIVersion string        `json:"apiVersion"`
		Kind       string        `json:"kind"`
		Metadata   objectLabels  `json:"metadata"`
		Spec       readerJobSpec `json:"spec"`
	}
	objectLabels struct {
		Name      string            `json:"name,omitempty"`
		Namespace string            `json:"namespace,omitempty"`
		Labels    map[string]string `json:"labels"`
	}
	readerJobSpec struct {
		BackoffLimit            int            `json:"backoffLimit"`
		ActiveDeadlineSeconds   int            `json:"activeDeadlineSeconds"`
		TTLSecondsAfterFinished int            `json:"ttlSecondsAfterFinished"`
		Template                readerTemplate `json:"template"`
	}
	readerTemplate struct {
		Metadata objectLabels  `json:"metadata"`
		Spec     readerPodSpec `json:"spec"`
	}
	readerPodSpec struct {
		RestartPolicy                string            `json:"restartPolicy"`
		AutomountServiceAccountToken bool              `json:"automountServiceAccountToken"`
		Containers                   []readerContainer `json:"containers"`
		Volumes                      []claimedVolume   `json:"volumes"`
	}
	readerContainer struct {
		Name            string        `json:"name"`
		Image           string        `json:"image"`
		ImagePullPolicy string        `json:"imagePullPolicy"`
		Command         []string      `json:"command"`
		VolumeMounts    []volumeMount `json:"volumeMounts"`
		Resources       struct {
			Requests computeAmounts `json:"requests"`
			Limits   computeAmounts `json:"limits"`
		} `json:"resources"`
	}
	computeAmounts struct {
		CPU    string `json:"cpu"`
		Memory string `json:"memory"`
	}
	claimedVolume struct {
		Name  string `json:"name"`
		Claim struct {
			ClaimName string `json:"claimName"`
		} `json:"persistentVolumeClaim"`
	}
)

// transcriptJobManifest is a Job that does nothing but hold a volume
// mounted read-only, for a few reads of it. It needs no network, and its label
// puts it under the volume sandboxes' NetworkPolicy.
func transcriptJobManifest(volume, image string) []byte {
	labels := map[string]string{VolumeLabel: volume, readerLabel: volume}
	reader := readerContainer{
		Name:            "reader",
		Image:           image,
		ImagePullPolicy: "IfNotPresent",
		Command:         []string{"sleep", strconv.Itoa(readerSleepSeconds)},
		VolumeMounts:    []volumeMount{{Name: volumeName, MountPath: readerMount, ReadOnly: true}},
	}
	reader.Resources.Requests = computeAmounts{CPU: "10m", Memory: "16Mi"}
	reader.Resources.Limits = computeAmounts{CPU: "200m", Memory: "128Mi"}
	claimed := claimedVolume{Name: volumeName}
	claimed.Claim.ClaimName = volume
	return mustJSON(readerJob{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Metadata:   objectLabels{Name: readerJobName(volume), Namespace: Namespace, Labels: labels},
		Spec: readerJobSpec{
			ActiveDeadlineSeconds:   readerDeadlineSeconds,
			TTLSecondsAfterFinished: readerTTLSeconds,
			Template: readerTemplate{
				Metadata: objectLabels{Labels: labels},
				Spec: readerPodSpec{
					RestartPolicy: "Never",
					Containers:    []readerContainer{reader},
					Volumes:       []claimedVolume{claimed},
				},
			},
		},
	})
}

// TranscriptReader returns a running pod that sees volume's state at
// ReaderStateDir, starting the reader Job when there is none.
func TranscriptReader(ctx context.Context, volume, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, readerStartTimeout)
	defer cancel()
	job := readerJobName(volume)
	created := false
	for {
		pod, finished, err := readerPod(ctx, job)
		switch {
		case err != nil:
			return "", err
		case pod != "":
			return pod, nil
		case finished:
			// Its time ran out: replace it.
			if _, err := kubectlIn(ctx, Namespace, nil, []string{"delete", "job", job, "--ignore-not-found"}); err != nil {
				return "", err
			}
			created = false
		}
		if !created {
			if err := createReader(ctx, volume, image); err != nil {
				return "", err
			}
			created = true
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the transcript reader of %s did not start: %w", volume, ctx.Err())
		case <-time.After(readerStartPoll):
		}
	}
}

// createReader starts volume's reader, which another replica may have done.
func createReader(ctx context.Context, volume, image string) error {
	_, err := kubectlIn(ctx, Namespace, transcriptJobManifest(volume, image), []string{kubectlCreate, "-f", "-"})
	if err != nil && !strings.Contains(err.Error(), "(AlreadyExists)") {
		return err
	}
	return nil
}

// readerPod is the running pod of job, or whether job has run its course.
func readerPod(ctx context.Context, job string) (pod string, finished bool, err error) {
	out, err := kubectlIn(ctx, Namespace, nil, []string{kubectlGet, "pod", "-l", "job-name=" + job, "-o",
		"jsonpath={range .items[*]}{.metadata.name} {.status.phase} {.metadata.deletionTimestamp}{\"\\n\"}{end}"})
	if err != nil {
		return "", false, err
	}
	pod, finished = parseReaderPods(string(out))
	return pod, finished, nil
}

func parseReaderPods(out string) (running string, finished bool) {
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		// A third field is the deletion time of a pod on its way out.
		if len(fields) != 2 {
			continue
		}
		switch fields[1] {
		case "Running":
			return fields[0], false
		case "Succeeded", "Failed":
			finished = true
		}
	}
	return "", finished
}

// DeleteTranscriptReader removes a volume's reader, which would otherwise hold
// the volume's deletion until it ends.
func DeleteTranscriptReader(volume string) error {
	_, err := bounded(nil, "delete", "job", readerJobName(volume), "--ignore-not-found", "--wait=false")
	return err
}
