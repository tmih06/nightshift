package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

type fakeWorkerLinks struct {
	err error
}

func (f fakeWorkerLinks) Link(_ context.Context, worker, token string, req v1.LinkRequest) (v1.LinkResponse, bool, error) {
	if f.err != nil {
		return v1.LinkResponse{}, true, f.err
	}
	if worker != "wk-a" || token != "worker-token" {
		return v1.LinkResponse{}, false, nil
	}
	return v1.LinkResponse{
		AckedOffset: req.After,
		Messages:    []v1.LinkMessage{{Seq: 2, Text: "continue"}},
	}, true, nil
}

func TestWorkerLinkAcceptsItsTokenAndRejectsAnother(t *testing.T) {
	ts := newTestServer(t, &fake{}, func(c *Config) { c.WorkerLinks = fakeWorkerLinks{} })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/link/wk-a", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer worker-token")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
		t.Fatalf("empty link body status = %d, want 400", resp.StatusCode)
	}
	if err := resp.Body.Close(); err != nil {
		t.Error(err)
	}

	c := newClient(t, ts, token)
	body := v1.LinkRequest{After: 1, Events: []v1.WorkerEvent{{Offset: 2}}, Status: map[string]any{"turn": 1}}
	raw, err := c.DoLink(t.Context(), "wk-a", "worker-token", body)
	if err != nil || len(raw.Messages) != 1 || raw.Messages[0].Text != "continue" {
		t.Fatalf("DoLink = %+v, %v", raw, err)
	}
	if _, err := c.DoLink(t.Context(), "wk-a", "other-token", body); !client.IsUnauthorized(err) {
		t.Fatalf("wrong worker token error = %v, want unauthorized", err)
	}
}

func TestWorkerLinkStopsCleanlyWhenWorkerDisappears(t *testing.T) {
	ts := newTestServer(t, &fake{}, func(c *Config) {
		c.WorkerLinks = fakeWorkerLinks{err: checkout.ErrNotFound}
	})
	c := newClient(t, ts, token)
	resp, err := c.DoLink(t.Context(), "wk-a", "worker-token", v1.LinkRequest{Status: map[string]any{}})
	if err != nil {
		t.Fatalf("DoLink on deleted worker returned error %v, want 200 with stop=true", err)
	}
	if !resp.Stop || resp.AckedOffset != 0 {
		t.Errorf("DoLink on deleted worker = %+v, want Stop=true AckedOffset=0", resp)
	}
}
