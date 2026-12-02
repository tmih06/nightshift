package v1

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func validRun() RunRequest {
	return RunRequest{
		Source: RunSource{CloneURL: "https://gitlab.example.com/group/sub/rocket.git"},
		Prompt: "fix the bug",
		Pool:   "claude-code-pool",
	}
}

func TestRunRequestAcceptsAnyHTTPSHost(t *testing.T) {
	r := validRun()
	r.Source.Ref, r.Source.Branch = "refs/pull/7/head", "fix/eng-42"
	if why := r.Problem(); why != "" {
		t.Errorf("Problem() = %q", why)
	}
	if got := r.Source.RepoName(); got != "rocket" {
		t.Errorf("RepoName() = %q", got)
	}
}

func TestRunRequestRefusesWhatCannotBeRunSafely(t *testing.T) {
	cases := map[string]func(*RunRequest){
		"ssh":              func(r *RunRequest) { r.Source.CloneURL = "git@github.com:a/b.git" },
		"file":             func(r *RunRequest) { r.Source.CloneURL = "file:///etc" },
		"helper":           func(r *RunRequest) { r.Source.CloneURL = "ext::sh -c id" },
		"credentials":      func(r *RunRequest) { r.Source.CloneURL = "https://u:p@example.com/a/b" },
		"query":            func(r *RunRequest) { r.Source.CloneURL = "https://example.com/a/b?x=1" },
		"no repository":    func(r *RunRequest) { r.Source.CloneURL = "https://example.com/" },
		"dot directory":    func(r *RunRequest) { r.Source.CloneURL = "https://example.com/a/.." },
		"flag as ref":      func(r *RunRequest) { r.Source.Ref = "--upload-pack=id" },
		"flag as branch":   func(r *RunRequest) { r.Source.Branch = "-f" },
		"flag as model":    func(r *RunRequest) { r.Model = "--help" },
		"no prompt":        func(r *RunRequest) { r.Prompt = " " },
		"huge prompt":      func(r *RunRequest) { r.Prompt = strings.Repeat("a", MaxPrompt+1) },
		"no pool":          func(r *RunRequest) { r.Pool = "" },
		"short timeout":    func(r *RunRequest) { r.TimeoutSeconds = 1 },
		"long timeout":     func(r *RunRequest) { r.TimeoutSeconds = MaxRunSeconds + 1 },
		"long externalRef": func(r *RunRequest) { r.ExternalRef = strings.Repeat("a", MaxExternalRef+1) },
		"long parent":      func(r *RunRequest) { r.Parent = strings.Repeat("a", maxParentName+1) },
		"space in parent":  func(r *RunRequest) { r.Parent = "lead one" },
		"flag as parent":   func(r *RunRequest) { r.Parent = "-lead" },
		"long name":        func(r *RunRequest) { r.Name = strings.Repeat("a", maxWorkerName+1) },
		"space in name":    func(r *RunRequest) { r.Name = "worker 1" },
		"flag as name":     func(r *RunRequest) { r.Name = "--worker" },
	}
	for name, spoil := range cases {
		r := validRun()
		spoil(&r)
		if r.Problem() == "" {
			t.Errorf("%s: accepted %+v", name, r.Source)
		}
	}
}

func TestRunMessageRequestValidation(t *testing.T) {
	ok := RunMessageRequest{Text: "check the tests", ID: "msg-1"}
	if why := ok.Problem(); why != "" {
		t.Errorf("valid message rejected: %q", why)
	}
	cases := map[string]RunMessageRequest{
		"empty text":   {Text: "   "},
		"nul in text":  {Text: "hi\x00there"},
		"huge text":    {Text: strings.Repeat("a", MaxPrompt+1)},
		"long id":      {Text: "hi", ID: strings.Repeat("a", maxMessageID+1)},
		"control char": {Text: "hi", ID: "msg\n1"},
	}
	for name, req := range cases {
		if req.Problem() == "" {
			t.Errorf("%s: accepted %+v", name, req)
		}
	}
}

func TestOldClientDecodesNewRun(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	code := 0
	full := Run{
		ID:             "wk-lead-auth-1a2b3c",
		State:          RunWaiting,
		Source:         RunSource{CloneURL: "https://github.com/acme/rocket.git", Branch: "feat/auth"},
		Pool:           "ompig-slim-pool",
		Model:          "anthropic/claude-sonnet-5-5",
		ExternalRef:    "linear:ENG-42",
		TimeoutSeconds: 3600,
		Sandbox:        "ompig-slim-wk-1",
		ExitCode:       &code,
		Output:         "done\n",
		CreatedAt:      now,
		UpdatedAt:      now,
		StartedAt:      &now,
		Parent:         "lead-1",
		Name:           "auth",
		Resident:       true,
		Turn:           2,
		Question:       "should we rotate keys?",
		Report:         "implemented middleware",
		Progress: &RunProgress{
			Revision:      3,
			Criteria:      []string{"tests pass"},
			CompletedWork: []string{"added middleware"},
			CurrentStep:   "waiting on key rotation decision",
			Constraints:   []string{"no breaking changes"},
			Decisions:     []string{"use HS256"},
			Blockers:      []string{"rotation policy"},
			NextAction:    "finish tests",
		},
		Branch:   "feat/auth",
		DiffStat: " 2 files changed, 40 insertions(+)",
		Node:     "worker-node-1",
	}
	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	// Struct carrying only the original pre-worker v1.Run fields.
	var old struct {
		ID             string     `json:"id"`
		State          string     `json:"state"`
		Source         RunSource  `json:"source"`
		Pool           string     `json:"pool"`
		Model          string     `json:"model,omitempty"`
		ExternalRef    string     `json:"externalRef,omitempty"`
		TimeoutSeconds int        `json:"timeoutSeconds"`
		Sandbox        string     `json:"sandbox,omitempty"`
		ExitCode       *int       `json:"exitCode,omitempty"`
		Output         string     `json:"output,omitempty"`
		Error          string     `json:"error,omitempty"`
		CreatedAt      time.Time  `json:"createdAt"`
		UpdatedAt      time.Time  `json:"updatedAt"`
		StartedAt      *time.Time `json:"startedAt,omitempty"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatalf("old client failed to decode new Run: %v", err)
	}
	if old.ID != full.ID || old.State != full.State || old.Pool != full.Pool || old.Sandbox != full.Sandbox {
		t.Errorf("old client decoded %+v, want matching core fields of %+v", old, full)
	}
}
