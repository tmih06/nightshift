package acpworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// errStopped ends a turn the lead asked to stop. The turn stays in flight in
// the state, so the worker resumes it.
var errStopped = errors.New("the lead asked the worker to stop")

// RunOptions start or resume a conversation.
type RunOptions struct {
	StateDir string
	Agent    string
	// Job is the assignment of a new conversation; a resume has none.
	Job    Job
	Resume bool
	// Profile is how to host the agent, in place of the one its name has.
	Profile *Profile
	// Stdout takes one status receipt per finished turn; Stderr the worker's
	// own diagnostics.
	Stdout io.Writer
	Stderr io.Writer
}

// engine hosts one conversation.
type engine struct {
	store  *Store
	prof   Profile
	stdout io.Writer
	stderr io.Writer

	session *agentSession
	inbox   *inbox
	// replaying holds the updates a loaded session replays out of the events.
	replaying bool

	mu    sync.Mutex
	turn  turnState
	calls map[string]*callState
}

// turnState is what the running turn has produced so far.
type turnState struct {
	text   strings.Builder
	answer string
}

// callState is one tool call of the agent, between its start and its end.
type callState struct {
	tool    string
	output  string
	own     bool
	ended   bool
	started bool
}

// Run hosts the conversation until the lead stops it, a one-shot turn ends,
// or the context is cancelled. A cancelled context leaves the turn in flight.
func Run(ctx context.Context, o RunOptions) (err error) {
	store, err := OpenStore(o.StateDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	if err := prepareJob(store, o); err != nil {
		return err
	}
	job := store.Job()
	prof, err := profileOf(o, job)
	if err != nil {
		return err
	}
	e := &engine{store: store, prof: prof, stdout: o.Stdout, stderr: o.Stderr, calls: map[string]*callState{}}
	tools, err := startMCP(ctx, e, e.logf)
	if err != nil {
		return err
	}
	defer tools.stop(ctx)
	proc, err := e.startAgent(ctx, job)
	if err != nil {
		return err
	}
	defer func() {
		if stopErr := proc.stop(); stopErr != nil {
			e.logf("could not stop the agent: %v", stopErr)
		}
	}()
	e.inbox = newInbox(job.ControlFile, job.RequestID, store.State())
	var tail sync.WaitGroup
	followCtx, stopFollow := context.WithCancel(ctx)
	defer func() { stopFollow(); tail.Wait() }()
	tail.Add(1)
	go func() { defer tail.Done(); e.inbox.follow(followCtx) }()
	if err := e.startSession(ctx, job, tools.url); err != nil {
		return err
	}
	return e.loop(ctx, job)
}

func profileOf(o RunOptions, job Job) (Profile, error) {
	if o.Profile != nil {
		return *o.Profile, nil
	}
	return ProfileFor(job.Agent)
}

// prepareJob records a new assignment, or checks that a repeated run is the
// same one: a state directory belongs to one assignment.
func prepareJob(store *Store, o RunOptions) error {
	if o.Resume {
		if !store.HasJob() {
			return errors.New("there is nothing to resume in " + o.StateDir)
		}
		return nil
	}
	want := o.Job
	want.Agent = o.Agent
	if !store.HasJob() {
		return store.SetJob(want)
	}
	have := store.Job()
	if have.RequestID != want.RequestID || have.Cwd != want.Cwd || have.Model != want.Model ||
		have.Prompt != want.Prompt || have.Agent != want.Agent {
		return errors.New("this state directory belongs to another assignment: use a new one")
	}
	return nil
}

// agentProc is the running ACP server.
type agentProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *agentProc) stop() error {
	var err error
	if p.cmd.Process != nil {
		if kerr := p.cmd.Process.Kill(); kerr != nil && !errors.Is(kerr, os.ErrProcessDone) {
			err = fmt.Errorf("kill the agent: %w", kerr)
		}
	}
	<-p.done
	return err
}

