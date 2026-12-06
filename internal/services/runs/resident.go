package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	workdeskSubdir = "workdesk"

	// workdeskDir is where a resident worker's sandbox mounts the volume's
	// state, which is $HOME/workdeskSubdir in the agent images.
	workdeskDir = "/home/node/" + workdeskSubdir
	// resolveWorkdesk sets $w to the durable state directory: on the volume,
	// or under the home for a sandbox made without that mount.
	resolveWorkdesk = `w="$HOME/` + workdeskSubdir + `"; [ -d "$w" ] && [ -w "$w" ] || w="$HOME/.nightshift/` + workdeskSubdir + `"`

	residentStatusMarker = "---STATUS---"
	residentBranchMarker = "---BRANCH---"
	residentDiffMarker   = "---DIFFSTAT---"
)

// deliverScript appends JSONL control messages to the resident worker's control
// file inside the sandbox in one short-lived exec. If an interrupted write left
// a partial line without a trailing newline, it isolates that fragment first so
// the retried JSONL line parses cleanly.
const deliverScript = `set -e
` + resolveWorkdesk + `
f="$w/control.jsonl"
mkdir -p "$w"
if [ -s "$f" ] && [ "$(tail -c 1 "$f" | wc -l)" -eq 0 ]; then printf '\n' >> "$f"; fi
cat >> "$f"`

// workerInvocation is the shell words that run a worker's program: the
// program, then the arguments it takes on every command.
func workerInvocation(w checkout.Worker) string {
	words := make([]string, 0, 1+len(w.Args))
	words = append(words, checkout.Quote(w.Program))
	for _, a := range w.Args {
		words = append(words, checkout.Quote(a))
	}
	return strings.Join(words, " ")
}

// residentLaunchSpec is what a resident worker's launch script needs: how its
// agent hosts the worker, where it works, and how it links to the controller.
type residentLaunchSpec struct {
	worker          checkout.Worker
	dir, id, model  string
	linkURL         string
	linkPlaceholder string
}

// residentAgentScript starts the agent's worker program in resident durable
// mode, or resumes an existing workdesk if the sandbox restarted on the same
// volume. The program carries the agent's pinned extension (its progress and
// ask_lead tools) and the controller link. A resumed workdesk is first
// migrated with `durable enable`, which is idempotent for one already pinned;
// a worker with no extension has nothing to enable.
func residentAgentScript(l residentLaunchSpec) string {
	prog := workerInvocation(l.worker)
	pin := ""
	if l.worker.Extension != "" {
		pin = " --extension " + checkout.Quote(l.worker.Extension)
	}
	qDir := checkout.Quote(l.dir)
	qID := checkout.Quote(l.id)
	qModel := checkout.Quote(l.model)
	qLinkPlaceholder := checkout.Quote(l.linkPlaceholder)
	linkURL := l.linkURL
	lines := append(make([]string, 0, 40),
		"#!/usr/bin/env bash",
		"set -u",
		"d="+stateDir,
		resolveWorkdesk,
		`mkdir -p "$w"`,
		`(umask 077; printf %s `+qLinkPlaceholder+` > "$d/link-token")`,
		`finish() { rc=$?; [ -f "$d/exit" ] || { echo "$rc" > "$d/exit.tmp" && mv "$d/exit.tmp" "$d/exit"; }; [ -z "${link:-}" ] || kill "$link" 2>/dev/null || true; }`,
		"trap finish EXIT",
		"trap 'exit 129' HUP",
		"trap 'exit 130' INT",
		"trap 'exit 143' TERM",
		"cd "+qDir+" || exit 1",
		`p=$(cat "$d/`+promptFile+`")`,
		`: > "$d/log"`,
		`if [ -f "$w/job.json" ]; then`,
	)
	if l.worker.Extension != "" {
		// Migrating before resume is what lets a workdesk an older image
		// started carry on under the pin; a pinned one is a no-op.
		lines = append(lines, `  `+prog+` durable enable`+pin+` --state "$w" >> "$d/log" 2>&1 || exit 1`)
	}
	lines = append(lines,
		`  `+prog+` durable resume --state "$w"`+
			` < /dev/null >> "$d/log" 2>&1 &`,
		"else",
		`  `+prog+` durable run --resident`+pin+` --state "$w" --cwd `+qDir+
			` --model `+qModel+` --request-id `+qID+
			` --events-file "$w/events.jsonl" --control-file "$w/control.jsonl" -- "$p"`+
			` < /dev/null >> "$d/log" 2>&1 &`,
		"fi",
		"agent=$!",
		// Without a token there is nothing to link with; the controller execs.
		`if [ -s "$d/link-token" ]; then`,
		prog+` link --state "$w" --url `+checkout.Quote(linkURL)+` --token-file "$d/link-token"`+
			` < /dev/null >> "$d/link.log" 2>&1 &`,
		"link=$!",
		"fi",
		`tail -n +1 -f --pid="$agent" "$d/log"`,
		`wait "$agent"`,
		"rc=$?",
		// The link uploads what is left before it exits.
		`[ -z "${link:-}" ] || { kill "$link" 2>/dev/null; wait "$link" 2>/dev/null; }`,
		"exit $rc",
		"",
	)
	return strings.Join(lines, "\n")
}

