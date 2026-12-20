package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// The worker tools are everything a lead can do (plus snapshot suggestions). Their results are text
// for a model's context: the outcome first, encoded through one bounded
// writer, so no result exceeds its cap however much the workers have to say.
const (
	schemaString      = "string"
	schemaBoolean     = "boolean"
	schemaInteger     = "integer"
	workerArg         = "worker"
	textField         = "text"
	parentArg         = "parent"
	maxToolResult     = v1.MaxDiffBytes // nothing a tool says exceeds a diff
	maxTranscriptText = v1.MaxTranscriptBytes
	maxSummaryText    = 8 << 10
	maxReportText     = 16 << 10 // multi-worker reports: wait and list
	maxFieldText      = 1000     // one question, report, or progress line
	maxEventText      = 300      // one transcript event
	maxListWorkers    = 200      // the most workers list_workers names

	defaultWaitSeconds = 60

	defaultParent = "lead"
)

// bounded is the one encoder every tool result is written through. Writes
// that would pass max are cut once at a rune boundary with an ASCII ellipsis
// and everything after them is dropped, so String is never longer than max
// and building the result never costs more memory than the result itself.
type bounded struct {
	b   strings.Builder
	max int
	cut bool
}

func newBounded(limit int) *bounded {
	return &bounded{max: limit}
}

// write appends s, or as much of it as fits before the cap. The first cut is
// the only one: the ellipsis is its end.
func (w *bounded) write(s string) {
	if w.cut {
		return
	}
	if w.b.Len()+len(s) <= w.max {
		w.b.WriteString(s)
		return
	}
	room := w.max - 3 - w.b.Len()
	if room <= 0 {
		w.cut = true
		return
	}
	for room > 0 && (s[room]&0xC0) == 0x80 {
		room--
	}
	w.b.WriteString(s[:room])
	w.b.WriteString("...")
	w.cut = true
}

func (w *bounded) printf(format string, args ...any) {
	w.write(fmt.Sprintf(format, args...))
}

func (w *bounded) String() string { return w.b.String() }

// clip shortens s to at most max bytes, ending with an ASCII ellipsis when it
// cuts. The cut never lands inside a multi-byte rune. Where the bounded
// encoder caps the whole result, clip budgets one field inside it.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	if limit <= 3 {
		return s[:limit]
	}
	cut := limit - 3
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}

// oneLine flattens s for a single-line report.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// feedback is a tool result with isError set: feedback the model can act on,
// as opposed to a protocol error, which it cannot. Backend failures a retry
// or a different argument could fix are feedback; only an internal server
// error is a protocol error.
type feedback struct{ text string }

func (f *feedback) Error() string { return f.text }

func say(format string, args ...any) *feedback {
	return &feedback{text: fmt.Sprintf(format, args...)}
}

// lead is what one tools/call acts with: the Runs the caller's token may use,
// already scoped when the token is, and the parent this call defaults to.
type lead struct {
	runs     Runs
	roles    func(context.Context) ([]v1.Role, error) // the user's current role mapping
	snapshot Snapshot
	scoped   bool
	parent   string // the token's parent when scoped
	cluster  string // the only cluster this phase supports
}

// parentOr is the parent a call applies to: forced for a scoped token, the
// argument or the default for a full one.
func (l lead) parentOr(arg string) string {
	if l.scoped {
		return l.parent
	}
	if arg != "" {
		return arg
	}
	return defaultParent
}

// toolErr is how a backend error reaches the model: internal errors are
// protocol errors, everything else is feedback it can act on.
func toolErr(err error) error {
	p := problemOf(err)
	if p.Status == http.StatusInternalServerError {
		return &rpcError{Code: rpcInternalError, Message: "the server failed: " + p.Detail}
	}
	return &feedback{text: p.Detail}
}

