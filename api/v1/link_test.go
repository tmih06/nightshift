package v1

import "testing"

func TestLinkRequestProblem(t *testing.T) {
	ok := func() LinkRequest {
		return LinkRequest{Events: []WorkerEvent{{Offset: 1}, {Offset: 2}}, Status: map[string]any{}}
	}
	if why := ok().Problem(); why != "" {
		t.Fatalf("a good request: %s", why)
	}
	for name, spoil := range map[string]func(*LinkRequest){
		"negative after":  func(r *LinkRequest) { r.After = -1 },
		"huge after":      func(r *LinkRequest) { r.After = MaxLinkOffset + 1 },
		"too many events": func(r *LinkRequest) { r.Events = make([]WorkerEvent, MaxLinkEvents+1) },
		"zero offset":     func(r *LinkRequest) { r.Events[0].Offset = 0 },
		"repeated offset": func(r *LinkRequest) { r.Events[1].Offset = 1 },
		"huge offset":     func(r *LinkRequest) { r.Events[1].Offset = MaxLinkOffset + 1 },
		"no status":       func(r *LinkRequest) { r.Status = nil },
	} {
		r := ok()
		spoil(&r)
		if r.Problem() == "" {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestLinkPlaceholderNamesOneWorkerAndHidesItsToken(t *testing.T) {
	a := LinkPlaceholder("wk-a", "secret-token")
	if a != LinkPlaceholder("wk-a", "secret-token") {
		t.Error("the placeholder is not stable")
	}
	if a == LinkPlaceholder("wk-b", "secret-token") || a == LinkPlaceholder("wk-a", "other-token") {
		t.Error("the placeholder does not depend on both the worker and the token")
	}
}
