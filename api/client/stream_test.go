package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestWatchRunsCarriesTheEventIDAsAResumeCursor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/runs/watch" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("parent"); got != "lead" {
			t.Errorf("parent = %q", got)
		}
		if got := r.URL.Query().Get("after"); got != "41" {
			t.Errorf("after = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := fmt.Fprint(w, "id: 42\nevent: run\ndata: {\"id\":\"wk-build\",\"state\":\"waiting\"}\n\n"); err != nil {
			t.Errorf("write the stream: %v", err)
		}
	}))
	defer server.Close()

	c, err := New(server.URL, "token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got []v1.Run
	if err := c.WatchRuns(ctx, "lead", "41", func(run v1.Run) error {
		got = append(got, run)
		return nil
	}); err != nil {
		t.Fatalf("WatchRuns: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %#v", got)
	}
	if got[0].ID != "wk-build" || got[0].State != v1.RunWaiting || got[0].ResourceVersion != "42" {
		t.Fatalf("run = %#v", got[0])
	}
}

func TestWatchRunsKeepsAResourceVersionInTheEventData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := fmt.Fprint(w, "id: 42\nevent: run\ndata: {\"id\":\"wk-build\",\"state\":\"working\",\"resourceVersion\":\"43\"}\n\n"); err != nil {
			t.Errorf("write the stream: %v", err)
		}
	}))
	defer server.Close()

	c, err := New(server.URL, "token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got v1.Run
	if err := c.WatchRuns(ctx, "lead", "", func(run v1.Run) error {
		got = run
		return nil
	}); err != nil {
		t.Fatalf("WatchRuns: %v", err)
	}
	if got.ResourceVersion != "43" {
		t.Fatalf("resourceVersion = %q", got.ResourceVersion)
	}
}

// A bookmark is the server's way to advance a watcher's cursor while nothing
// it follows changed. It is not a worker, so it must never reach fn.
func TestWatchRunsIgnoresBookmarkEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := fmt.Fprint(w, "id: 50\nevent: bookmark\ndata: {\"resourceVersion\":\"50\"}\n\nid: 51\nevent: run\ndata: {\"id\":\"wk-build\",\"state\":\"working\",\"resourceVersion\":\"51\"}\n\n"); err != nil {
			t.Errorf("write the stream: %v", err)
		}
	}))
	defer server.Close()

	c, err := New(server.URL, "token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got []v1.Run
	if err := c.WatchRuns(ctx, "lead", "", func(run v1.Run) error {
		got = append(got, run)
		return nil
	}); err != nil {
		t.Fatalf("WatchRuns: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("the bookmark reached fn as a worker: %#v", got)
	}
	if got[0].ID != "wk-build" || got[0].ResourceVersion != "51" {
		t.Fatalf("run = %#v", got[0])
	}
}