// decodeArgs reads one tool's arguments. A body that does not fit the tool's
// schema is a protocol error; a schema-fit body with bad values is feedback,
// so the model can correct it.
func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return &rpcError{Code: rpcInvalidParams, Message: "arguments do not fit the tool's schema: " + err.Error()}
	}
	return nil
}

// mcpTool is one tool: what tools/list says about it and what tools/call runs.
// run writes the result text into out, whose cap the tool chose, and returns
// an error instead when there is nothing to report: feedback the model can
// act on, or a protocol error.
type mcpTool struct {
	spec   toolSpec
	maxOut int
	run    func(l lead, ctx context.Context, out *bounded, args json.RawMessage) error
}

// toolSpec is the wire shape of one tool in tools/list.
type toolSpec struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema inputSchema `json:"inputSchema"`
}

// inputSchema is the JSON schema of a tool's arguments: an object of named
// properties, some required.
type inputSchema struct {
	Type       string                `json:"type"`
	Properties map[string]schemaProp `json:"properties"`
	Required   []string              `json:"required,omitempty"`
}

// schemaProp is one argument's JSON schema.
type schemaProp struct {
	Type        string      `json:"type"`
	Description string      `json:"description,omitempty"`
	Items       *schemaProp `json:"items,omitempty"`
	Enum        []string    `json:"enum,omitempty"`
}

// prop is a string argument with its description.
func prop(description string) schemaProp {
	return schemaProp{Type: schemaString, Description: description}
}

// objectSchema assembles one tool's input schema.
func objectSchema(required []string, properties map[string]schemaProp) inputSchema {
	return inputSchema{Type: "object", Properties: properties, Required: required}
}

func workerTools(roles []v1.Role) []mcpTool {
	return []mcpTool{spawnTool(roles), messageTool(), waitTool(), getTool(), listTool(), stopTool(), suggestSnapshotTool()}
}

// roleProp is the role argument: its enum is the roles the user's mapping
// holds right now, so a lead picks a job and never an agent, model, or effort.
func roleProp(roles []v1.Role) schemaProp {
	names := make([]string, 0, len(roles))
	notes := make([]string, 0, len(roles))
	for _, r := range roles {
		names = append(names, r.Name)
		if r.Note != "" {
			notes = append(notes, r.Name+": "+r.Note)
		}
	}
	desc := "The role of the worker; Nightshift picks the agent, model, and effort for it."
	if len(notes) > 0 {
		desc += " " + strings.Join(notes, "; ") + "."
	}
	if len(names) > 0 {
		desc += " Empty uses " + names[0] + "."
	}
	return schemaProp{Type: schemaString, Description: desc, Enum: names}
}

func spawnTool(roles []v1.Role) mcpTool {
	return mcpTool{
		spec: toolSpec{
			Name: "spawn_worker",
			Description: "Start a coding worker on a repository. It clones the repository into its own sandbox " +
				"and works on the task without asking for approvals. Returns the worker's id at once; the worker " +
				"runs in the background. Spawning again with the same name returns the same worker.",
			InputSchema: objectSchema([]string{"repo", "task"}, map[string]schemaProp{
				"repo":    prop("The repository's https clone address, without credentials."),
				"task":    prop("The task, in the words the agent is given."),
				"role":    roleProp(roles),
				"name":    prop("A short handle for the worker under its lead. Reusing it returns the same worker instead of starting a second one."),
				"branch":  prop("The branch the worker works on. Empty names one after the worker."),
				"cluster": prop("The cluster to run on. Only the server's own cluster is supported; omit it."),
				parentArg: prop("The lead identity that owns the worker; default lead. A workers token always uses the lead it is bound to."),
			}),
		},
		maxOut: maxSummaryText,
		run:    lead.spawnWorker,
	}
}