func (e *engine) startAgent(ctx context.Context, job Job) (*agentProc, error) {
	argv := e.prof.argv(job.Model)
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return nil, fmt.Errorf("find %s: %w", argv[0], err)
	}
	// The argv is the profile's, so the command is built whole, and the
	// context stops it below, rather than being handed to exec as input.
	cmd := &exec.Cmd{Path: path, Args: argv, Dir: job.Cwd, WaitDelay: 3 * time.Second}
	logf, err := openFile(filepath.Join(filepath.Dir(job.EventsFile), "agent.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return nil, fmt.Errorf("open the agent's log: %w", err)
	}
	cmd.Stderr = logf
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pipe the agent's input: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pipe the agent's output: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", argv[0], err)
	}
	proc := &agentProc{cmd: cmd, done: make(chan struct{})}
	conn := newRPCConn(stdin, stdout, e)
	e.session = &agentSession{conn: conn}
	go func() {
		if werr := cmd.Wait(); werr != nil {
			e.logf("the agent exited: %v", werr)
		}
		if cerr := logf.Close(); cerr != nil {
			e.logf("could not close the agent's log: %v", cerr)
		}
		close(proc.done)
	}()
	go func() {
		select {
		case <-ctx.Done():
			if serr := cmd.Process.Signal(os.Interrupt); serr != nil && !errors.Is(serr, os.ErrProcessDone) {
				e.logf("could not interrupt the agent: %v", serr)
			}
		case <-proc.done:
		}
	}()
	return proc, nil
}

func (e *engine) startSession(ctx context.Context, job Job, toolsURL string) error {
	if err := e.session.initialize(ctx); err != nil {
		return fmt.Errorf("start the agent: %w", err)
	}
	loaded := false
	if id := e.store.State().SessionID; id != "" {
		e.mu.Lock()
		e.replaying = true
		e.mu.Unlock()
		err := e.session.load(ctx, id, job.Cwd, toolsURL)
		e.mu.Lock()
		e.replaying = false
		e.mu.Unlock()
		loaded = err == nil
		if err != nil {
			e.logf("could not load session %s, starting a new one: %v", id, err)
		}
	}
	if !loaded {
		if err := e.session.create(ctx, job.Cwd, toolsURL); err != nil {
			return fmt.Errorf("open a session: %w", err)
		}
	}
	if e.prof.Mode != "" {
		if err := e.session.setMode(ctx, e.prof.Mode); err != nil {
			e.logf("could not set the %s mode: %v", e.prof.Mode, err)
		}
	}
	id := e.session.id
	return e.store.Update(func(s *State) { s.SessionID = id })
}

// loop runs the turns: the assignment first, then each message of the lead.
func (e *engine) loop(ctx context.Context, job Job) error {
	st := e.store.State()
	switch {
	case st.InFlight != nil:
		if err := e.runTurn(ctx, *st.InFlight, true); err != nil {
			return stopOrFail(err)
		}
	case st.Turn == 0:
		if err := e.runTurn(ctx, Turn{RequestID: job.RequestID, Text: job.Prompt}, false); err != nil {
			return stopOrFail(err)
		}
	}
	for job.Resident {
		msg, ok := e.inbox.next(ctx)
		if !ok {
			return nil
		}
		turn := Turn{RequestID: msg.RequestID, Text: msg.Text}
		if err := e.admit(msg, turn); err != nil {
			return err
		}
		if err := e.runTurn(ctx, turn, false); err != nil {
			return stopOrFail(err)
		}
	}
	return nil
}

func stopOrFail(err error) error {
	if errors.Is(err, errStopped) {
		return nil
	}
	return err
}

// admit records a message as taken, before its turn starts, so a restart does
// not admit it again.
func (e *engine) admit(msg message, turn Turn) error {
	return e.store.Update(func(s *State) {
		s.LastSeq = max(s.LastSeq, msg.Seq)
		if msg.Seq <= 0 {
			s.LastOffset = max(s.LastOffset, msg.End)
		}
		s.InFlight = &turn
	})
}

// runTurn sends one input to the agent and commits what comes of it. A turn
// that was in flight when the worker stopped is picked up again, not repeated.
func (e *engine) runTurn(ctx context.Context, t Turn, again bool) error {
	text, err := e.recordInput(t, again)
	if err != nil {
		return err
	}
	if err := e.store.Update(func(s *State) {
		s.Status, s.Waiting, s.Question, s.Ask, s.InFlight = "placed", false, "", nil, &t
	}); err != nil {
		return err
	}
	e.mu.Lock()
	e.turn = turnState{}
	e.calls = map[string]*callState{}
	e.mu.Unlock()
	res, err := e.prompt(ctx, text)
	if err != nil {
		return err
	}
	return e.finishTurn(res)
}

