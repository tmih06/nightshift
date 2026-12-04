package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

func watchClient(t *testing.T, serve http.HandlerFunc) *KubeClient {
	t.Helper()
	s := httptest.NewServer(serve)
	t.Cleanup(s.Close)
	return &KubeClient{api: &kubeAPI{
		baseURL: s.URL, hc: s.Client(), readToken: func() ([]byte, error) { return []byte("token"), nil },
	}}
}

func watchWorker(name, rv string) Worker {
	return Worker{Metadata: WorkerMetadata{Name: name, ResourceVersion: rv}}
}

func writeWatchEvent(t *testing.T, w http.ResponseWriter, kind string, worker Worker) {
	t.Helper()
	event := struct {
		Type   string `json:"type"`
		Object Worker `json:"object"`
	}{kind, worker}
	if err := json.NewEncoder(w).Encode(event); err != nil {
		t.Error(err)
	}
}

func TestWorkerWatchResumesAndDeliversEveryChange(t *testing.T) {
	kc := watchClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("watch") != "true" {
			t.Error("resumed watch must not ask for a snapshot")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch q.Get("resourceVersion") {
		case "100":
			writeWatchEvent(t, w, "MODIFIED", watchWorker("z", "101"))
			writeWatchEvent(t, w, "MODIFIED", watchWorker("z", "102"))
			writeWatchEvent(t, w, "BOOKMARK", watchWorker("", "103"))
		case "103":
			writeWatchEvent(t, w, "DELETED", watchWorker("a", "104"))
		default:
			t.Errorf("unexpected resume cursor %q", q.Get("resourceVersion"))
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	counts := []string{}
	stop := errors.New("received deletion")
	err := kc.WatchWorkerChanges(ctx, "100", func(change WorkerChange) error {
		if change.Bookmark != "" {
			counts = append(counts, change.Bookmark)
			return nil
		}
		counts = append(counts, change.Worker.Metadata.ResourceVersion)
		if change.Deleted {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || !slices.Equal(counts, []string{"101", "102", "103", "104"}) {
		t.Fatalf("events = %v, error = %v", counts, err)
	}
}

func TestWorkerWatchDeliversWithTwentyWorkersAndSubscribers(t *testing.T) {
	const size = 20
	connected := make(chan struct{}, size)
	changed := make(chan struct{})
	kc := watchClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") == "" {
			var snapshot workerList
			for i := range size {
				snapshot.Items = append(snapshot.Items, watchWorker("worker-"+strconv.Itoa(i), strconv.Itoa(size-i)))
			}
			snapshot.Metadata.ResourceVersion = "40"
			writeTestJSON(w, snapshot)
			return
		}
		if r.URL.Query().Get("resourceVersion") != "40" {
			t.Errorf("watch resourceVersion = %q, want snapshot cursor 40", r.URL.Query().Get("resourceVersion"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		connected <- struct{}{}
		select {
		case <-changed:
			writeWatchEvent(t, w, "MODIFIED", watchWorker("worker-0", "41"))
		case <-r.Context().Done():
		}
	})
	checkConcurrentWatches(t, kc, connected, changed, size)
}

func checkConcurrentWatches(t *testing.T, kc *KubeClient, connected <-chan struct{}, changed chan<- struct{}, size int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	received := make(chan struct{}, size)
	for range size {
		wg.Go(func() { readConcurrentWatch(t, ctx, kc, received, size) })
	}
	for range size {
		select {
		case <-connected:
		case <-ctx.Done():
			t.Fatal("not all subscribers opened a watch")
		}
	}
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	close(changed)
	for range size {
		select {
		case <-received:
		case <-deadline.C:
			t.Fatal("not all subscribers received the changed worker within one second")
		}
	}
}

func readConcurrentWatch(t *testing.T, ctx context.Context, kc *KubeClient, received chan<- struct{}, size int) {
	t.Helper()
	last := 0
	stop := errors.New("received change")
	err := kc.WatchWorkerChanges(ctx, "", func(change WorkerChange) error {
		if change.Bookmark != "" {
			if change.Bookmark != "40" || last != size {
				t.Errorf("unexpected snapshot bookmark %q after %d events", change.Bookmark, last)
				return stop
			}
			return nil
		}
		v, err := strconv.Atoi(change.Worker.Metadata.ResourceVersion)
		if err != nil {
			return err
		}
		if v <= size && v == last+1 {
			last = v
			return nil
		}
		if v != 41 || last != size || change.Worker.Metadata.Name != "worker-0" {
			t.Errorf("event version = %d, worker = %s, previous = %d", v, change.Worker.Metadata.Name, last)
			return stop
		}
		received <- struct{}{}
		return stop
	})
	if err != nil && !errors.Is(err, stop) && ctx.Err() == nil {
		t.Error(err)
	}
}