func messageTool() mcpTool {
	return mcpTool{
		spec: toolSpec{
			Name: "message_worker",
			Description: "Send a message to a worker: steer it mid-turn, or answer the question it is waiting on. " +
				"The message is sequenced; repeating the same id returns the first delivery instead of doubling it.",
			InputSchema: objectSchema([]string{workerArg, textField}, map[string]schemaProp{
				workerArg: prop("The worker id spawn_worker returned."),
				textField: prop("The message."),
				"id":      prop("A caller-chosen id that deduplicates retries."),
			}),
		},
		maxOut: maxSummaryText,
		run:    lead.messageWorker,
	}
}

func waitTool() mcpTool {
	return mcpTool{
		spec: toolSpec{
			Name: "wait_for_workers",
			Description: "Block until workers are waiting, moving, done, or failed: their turn has ended or they " +
				"need something. Use it instead of polling. A timeout is a clean outcome and returns the workers' " +
				"current states, not an error.",
			InputSchema: objectSchema(nil, map[string]schemaProp{
				"workers": {Type: "array", Items: &schemaProp{Type: schemaString}, Description: "The worker ids to wait on. Absent means all of this lead's workers."},
				"all":     {Type: schemaBoolean, Description: "Wait for every worker instead of any one. Default false."},
				"timeout": {Type: schemaInteger, Description: "Seconds to wait, at most 300. Default 60."},
				parentArg: prop("The lead identity whose workers are meant; default lead. A workers token always uses the lead it is bound to."),
			}),
		},
		maxOut: maxReportText,
		run:    lead.waitWorkers,
	}
}

func getTool() mcpTool {
	return mcpTool{
		spec: toolSpec{
			Name: "get_worker",
			Description: "Read one worker. The summary view is compact: state, question, report, and progress. " +
				"The transcript view is one page of its committed events; pass the page's next offset as after to " +
				"read on. The diff view is its branch's diff against the base, stat only when asked.",
			InputSchema: objectSchema([]string{workerArg}, map[string]schemaProp{
				workerArg: prop("The worker id."),
				"view":    {Type: schemaString, Enum: []string{"summary", "transcript", "diff"}, Description: "What to read. Default summary."},
				"after":   {Type: schemaInteger, Description: "Transcript view: the byte offset the previous page ended at. Default 0."},
				"limit":   {Type: schemaInteger, Description: "Transcript view: the most events in the page, 1 to 100. Default 100."},
				"stat":    {Type: schemaBoolean, Description: "Diff view: return only the diff stat, without the patch. Default false."},
			}),
		},
		maxOut: maxToolResult,
		run:    lead.getWorker,
	}
}

func listTool() mcpTool {
	return mcpTool{
		spec: toolSpec{
			Name:        "list_workers",
			Description: "This lead's workers, one line each: id, state, whether a question or report is pending.",
			InputSchema: objectSchema(nil, map[string]schemaProp{
				parentArg: prop("The lead identity whose workers are meant; default lead. A workers token always uses the lead it is bound to."),
			}),
		},
		maxOut: maxReportText,
		run:    lead.listWorkers,
	}
}

func stopTool() mcpTool {
	return mcpTool{
		spec: toolSpec{
			Name: "stop_worker",
			Description: "End a worker and destroy its sandbox. Its volume is destroyed too unless keep is set. " +
				"The worker's final state is reported.",
			InputSchema: objectSchema([]string{workerArg}, map[string]schemaProp{
				workerArg: prop("The worker id."),
				"keep":    {Type: schemaBoolean, Description: "Keep the worker's volume and the work on it. Default false."},
			}),
		},
		maxOut: maxSummaryText,
		run:    lead.stopWorker,
	}
}

func suggestSnapshotTool() mcpTool {
	return mcpTool{
		spec: toolSpec{
			Name: "suggest_snapshot_addition",
			Description: "Suggest baking a tool into the next sandbox snapshot build, so later runs never reinstall it. " +
				"Use it when a task needs a tool the snapshot lacks (for example bun or an apt package). The suggestion " +
				"is queued for the operator to approve; approved additions land in the next build.",
			InputSchema: objectSchema([]string{"tool"}, map[string]schemaProp{
				"tool":   prop("What to bake in: a runtime (bun, node, go, python3), apt:<package>, npm:<package>@<version>, or a bare apt package name."),
				"reason": prop("Why the next run needs it, in one line."),
			}),
		},
		maxOut: maxSummaryText,
		run:    lead.suggestSnapshot,
	}
}