// recordInput commits the input of a turn, and says what to send the agent.
// A turn picked up again has its input recorded already, unless the worker
// stopped before it could; the agent, which has the message, is told to go on.
func (e *engine) recordInput(t Turn, again bool) (string, error) {
	if again && e.hasInput(t.RequestID) {
		return "You were interrupted. Carry on with the task from where you left off.", nil
	}
	if _, err := e.store.Append(Event{Type: eventInput, Content: t.Text, RequestID: t.RequestID}); err != nil {
		return "", err
	}
	return t.Text, nil
}

// prompt sends text and waits for the turn to end, unless the lead says stop.
func (e *engine) prompt(ctx context.Context, text string) (promptResult, error) {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-e.inbox.stopSeen:
			if err := e.session.cancel(); err != nil {
				e.logf("could not cancel the turn: %v", err)
			}
			cancel()
		case <-turnCtx.Done():
		}
	}()
	res, err := e.session.prompt(turnCtx, text)
	if err != nil {
		select {
		case <-e.inbox.stopSeen:
			return promptResult{}, errStopped
		default:
		}
		if ctx.Err() != nil {
			return promptResult{}, fmt.Errorf("the worker was cancelled: %w", ctx.Err())
		}
		if ferr := e.failTurn(err); ferr != nil {
			e.logf("could not record the failed turn: %v", ferr)
		}
		return promptResult{}, fmt.Errorf("the agent could not answer: %w", err)
	}
	return res, nil
}

// failTurn records a turn that ended in an error the agent reported.
func (e *engine) failTurn(cause error) error {
	e.flushText()
	if _, err := e.store.Append(Event{Type: eventUsage, StopReason: "error", Usage: e.usageOf(promptResult{})}); err != nil {
		return err
	}
	return e.store.Update(func(s *State) {
		s.Status, s.Reason, s.Waiting, s.InFlight = "unanswered", cause.Error(), false, nil
	})
}

func (e *engine) hasInput(requestID string) bool {
	raw, err := readFile(e.store.Job().EventsFile)
	if err != nil {
		return false
	}
	quoted, err := json.Marshal(requestID)
	return err == nil && strings.Contains(string(raw), `"request_id":`+string(quoted))
}

// finishTurn commits the end of a turn: what the agent said last, the usage,
// and a question, if it asked one. A turn that asked ends on the answer to
// the question, as the lead sees it.
func (e *engine) finishTurn(res promptResult) error {
	e.flushText()
	st := e.store.State()
	stop := res.stopReason()
	if st.Ask != nil {
		stop = "tool_use"
	}
	if _, err := e.store.Append(Event{Type: eventUsage, StopReason: stop, Usage: e.usageOf(res)}); err != nil {
		return err
	}
	if st.Ask != nil {
		if _, err := e.store.Append(Event{Type: eventToolResult, CallID: st.Ask.CallID, Tool: askTool, Output: "asked"}); err != nil {
			return err
		}
	}
	e.mu.Lock()
	answer := e.turn.answer
	e.mu.Unlock()
	err := e.store.Update(func(s *State) {
		s.Turn++
		s.Status, s.Waiting, s.InFlight = "done", true, nil
		s.Answer = answer
		if s.Ask != nil {
			s.Question = s.Ask.Question
		}
		s.Ask = nil
	})
	if err != nil {
		return err
	}
	return e.printReceipt()
}

func (e *engine) printReceipt() error {
	raw, err := json.Marshal(e.store.Receipt())
	if err != nil {
		return fmt.Errorf("encode the receipt: %w", err)
	}
	if _, err := fmt.Fprintln(e.stdout, string(raw)); err != nil {
		return fmt.Errorf("print the receipt: %w", err)
	}
	return nil
}

func (e *engine) usageOf(res promptResult) map[string]any {
	return map[string]any{
		"provider":          e.prof.Provider,
		"model":             e.store.Job().Model,
		"input_tokens":      res.Usage.InputTokens,
		"output_tokens":     res.Usage.OutputTokens,
		"cache_read_tokens": res.Usage.CachedReadTokens,
		"cost_usd":          0,
	}
}

