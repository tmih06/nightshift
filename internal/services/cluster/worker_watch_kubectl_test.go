package cluster

import (
	"errors"
	"testing"
)

func TestWorkerWatchKubectlRetainsTheListCursor(t *testing.T) {
	stubKubectl(t, `case "$*" in
		*'get --raw `+workerAPIPath+`')
			printf '%s\n' '{"metadata":{"resourceVersion":"42"},"items":[]}' ;;
		*) echo "expected a raw Worker collection read" >&2; exit 1 ;;
	esac`)
	stop := errors.New("snapshot complete")
	kube := &KubeClient{}
	err := kube.WatchWorkerChanges(t.Context(), "", func(change WorkerChange) error {
		if change.Bookmark != "42" {
			t.Errorf("snapshot cursor = %q, want 42", change.Bookmark)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("watch didn't send the list cursor: %v", err)
	}
}