func (l lead) suggestSnapshot(ctx context.Context, out *bounded, args json.RawMessage) error {
	var in v1.SuggestionRequest
	if err := decodeArgs(args, &in); err != nil {
		return err
	}
	if l.snapshot == nil {
		return say("snapshot suggestions are not enabled on this server")
	}
	suggestion, err := l.snapshot.Suggest(ctx, in, "mcp:"+l.parentOr(""))
	if err != nil {
		return toolErr(err)
	}
	out.printf("queued %s (%s); it lands in the next snapshot build once approved", suggestion.Tool, suggestion.ID)
	return nil
}

// findTool is the registry entry of one tool, or false.
func findTool(name string) (mcpTool, bool) {
	for _, tool := range workerTools(nil) {
		if tool.spec.Name == name {
			return tool, true
		}
	}
	return mcpTool{}, false
}

// mcpToolList is the tools in a fixed order, as tools/list returns them.
func mcpToolList(roles []v1.Role) []toolSpec {
	tools := workerTools(roles)
	out := make([]toolSpec, len(tools))
	for i := range tools {
		out[i] = tools[i].spec
	}
	return out
}

func (l lead) spawnWorker(ctx context.Context, out *bounded, args json.RawMessage) error {
	var in struct {
		Repo    string `json:"repo"`
		Task    string `json:"task"`
		Role    string `json:"role"`
		Agent   string `json:"agent"`
		Model   string `json:"model"`
		Name    string `json:"name"`
		Branch  string `json:"branch"`
		Cluster string `json:"cluster"`
		Parent  string `json:"parent"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Repo) == "" {
		return say("repo is required: the repository's https clone address")
	}
	if strings.TrimSpace(in.Task) == "" {
		return say("task is required: what the worker should do")
	}
	if in.Cluster != "" && in.Cluster != l.cluster {
		return say("cluster %q is not available: this server runs workers only on its own cluster %q", in.Cluster, l.cluster)
	}
	if in.Agent != "" || in.Model != "" {
		return say("agent and model are not arguments: pass a role and Nightshift picks them")
	}
	role, err := l.roleFor(ctx, in.Role)
	if err != nil {
		return err
	}
	req := v1.RunRequest{
		Source:   v1.RunSource{CloneURL: in.Repo, Branch: in.Branch},
		Prompt:   in.Task,
		Agent:    role.Agent,
		Model:    role.ModelID(),
		Name:     in.Name,
		Parent:   l.parentOr(in.Parent),
		Resident: true,
	}
	if why := req.Problem(); why != "" {
		return say("the worker cannot be spawned: %s", why)
	}
	run, err := l.runs.Create(req)
	if err != nil {
		return toolErr(err)
	}
	out.printf("spawned worker %s", run.ID)
	if run.Name != "" {
		out.printf(" (%s)", run.Name)
	}
	out.printf(": %s", run.State)
	return nil
}

// roleFor is the role the lead named in the user's mapping as it stands now.
func (l lead) roleFor(ctx context.Context, name string) (v1.Role, error) {
	roles, err := l.roles(ctx)
	if err != nil {
		return v1.Role{}, say("the role mapping cannot be read: %v", err)
	}
	role, ok := pickRole(roles, name)
	if !ok {
		return v1.Role{}, say("role %q is not one of %s", name, roleNames(roles))
	}
	return role, nil
}

// pickRole is the role the lead named in the user's mapping, or the mapping's
// first when it named none.
func pickRole(roles []v1.Role, name string) (v1.Role, bool) {
	name = v1.NormalRoleName(name)
	for i := range roles {
		if name == "" || roles[i].Name == name {
			return roles[i], true
		}
	}
	return v1.Role{}, false
}

func roleNames(roles []v1.Role) string {
	names := make([]string, len(roles))
	for i := range roles {
		names[i] = roles[i].Name
	}
	return strings.Join(names, ", ")
}

func (l lead) messageWorker(_ context.Context, out *bounded, args json.RawMessage) error {
	var in struct {
		Worker string `json:"worker"`
		Text   string `json:"text"`
		ID     string `json:"id"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Worker) == "" {
		return say("worker is required: the id spawn_worker returned")
	}
	req := v1.RunMessageRequest{Text: in.Text, ID: in.ID}
	if why := req.Problem(); why != "" {
		return say("the message cannot be sent: %s", why)
	}
	msg, err := l.runs.Message(in.Worker, req)
	if err != nil {
		return toolErr(err)
	}
	out.printf("message %d accepted for worker %s", msg.Seq, in.Worker)
	return nil
}