func (e *engine) logf(format string, args ...any) {
	note(e.stderr, "acpworker: "+format, args...)
}

// flushText commits the agent's text since the last flush as one event.
func (e *engine) flushText() {
	e.mu.Lock()
	text := strings.TrimSpace(e.turn.text.String())
	e.turn.text.Reset()
	if text != "" {
		e.turn.answer = text
	}
	e.mu.Unlock()
	if text != "" {
		if _, err := e.store.Append(Event{Type: eventText, Content: text}); err != nil {
			e.logf("could not record the agent's text: %v", err)
		}
	}
}

// ask is the ask_lead tool: it records the question and the call, and tells
// the agent to end its turn.
func (e *engine) ask(question string) string {
	if e.store.State().Ask != nil {
		return "You have already asked your lead a question this turn. End your turn and wait for the answer."
	}
	e.flushText()
	callID := fmt.Sprintf("ask-%d", e.store.State().Turn+1)
	if _, err := e.store.Append(Event{Type: eventToolCall, CallID: callID, Tool: askTool, Input: map[string]any{keyQuestion: question}}); err != nil {
		e.logf("could not record the question: %v", err)
	}
	if err := e.store.Update(func(s *State) { s.Ask = &Ask{CallID: callID, Question: question} }); err != nil {
		e.logf("could not save the question: %v", err)
	}
	return "Your question was sent to your lead. End your turn now, with no further tool calls: the answer arrives as your next message."
}

// progress is the update_progress tool.
func (e *engine) progress(p Progress) string {
	revision := 0
	if err := e.store.Update(func(s *State) {
		if s.Progress != nil {
			revision = s.Progress.Revision
		}
		revision++
		p.Revision = revision
		s.Progress = &p
	}); err != nil {
		e.logf("could not save the checkpoint: %v", err)
	}
	return fmt.Sprintf("Checkpoint %d saved.", revision)
}

// notify takes the agent's session updates.
func (e *engine) notify(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	u, _, ok := parseUpdate(params)
	if !ok {
		return
	}
	e.mu.Lock()
	replay := e.replaying
	e.mu.Unlock()
	if replay {
		return
	}
	switch u.SessionUpdate {
	case "agent_message_chunk":
		e.mu.Lock()
		e.turn.text.WriteString(u.Text)
		e.mu.Unlock()
	case "tool_call", "tool_call_update":
		e.onTool(&u)
	}
}

// request answers what the agent asks of its client.
func (e *engine) request(method string, params json.RawMessage) (any, error) {
	if method == "session/request_permission" {
		return permissionAnswer(params), nil
	}
	return nil, errors.New("the worker does not offer " + method)
}

// onTool records the start and the end of a tool call.
func (e *engine) onTool(u *acpUpdate) {
	start, end, tool, output := e.trackCall(u)
	if start {
		e.flushText()
		if _, err := e.store.Append(Event{Type: eventToolCall, CallID: u.ToolCallID, Tool: tool, Input: u.toolInput()}); err != nil {
			e.logf("could not record a tool call: %v", err)
		}
	}
	if end {
		if output == "" {
			output = u.Status
		}
		if _, err := e.store.Append(Event{Type: eventToolResult, CallID: u.ToolCallID, Tool: tool, Output: output}); err != nil {
			e.logf("could not record a tool result: %v", err)
		}
	}
}

// trackCall folds an update into the call it belongs to, and says whether it
// is the call's start or its end. The worker's own tools are recorded where
// they are called, so the agent's view of them says neither.
func (e *engine) trackCall(u *acpUpdate) (start, end bool, tool, output string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cs := e.calls[u.ToolCallID]
	if cs == nil {
		cs = &callState{tool: u.toolName(), own: u.isWorkerTool()}
		e.calls[u.ToolCallID] = cs
	}
	if text := u.text(u.ToolOutput); text != "" && u.SessionUpdate == "tool_call_update" {
		cs.output = text
	}
	start = !cs.started && !cs.own
	cs.started = true
	end = !cs.ended && !cs.own && (u.Status == "completed" || u.Status == "failed")
	if end {
		cs.ended = true
	}
	return start, end, cs.tool, cs.output
}