// residentStatusScript reads either the exit status or live durable status,
// branch, and diff summary in one exec.
func residentStatusScript(w checkout.Worker, dir string) string {
	qDir := checkout.Quote(dir)
	prog := workerInvocation(w)
	return strings.Join([]string{
		`d="$HOME/.nightshift"`,
		resolveWorkdesk,
		`if [ -f "$d/exit" ]; then`,
		`  printf 'EXIT:%s\n' "$(cat "$d/exit")"`,
		`  tail -c 16384 "$d/log" 2>/dev/null`,
		`  exit 0`,
		`fi`,
		// A workdesk with no run script is a replaced pod: the volume outlived
		// the home that started the agent.
		`if [ ! -f "$d/run.sh" ]; then if [ -f "$w/job.json" ]; then echo 'LOST'; else echo 'GONE'; fi; exit 0; fi`,
		`echo 'ALIVE'`,
		`echo '` + residentStatusMarker + `'`,
		prog + ` durable status --state "$w" 2>/dev/null || true`,
		`echo ''`,
		`echo '` + residentBranchMarker + `'`,
		`git -C ` + qDir + ` rev-parse --abbrev-ref HEAD 2>/dev/null || true`,
		`echo '` + residentDiffMarker + `'`,
		`git -C ` + qDir + ` diff --stat 2>/dev/null || true`,
	}, "\n")
}

// controlLine is one JSONL record written to the worker's control.jsonl.
type controlLine struct {
	Seq     int64  `json:"seq"`
	ID      string `json:"id,omitempty"`
	Content string `json:"content"`
}

func encodeControlMessages(msgs []cluster.WorkerInboxMessage) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, msg := range msgs {
		if err := enc.Encode(controlLine{Seq: msg.Seq, ID: msg.ID, Content: msg.Text}); err != nil {
			return nil, fmt.Errorf("encode control message %d: %w", msg.Seq, err)
		}
	}
	return buf.Bytes(), nil
}

// residentStatus is the parsed reply of residentStatusScript.
type residentStatus struct {
	exited       bool
	code         int
	gone         bool
	lost         bool
	output       string
	status       string
	waiting      bool
	turn         int
	question     string
	report       string
	progress     *v1.RunProgress
	branch       string
	diffStat     string
	lastSeq      int64
	eventsOffset int64
	errMsg       string
}

type durableStatusWire struct {
	Status       string               `json:"status"`
	Turn         int                  `json:"turn"`
	Waiting      bool                 `json:"waiting"`
	Question     string               `json:"question"`
	Answer       string               `json:"answer"`
	Report       string               `json:"report"`
	FinalAnswer  string               `json:"final_answer"`
	Progress     *durableProgressWire `json:"progress"`
	LastSeq      int64                `json:"last_seq"`
	LastSeqCamel int64                `json:"lastSeq"`
	EventsOffset int64                `json:"events_offset"`
	EventsCamel  int64                `json:"eventsOffset"`
	Reason       string               `json:"reason"`
	Error        string               `json:"error"`
}

type durableProgressWire struct {
	Present          bool                 `json:"present"`
	Checkpoint       *durableProgressWire `json:"checkpoint"`
	Revision         int                  `json:"revision"`
	Criteria         []string             `json:"criteria"`
	CompletedWork    []string             `json:"completedWork"`
	CompletedWorkSnk []string             `json:"completed_work"`
	CurrentStep      string               `json:"currentStep"`
	CurrentStepSnk   string               `json:"current_step"`
	Constraints      []string             `json:"constraints"`
	Decisions        []string             `json:"decisions"`
	Blockers         []string             `json:"blockers"`
	NextAction       string               `json:"nextAction"`
	NextActionSnk    string               `json:"next_action"`
}