func (l lead) waitWorkers(ctx context.Context, out *bounded, args json.RawMessage) error {
	var in struct {
		Workers []string `json:"workers"`
		All     bool     `json:"all"`
		Timeout float64  `json:"timeout"`
		Parent  string   `json:"parent"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return err
	}
	secs := float64(defaultWaitSeconds)
	if in.Timeout != 0 {
		if in.Timeout < 0 {
			return say("timeout must be zero or more seconds")
		}
		secs = in.Timeout
	}
	if secs > v1.MaxWorkerWaitSeconds {
		secs = v1.MaxWorkerWaitSeconds
	}
	ids, err := l.waitIDs(in.Workers, in.Parent)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		out.printf("no workers of parent %s exist; nothing to wait for", l.parentOr(in.Parent))
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, time.Duration(secs*float64(time.Second)))
	defer cancel()
	runs, err := l.runs.Wait(wait, ids, in.All)
	timed := false
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && errors.Is(wait.Err(), context.DeadlineExceeded) {
			timed = true
		} else {
			return toolErr(err)
		}
	}
	writeWaitOutcome(out, ids, runs, waitOutcome{all: in.All, seconds: secs, timedOut: timed})
	return nil
}

// waitIDs is the workers the call means: the named ones, or every one of
// the parent the call applies to when none are named.
func (l lead) waitIDs(workers []string, parentArg string) ([]string, error) {
	if len(workers) > 0 {
		return workers, nil
	}
	parent := l.parentOr(parentArg)
	list, err := l.runs.List("")
	if err != nil {
		return nil, toolErr(err)
	}
	var ids []string
	for i := range list {
		if list[i].Parent == parent {
			ids = append(ids, list[i].ID)
		}
	}
	return ids, nil
}

func settled(state string) bool {
	switch state {
	case v1.RunWaiting, v1.RunMoving, v1.RunDone, v1.RunFailed:
		return true
	}
	return false
}

// writeWaitOutcome is the report of a wait, outcome first. The backend's
// timeout snapshot carries the workers' current states; an id it does not
// answer for is reported as unknown.
type waitOutcome struct {
	all      bool
	seconds  float64
	timedOut bool
}

func writeWaitOutcome(out *bounded, ids []string, runs []v1.Run, outcome waitOutcome) {
	ready := 0
	for i := range runs {
		if settled(runs[i].State) {
			ready++
		}
	}
	verb := "are"
	if ready == 1 {
		verb = "is"
	}
	switch {
	case outcome.timedOut:
		out.printf("timed out after %gs: %d of %d workers %s waiting, moving, done, or failed", outcome.seconds, ready, len(ids), verb)
	case outcome.all:
		out.printf("all %d workers %s waiting, moving, done, or failed", len(ids), verb)
	default:
		out.printf("%d of %d workers %s waiting, moving, done, or failed", ready, len(ids), verb)
	}
	seen := make(map[string]bool, len(runs))
	for i := range runs {
		seen[runs[i].ID] = true
		out.write("\n")
		writeWorkerState(out, runs[i])
	}
	for _, id := range ids {
		if !seen[id] {
			out.printf("\n%s: unknown", id)
		}
	}
}

// writeWorkerState is one worker's lines inside a wait report: its first line
// and then its detail.
func writeWorkerState(out *bounded, run v1.Run) {
	out.printf("%s: %s", run.ID, run.State)
	if run.Turn > 0 {
		out.printf(" (turn %d)", run.Turn)
	}
	writeWorkerDetail(out, run)
}

// writeWorkerDetail is what a worker currently has to say, indented under its
// first line.
func writeWorkerDetail(out *bounded, run v1.Run) {
	if run.Question != "" {
		out.printf("\n  question: %s", clip(oneLine(run.Question), maxFieldText))
	}
	if run.Error != "" {
		out.printf("\n  error: %s", clip(oneLine(run.Error), maxFieldText))
	}
	if run.Progress != nil {
		if line := progressLine(run.Progress); line != "" {
			out.printf("\n  progress: %s", clip(oneLine(line), maxFieldText))
		}
	}
	if run.Report != "" {
		out.printf("\n  report: %s", clip(oneLine(run.Report), maxFieldText))
	}
}

// progressLine is the compact shape of a worker's checkpoint.
func progressLine(p *v1.RunProgress) string {
	var parts []string
	if p.CurrentStep != "" {
		parts = append(parts, "now: "+p.CurrentStep)
	}
	if p.NextAction != "" {
		parts = append(parts, "next: "+p.NextAction)
	}
	if len(p.Blockers) > 0 {
		parts = append(parts, "blocked: "+strings.Join(p.Blockers, "; "))
	}
	if len(parts) == 0 && len(p.CompletedWork) > 0 {
		parts = append(parts, "done: "+p.CompletedWork[len(p.CompletedWork)-1])
	}
	if p.Revision > 0 {
		parts = append(parts, fmt.Sprintf("revision %d", p.Revision))
	}
	return strings.Join(parts, "; ")
}

// getArgs is what get_worker takes.
type getArgs struct {
	Worker string `json:"worker"`
	View   string `json:"view"`
	After  int64  `json:"after"`
	Limit  int    `json:"limit"`
	Stat   bool   `json:"stat"`
}

func (l lead) getWorker(ctx context.Context, out *bounded, args json.RawMessage) error {
	var in getArgs
	if err := decodeArgs(args, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Worker) == "" {
		return say("worker is required: the id spawn_worker returned")
	}
	switch in.View {
	case "", "summary":
		out.max = maxSummaryText
		return l.workerSummary(in.Worker, out)
	case "transcript":
		out.max = maxTranscriptText
		return l.workerTranscript(ctx, in, out)
	case "diff":
		return l.workerDiff(in, out)
	}
	return say("view %q is not one of summary, transcript, or diff", in.View)
}

func (l lead) workerSummary(id string, out *bounded) error {
	run, _, err := l.runs.Watch(id)
	if err != nil {
		return toolErr(err)
	}
	out.printf("%s: %s", run.ID, run.State)
	var bits []string
	if run.Turn > 0 {
		bits = append(bits, fmt.Sprintf("turn %d", run.Turn))
	}
	if run.Node != "" {
		bits = append(bits, "node "+run.Node)
	}
	if len(bits) > 0 {
		out.printf(" (%s)", strings.Join(bits, ", "))
	}
	if run.Branch != "" {
		out.printf("\nbranch: %s", run.Branch)
	}
	if run.DiffStat != "" {
		out.printf("\ndiff: %s", clip(oneLine(run.DiffStat), maxEventText))
	}
	writeWorkerDetail(out, run)
	return nil
}

func (l lead) workerTranscript(ctx context.Context, in getArgs, out *bounded) error {
	if in.After < 0 {
		return say("after must be a byte offset of zero or more")
	}
	limit := in.Limit
	if limit == 0 {
		limit = v1.MaxTranscriptEvents
	}
	if limit < 0 || limit > v1.MaxTranscriptEvents {
		return say("limit must be between 1 and %d", v1.MaxTranscriptEvents)
	}
	page, err := l.runs.Transcript(ctx, in.Worker, v1.TranscriptQuery{After: in.After, Limit: limit})
	if err != nil {
		return toolErr(err)
	}
	out.printf("transcript of %s: %d events, next offset %d", in.Worker, len(page.Events), page.Next)
	if page.Truncated {
		out.write(" (truncated)")
	}
	for i := range page.Events {
		out.write("\n")
		writeEventLine(out, page.Events[i])
	}
	return nil
}

// writeEventLine is one transcript event in one bounded line.
func writeEventLine(out *bounded, ev v1.WorkerEvent) {
	out.printf("#%d %s", ev.Offset, ev.Type)
	if ev.Tool != "" {
		out.printf(" %s", ev.Tool)
	}
	text := ev.Content
	if text == "" {
		text = ev.Output
	}
	if text != "" {
		out.printf(": %s", clip(oneLine(text), maxEventText))
	}
}

func (l lead) workerDiff(in getArgs, out *bounded) error {
	diff, err := l.runs.Diff(in.Worker, in.Stat)
	if err != nil {
		return toolErr(err)
	}
	out.printf("diff of %s", in.Worker)
	if diff.Branch != "" {
		out.printf(" on %s", diff.Branch)
	}
	if diff.Truncated {
		out.write(" (truncated)")
	}
	if diff.Stat != "" {
		out.printf("\n%s", diff.Stat)
	} else {
		out.write("\nno changes")
	}
	if diff.Diff != "" {
		out.printf("\n%s", diff.Diff)
	}
	return nil
}

func (l lead) listWorkers(_ context.Context, out *bounded, args json.RawMessage) error {
	var in struct {
		Parent string `json:"parent"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return err
	}
	parent := l.parentOr(in.Parent)
	list, err := l.runs.List("")
	if err != nil {
		return toolErr(err)
	}
	count := 0
	for i := range list {
		if list[i].Parent == parent {
			count++
		}
	}
	if count == 0 {
		out.printf("no workers of parent %s", parent)
		return nil
	}
	if count == 1 {
		out.printf("1 worker of %s:", parent)
	} else {
		out.printf("%d workers of %s:", count, parent)
	}
	named := 0
	for i := range list {
		if list[i].Parent != parent || named >= maxListWorkers {
			continue
		}
		named++
		out.write("\n")
		writeWorkerLine(out, list[i])
	}
	if count > named {
		out.printf("\n... and %d more", count-named)
	}
	return nil
}

// writeWorkerLine is one worker in list_workers, terse enough for many to fit.
func writeWorkerLine(out *bounded, run v1.Run) {
	out.printf("%s: %s", run.ID, run.State)
	if run.Name != "" {
		out.printf(" (%s)", run.Name)
	}
	if run.Node != "" {
		out.printf(" on %s", run.Node)
	}
	if run.Question != "" {
		out.write(" [question pending]")
	} else if run.Report != "" {
		out.write(" [report ready]")
	}
}

func (l lead) stopWorker(_ context.Context, out *bounded, args json.RawMessage) error {
	var in struct {
		Worker string `json:"worker"`
		Keep   bool   `json:"keep"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Worker) == "" {
		return say("worker is required: the id spawn_worker returned")
	}
	run, _, err := l.runs.Watch(in.Worker)
	if err != nil {
		return toolErr(err)
	}
	if err := l.runs.Delete(in.Worker, in.Keep); err != nil {
		return toolErr(err)
	}
	volume := "volume destroyed"
	if in.Keep {
		volume = "volume kept"
	}
	out.printf("worker %s stopped; final state: %s; %s", in.Worker, run.State, volume)
	return nil
}
