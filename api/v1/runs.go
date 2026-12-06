package v1

import (
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Run states, the values of Run.State, in order. A run ends done or failed.
const (
	RunQueued   = "queued"
	RunCloning  = "cloning"
	RunStarting = "starting"
	RunWorking  = "working"
	RunWaiting  = "waiting"
	RunMoving   = "moving"
	RunDone     = "done"
	RunFailed   = "failed"
)

// Limits of a RunRequest and RunMessageRequest.
const (
	MaxPrompt          = 64 << 10
	MaxExternalRef     = 200
	DefaultRunSeconds  = 3600
	MinRunSeconds      = 60
	MaxRunSeconds      = 86400
	maxIdempotencyKey  = 200
	maxModelNameLength = 200
	maxParentName      = 100
	maxWorkerName      = 100
	maxMessageID       = 200

	// MaxTranscriptEvents is the most events one transcript page returns.
	MaxTranscriptEvents = 100
	// MaxTranscriptBytes bounds one transcript page's encoded events.
	MaxTranscriptBytes = 64 << 10
	// MaxDiffBytes bounds the patch a diff endpoint returns.
	MaxDiffBytes = 256 << 10
	// MaxWorkerWaitSeconds bounds one wait_for_workers call.
	MaxWorkerWaitSeconds = 300
)

// RunSource is the git repository a run works on. Any host that serves git
// over https will do.
type RunSource struct {
	// CloneURL is the repository's https clone address, without credentials.
	CloneURL string `json:"cloneUrl"`
	// Ref is where to start: a branch, tag, commit, or a full ref such as
	// refs/pull/7/head. Empty starts at the repository's default branch.
	Ref string `json:"ref,omitempty"`
	// Branch is the local branch the agent works on. Empty names one after the
	// run.
	Branch string `json:"branch,omitempty"`
}

// RunRequest hands a task to a coding agent: clone the source, start a sandbox
// on it, and run the pool's agent on the prompt until it exits. It names no
// issue tracker; an adapter ties a run to its ticket with ExternalRef.
type RunRequest struct {
	Source RunSource `json:"source"`
	// Prompt is the task, in the words the agent is given.
	Prompt string `json:"prompt"`
	// Pool is the warm pool whose template and agent the run uses. It may be
	// left out when Agent names the agent instead.
	Pool string `json:"pool,omitempty"`
	// Agent names the coding agent to run on, as its warm pool is named
	// without "-pool": the server picks that agent's pool. Pool wins when both
	// are given. A resident request that names neither gets the server's
	// default worker agent.
	Agent string `json:"agent,omitempty"`
	// Model is passed to the agent. Empty uses its default.
	Model string `json:"model,omitempty"`
	// ExternalRef is the caller's own name for the work, such as a ticket ID.
	// The server stores it and filters by it, and reads nothing into it.
	ExternalRef string `json:"externalRef,omitempty"`
	// IdempotencyKey makes asking twice safe: a second request with the same
	// key returns the first run.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// TimeoutSeconds stops an agent that has not exited. Zero means
	// DefaultRunSeconds.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// Parent identifies the lead or coordinator that owns this worker.
	Parent string `json:"parent,omitempty"`
	// Name is the caller-chosen short handle for a worker under Parent.
	Name string `json:"name,omitempty"`
	// Resident keeps the worker alive across turns so messages can steer or
	// continue it.
	Resident bool `json:"resident,omitempty"`
}

// RunProgress is a worker's latest structured progress checkpoint.
type RunProgress struct {
	Revision      int      `json:"revision,omitempty"`
	Criteria      []string `json:"criteria,omitempty"`
	CompletedWork []string `json:"completedWork,omitempty"`
	CurrentStep   string   `json:"currentStep,omitempty"`
	Constraints   []string `json:"constraints,omitempty"`
	Decisions     []string `json:"decisions,omitempty"`
	Blockers      []string `json:"blockers,omitempty"`
	NextAction    string   `json:"nextAction,omitempty"`
}

// RunMessageRequest sends a message to a resident worker run.
type RunMessageRequest struct {
	Text string `json:"text"`
	// ID deduplicates retried deliveries; repeating the same ID returns the
	// existing message with its original sequence number.
	ID string `json:"id,omitempty"`
}

// RunMessage is a sequenced message accepted into a resident worker's inbox.
type RunMessage struct {
	Seq       int64     `json:"seq"`
	ID        string    `json:"id,omitempty"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt"`
}

// Run is one task given to a coding agent, from request to result.
type Run struct {
	ID string `json:"id"`
	// State is one of the Run constants. Done means the agent exited with
	// status zero, not that its work was checked.
	State          string    `json:"state"`
	Source         RunSource `json:"source"`
	Pool           string    `json:"pool"`
	Model          string    `json:"model,omitempty"`
	ExternalRef    string    `json:"externalRef,omitempty"`
	TimeoutSeconds int       `json:"timeoutSeconds"`
	// Sandbox is the pod, once there is one. It stays until the run is deleted.
	Sandbox string `json:"sandbox,omitempty"`
	// ExitCode is the agent's exit status, once it has exited.
	ExitCode *int `json:"exitCode,omitempty"`
	// Output is the end of what the agent printed. Lists leave it out.
	Output string `json:"output,omitempty"`
	// Error is why the run failed.
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	// StartedAt is when the agent was started.
	StartedAt *time.Time `json:"startedAt,omitempty"`
	// Parent is the lead or coordinator that owns this worker.
	Parent string `json:"parent,omitempty"`
	// Name is the short handle chosen for this worker under Parent.
	Name string `json:"name,omitempty"`
	// Resident is whether this worker stays alive across turns.
	Resident bool `json:"resident,omitempty"`
	// Turn is the current or last completed turn number of a resident worker.
	Turn int `json:"turn,omitempty"`
	// Question is set while a resident worker is waiting on an answer.
	Question string `json:"question,omitempty"`
	// Report is a resident worker's latest turn summary.
	Report string `json:"report,omitempty"`
	// Progress is a resident worker's latest progress checkpoint.
	Progress *RunProgress `json:"progress,omitempty"`
	// Branch is the local git branch the worker operates on.
	Branch string `json:"branch,omitempty"`
	// DiffStat is the git diff --stat summary of the worker's working tree.
	DiffStat string `json:"diffStat,omitempty"`
	// Node is the Kubernetes node running the worker's sandbox.
	Node string `json:"node,omitempty"`
	// ResourceVersion is the Worker object's Kubernetes resourceVersion.
	// A runs watch uses it as its resume cursor.
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// UID is the Worker object's Kubernetes uid.
	UID string `json:"uid,omitempty"`
	// Deleted is set only on watch events for removed Workers.
	Deleted bool `json:"deleted,omitempty"`
}

// RunDiff is a worker's git diff against its base. Stat is always the bounded
// `git diff --stat`; Diff is the bounded patch when requested.
type RunDiff struct {
	Branch    string `json:"branch,omitempty"`
	Stat      string `json:"stat"`
	Diff      string `json:"diff,omitempty"`
	Truncated bool   `json:"truncated"`
}

// TranscriptQuery selects a transcript page. Parent restricts the read to
// that lead; an empty Parent allows any run.
type TranscriptQuery struct {
	After  int64
	Limit  int
	Parent string
}

// RunTranscript is one bounded page of a worker's committed events. After and
// Next are byte offsets in the events file; a page whose Next does not advance
// has no more committed events now.
type RunTranscript struct {
	Events    []WorkerEvent `json:"events"`
	Next      int64         `json:"next"`
	Truncated bool          `json:"truncated"`
}

// Finished is whether the run has ended, either way.
func (r Run) Finished() bool { return r.State == RunDone || r.State == RunFailed }

// Runs is the body of GET /v1/runs, newest first.
type Runs struct {
	Runs []Run `json:"runs"`
}

var (
	modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:#@-]*$`)
	repoDir   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
)

// RepoPath is the repository's path on its host, such as group/project, or ""
// when the address has none.
func (s RunSource) RepoPath() string {
	u, err := url.Parse(s.CloneURL)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
}

// RepoName is the repository's directory name, as git clone would pick it, or
// "" when the address has none that is safe to use.
func (s RunSource) RepoName() string {
	path := s.RepoPath()
	name := path[strings.LastIndex(path, "/")+1:]
	if !repoDir.MatchString(name) {
		return ""
	}
	return name
}

func (s RunSource) problem() string {
	if why := s.addressProblem(); why != "" {
		return why
	}
	switch {
	case s.Ref != "" && BranchProblem(s.Ref) != "":
		return "source.ref: invalid git ref"
	case s.Branch != "" && BranchProblem(s.Branch) != "":
		return "source.branch: " + BranchProblem(s.Branch)
	}
	return ""
}

func (s RunSource) addressProblem() string {
	u, err := url.Parse(s.CloneURL)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "":
		return "source.cloneUrl must be an https address"
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return "source.cloneUrl must carry no credentials, query, or fragment"
	case strings.ContainsFunc(s.CloneURL, func(r rune) bool { return r <= 0x20 || r == 0x7f }):
		return "source.cloneUrl must hold no spaces or control characters"
	case s.RepoName() == "":
		return "source.cloneUrl must name a repository"
	}
	return ""
}