func (p *durableProgressWire) toRunProgress() *v1.RunProgress {
	if p == nil {
		return nil
	}
	if p.Checkpoint != nil {
		if !p.Present {
			return nil
		}
		return p.Checkpoint.toRunProgress()
	}
	rp := &v1.RunProgress{
		Revision:      p.Revision,
		Criteria:      p.Criteria,
		CompletedWork: firstSlice(p.CompletedWork, p.CompletedWorkSnk),
		CurrentStep:   firstString(p.CurrentStep, p.CurrentStepSnk),
		Constraints:   p.Constraints,
		Decisions:     p.Decisions,
		Blockers:      p.Blockers,
		NextAction:    firstString(p.NextAction, p.NextActionSnk),
	}
	if isProgressEmpty(rp) {
		return nil
	}
	return rp
}

func firstSlice(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

func firstString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func isProgressEmpty(rp *v1.RunProgress) bool {
	if rp.Revision != 0 || rp.CurrentStep != "" || rp.NextAction != "" {
		return false
	}
	for _, list := range [][]string{rp.Criteria, rp.CompletedWork, rp.Constraints, rp.Decisions, rp.Blockers} {
		if len(list) > 0 {
			return false
		}
	}
	return true
}

func parseResidentStatus(out []byte) (residentStatus, error) {
	text := strings.ToValidUTF8(string(out), "")
	first, rest, _ := strings.Cut(text, "\n")
	switch {
	case first == "GONE":
		return residentStatus{gone: true}, nil
	case first == "LOST":
		return residentStatus{lost: true}, nil
	case strings.HasPrefix(first, "EXIT:"):
		code, err := strconv.Atoi(strings.TrimPrefix(first, "EXIT:"))
		if err != nil {
			return residentStatus{}, fmt.Errorf("invalid resident exit status %q: %w", first, err)
		}
		return residentStatus{exited: true, code: code, output: rest}, nil
	case first != "ALIVE":
		return residentStatus{}, fmt.Errorf("unexpected resident status header %q", first)
	}
	return parseAliveResident(rest)
}

func parseAliveResident(body string) (residentStatus, error) {
	statusJSON, afterStatus, ok := splitSection(body, residentStatusMarker, residentBranchMarker)
	if !ok {
		return residentStatus{}, nil
	}
	branchRaw, diffRaw, hasDiff := splitMarkerLine(afterStatus, residentDiffMarker)
	var st residentStatus
	st.branch = strings.TrimSpace(branchRaw)
	if hasDiff {
		st.diffStat = strings.TrimSpace(diffRaw)
	}
	statusJSON = strings.TrimSpace(statusJSON)
	if statusJSON == "" {
		return st, nil
	}
	var wire durableStatusWire
	if err := json.Unmarshal([]byte(statusJSON), &wire); err != nil {
		return residentStatus{}, fmt.Errorf("parse durable status: %w", err)
	}
	applyDurableWire(&st, wire)
	return st, nil
}

func splitSection(body, startMarker, endMarker string) (section, rest string, ok bool) {
	_, afterStart, found := splitMarkerLine(body, startMarker)
	if !found {
		return "", "", false
	}
	section, rest, _ = splitMarkerLine(afterStart, endMarker)
	return section, rest, true
}

// splitMarkerLine splits text on the first standalone line matching marker,
// ignoring occurrences embedded inside JSON payloads or other text.
func splitMarkerLine(text, marker string) (before, after string, found bool) {
	pos := 0
	for pos <= len(text) {
		end := strings.IndexByte(text[pos:], '\n')
		var line string
		var next int
		if end < 0 {
			line = text[pos:]
			next = len(text)
		} else {
			line = text[pos : pos+end]
			next = pos + end + 1
		}
		if strings.TrimSuffix(line, "\r") == marker {
			return text[:pos], text[next:], true
		}
		if end < 0 {
			break
		}
		pos = next
	}
	return text, "", false
}

func applyDurableWire(st *residentStatus, wire durableStatusWire) {
	st.status = wire.Status
	st.turn = wire.Turn
	st.waiting = wire.Waiting
	st.question = wire.Question
	st.report = wire.Answer
	if st.report == "" {
		st.report = wire.Report
	}
	if st.report == "" {
		st.report = wire.FinalAnswer
	}
	st.progress = wire.Progress.toRunProgress()
	st.lastSeq = max(wire.LastSeq, wire.LastSeqCamel)
	st.eventsOffset = max(wire.EventsOffset, wire.EventsCamel)
	st.errMsg = wire.Reason
	if st.errMsg == "" {
		st.errMsg = wire.Error
	}
}

// statusReader shares one in-flight durable status exec per worker and
// rate-limits repeated reads within a minimum interval.
type statusReader struct {
	exec        func(pod string, stdin []byte, args ...string) ([]byte, error)
	look        chan struct{}
	minInterval func() time.Duration

	mu       sync.Mutex
	inFlight map[string]*statusCall
	cached   map[string]cachedStatus
}

type statusCall struct {
	done chan struct{}
	res  residentStatus
	err  error
}

type cachedStatus struct {
	at  time.Time
	res residentStatus
}

func newStatusReader(execFn func(string, []byte, ...string) ([]byte, error), look chan struct{}, interval func() time.Duration) *statusReader {
	return &statusReader{
		exec:        execFn,
		look:        look,
		minInterval: interval,
		inFlight:    map[string]*statusCall{},
		cached:      map[string]cachedStatus{},
	}
}

func (r *statusReader) Invalidate(id string) {
	r.mu.Lock()
	delete(r.inFlight, id)
	delete(r.cached, id)
	r.mu.Unlock()
}

func (r *statusReader) Forget(id string) {
	r.mu.Lock()
	delete(r.inFlight, id)
	delete(r.cached, id)
	r.mu.Unlock()
}

func (r *statusReader) Read(ctx context.Context, w checkout.Worker, id, sandbox, dir string) (residentStatus, error) {
	r.mu.Lock()
	if existing, ok := r.inFlight[id]; ok {
		r.mu.Unlock()
		return waitStatusCall(ctx, existing)
	}
	if c, ok := r.cached[id]; ok && time.Since(c.at) < r.minInterval() {
		r.mu.Unlock()
		return c.res, nil
	}
	call := &statusCall{done: make(chan struct{})}
	r.inFlight[id] = call
	r.mu.Unlock()

	res, err := r.runExec(ctx, w, sandbox, dir)
	call.res, call.err = res, err
	close(call.done)

	r.mu.Lock()
	if r.inFlight[id] == call {
		delete(r.inFlight, id)
		if err == nil {
			r.cached[id] = cachedStatus{at: time.Now(), res: res}
		}
	}
	r.mu.Unlock()
	return res, err
}

func waitStatusCall(ctx context.Context, call *statusCall) (residentStatus, error) {
	select {
	case <-call.done:
		return call.res, call.err
	case <-ctx.Done():
		return residentStatus{}, fmt.Errorf("wait for status read: %w", ctx.Err())
	}
}

func (r *statusReader) runExec(ctx context.Context, w checkout.Worker, sandbox, dir string) (residentStatus, error) {
	select {
	case r.look <- struct{}{}:
	case <-ctx.Done():
		return residentStatus{}, fmt.Errorf("acquire status slot: %w", ctx.Err())
	}
	defer func() { <-r.look }()
	out, err := r.exec(sandbox, nil, "sh", "-c", residentStatusScript(w, dir))
	if err != nil {
		return residentStatus{}, fmt.Errorf("exec durable status: %w", err)
	}
	return parseResidentStatus(out)
}

// residentLaunch is how a pool's agent hosts a resident worker and which model
// it starts on: the one asked for, or the first the agent offers.
func residentLaunch(pool, template, requested string) (worker checkout.Worker, model string, err error) {
	worker, ok := checkout.WorkerForPool(pool)
	if !ok {
		return checkout.Worker{}, "", &checkout.InvalidError{
			Reason: "pool " + pool + " has no agent that runs as a resident worker; workers run on: " +
				strings.Join(checkout.WorkerAgents(), ", "),
		}
	}
	h := checkout.ForPool(pool, template, "")
	model = strings.TrimSpace(requested)
	if model == "" && len(h.Models) > 0 {
		model = h.Models[0].ID
	}
	if model == "" {
		return checkout.Worker{}, "", &checkout.InvalidError{Reason: "resident " + h.Name + " worker requires a model"}
	}
	return worker, model, nil
}