// Problem is why the request cannot be acted on, or "" when it can.
func (r RunRequest) Problem() string {
	if why := r.Source.problem(); why != "" {
		return why
	}
	if why := r.targetProblem(); why != "" {
		return why
	}
	switch {
	case strings.TrimSpace(r.Prompt) == "":
		return "prompt is required"
	case len(r.Prompt) > MaxPrompt || strings.ContainsRune(r.Prompt, 0):
		return "prompt must be at most 64 KiB of text"
	case r.Model != "" && (len(r.Model) > maxModelNameLength || !modelName.MatchString(r.Model)):
		return "model is not a model name"
	}
	return r.limitProblem()
}

// targetProblem is why the request names nowhere to run, or "" when it does.
func (r RunRequest) targetProblem() string {
	switch {
	case r.Pool == "" && r.Agent == "" && !r.Resident:
		return "pool or agent is required"
	case r.Agent != "" && (len(r.Agent) > maxModelNameLength || !modelName.MatchString(r.Agent)):
		return "agent is not an agent name"
	}
	return ""
}

func (r RunRequest) limitProblem() string {
	switch {
	case len(r.ExternalRef) > MaxExternalRef:
		return "externalRef is too long"
	case len(r.IdempotencyKey) > maxIdempotencyKey:
		return "idempotencyKey is too long"
	case r.Parent != "" && (len(r.Parent) > maxParentName || !modelName.MatchString(r.Parent)):
		return "parent must be at most 100 safe identifier characters"
	case r.Name != "" && (len(r.Name) > maxWorkerName || !modelName.MatchString(r.Name)):
		return "name must be at most 100 safe identifier characters"
	case r.TimeoutSeconds != 0 && (r.TimeoutSeconds < MinRunSeconds || r.TimeoutSeconds > MaxRunSeconds):
		return "timeoutSeconds must be between 60 and 86400"
	}
	return ""
}

// Problem is why the message request cannot be accepted, or "" when it can.
func (r RunMessageRequest) Problem() string {
	switch {
	case strings.TrimSpace(r.Text) == "":
		return "text is required"
	case len(r.Text) > MaxPrompt || strings.ContainsRune(r.Text, 0):
		return "text must be at most 64 KiB of text"
	case len(r.ID) > maxMessageID:
		return "id is too long"
	case r.ID != "" && strings.ContainsFunc(r.ID, func(ch rune) bool { return ch < 0x20 || ch == 0x7f }):
		return "id must hold no control characters"
	}
	return ""
}
