package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
)

const (
	// defaultParent is the lead identity a workers command applies to when
	// --parent stays silent, the same default the MCP tools use.
	defaultParent = "lead"
	// parentUsage is the shared --parent flag's help.
	parentUsage = "lead identity"
	// ompigSlimAgent is the only agent phase 1 workers run.
	ompigSlimAgent = "ompig-slim"
	// ompigSlimPool is its warm pool.
	ompigSlimPool = "ompig-slim-pool"
	// watchBackoff is how long a wait pauses before connecting its watch
	// again, so a stream the server keeps ending cannot spin.
	watchBackoff = 500 * time.Millisecond
)

// workerOptions carries the connection flags every workers subcommand takes.
type workerOptions struct {
	api   string
	token string
}

func newWorkerFlags(name string, o options) (*flag.FlagSet, *workerOptions) {
	w := &workerOptions{api: o.api, token: o.token}
	fs := flag.NewFlagSet("nightshift workers "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&w.api, "api", w.api, "address of the Nightshift services server")
	fs.StringVar(&w.token, "token", w.token, "bearer token for -api")
	return fs, w
}

func runWorkers(o options, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: nightshift workers spawn|message|wait|get|list|stop|token")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "spawn":
		return workersSpawn(ctx, o, args[1:])
	case "message":
		return workersMessage(ctx, o, args[1:])
	case "wait":
		return workersWait(ctx, o, args[1:])
	case "get":
		return workersGet(ctx, o, args[1:])
	case "list":
		return workersList(ctx, o, args[1:])
	case "stop":
		return workersStop(ctx, o, args[1:])
	case "token":
		return workersToken(o, args[1:])
	default:
		return fmt.Errorf("unknown workers command %q", args[0])
	}
}

func workerClient(w *workerOptions) (*client.Client, error) {
	return connect(options{api: w.api, token: w.token})
}

// splitWorkerArgs separates flags from positional arguments so the documented
// WORKER-then-flags command lines parse, even though the standard flag parser
// stops at the first positional argument.
func splitWorkerArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("parse arguments: %w", err)
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
	return positional, nil
}

// printOut writes one command's answer to stdout, in one write.
func printOut(text string) error {
	if _, err := fmt.Fprint(os.Stdout, text); err != nil {
		return fmt.Errorf("print the answer: %w", err)
	}
	return nil
}

func workersSpawn(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("spawn", o)
	var repo, task, name, agent, model, branch string
	parent := defaultParent
	fs.StringVar(&repo, "repo", "", "repository clone URL (required)")
	fs.StringVar(&task, "task", "", "task for the worker (required)")
	fs.StringVar(&name, "name", "", "deterministic worker name")
	fs.StringVar(&agent, "agent", ompigSlimAgent, "worker agent")
	fs.StringVar(&model, "model", "", "provider/model")
	fs.StringVar(&branch, "branch", "", "branch to work on")
	fs.StringVar(&parent, "parent", parent, parentUsage)
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 0 {
		return errors.New("workers spawn accepts no arguments")
	}
	if repo == "" || task == "" {
		return errors.New("workers spawn requires --repo and --task")
	}
	if agent != ompigSlimAgent {
		return fmt.Errorf("workers support only %s in this phase, not %q", ompigSlimAgent, agent)
	}
	api, err := workerClient(w)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run, err := api.CreateRun(ctx, v1.RunRequest{
		Source: v1.RunSource{CloneURL: repo, Branch: branch},
		Prompt: task, Pool: ompigSlimPool, Model: model,
		Name: name, Parent: parent, Resident: true,
	})
	if err != nil {
		return fmt.Errorf("spawn the worker: %w", err)
	}
	return printOut("spawned " + run.ID + " " + run.State + "\n")
}

func workersMessage(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("message", o)
	var text, id string
	fs.StringVar(&text, "text", "", "message text (required)")
	fs.StringVar(&id, "id", "", "caller-owned idempotency id")
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 || strings.TrimSpace(text) == "" {
		return errors.New("usage: nightshift workers message WORKER --text TEXT [--id ID]")
	}
	api, err := workerClient(w)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	msg, err := api.MessageRun(ctx, positional[0], v1.RunMessageRequest{Text: text, ID: id})
	if err != nil {
		return fmt.Errorf("message the worker: %w", err)
	}
	return printOut("queued " + positional[0] + " seq " + strconv.FormatInt(msg.Seq, 10) + "\n")
}

func workersWait(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("wait", o)
	var all bool
	var timeout int
	parent := defaultParent
	fs.BoolVar(&all, "all", false, "wait for every worker instead of any one")
	fs.IntVar(&timeout, "timeout", 60, "seconds to wait, at most 300")
	fs.StringVar(&parent, "parent", parent, parentUsage)
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if timeout < 1 {
		return errors.New("--timeout must be at least 1 second")
	}
	if timeout > v1.MaxWorkerWaitSeconds {
		timeout = v1.MaxWorkerWaitSeconds
	}
	api, err := workerClient(w)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	ids := dedupeWorkerIDs(positional)
	listed, err := api.WorkerRuns(wctx, parent)
	if err != nil {
		return fmt.Errorf("list the workers: %w", err)
	}
	if len(ids) == 0 && len(listed) == 0 {
		return printOut("no workers of parent " + parent + " exist; nothing to wait for\n")
	}
	if err := checkWorkerNames(listed, ids); err != nil {
		return err
	}
	states, ready, err := watchWorkers(wctx, api, waitTarget{parent: parent, ids: ids, all: all})
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return printOut(waitOutcomeText(ready, matchWorkers(statesList(states), ids), ids))
}

// checkWorkerNames fails the wait at once for a worker nothing knows, so a
// mistyped name costs no waiting.
func checkWorkerNames(listed []v1.Run, ids []string) error {
	for _, id := range ids {
		if len(matchWorkers(listed, []string{id})) == 0 {
			return fmt.Errorf("unknown worker %q", id)
		}
	}
	return nil
}

func dedupeWorkerIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// errReady ends a watch from inside its handler: the workers have settled.
var errReady = errors.New("workers settled")

// waitTarget is which workers a wait follows: one parent's, all of them or
// any one, and the names the caller asked for.
type waitTarget struct {
	parent string
	ids    []string
	all    bool
}

// watchWorkers follows the worker watch until the named workers settle, ctx
// ends, or the stream fails for good. Every connection asks for a fresh
// snapshot (an empty after) rather than resuming: a snapshot event is never
// older than what the stream before it delivered, so merging by id loses
// nothing, and a dropped stream cannot quietly drop a deletion. It returns
// the newest states the watch reported, whatever way it ended.
func watchWorkers(ctx context.Context, api *client.Client, target waitTarget) (states map[string]v1.Run, ready bool, err error) {
	states = map[string]v1.Run{}
	for {
		err := watchOnce(ctx, api, target, states)
		switch {
		case errors.Is(err, errReady):
			return states, true, nil
		case err != nil && hardWatchError(err):
			return states, false, fmt.Errorf("watch workers: %w", err)
		}
		if ctx.Err() != nil {
			return states, false, fmt.Errorf("wait ended: %w", ctx.Err())
		}
		select {
		case <-ctx.Done():
		case <-time.After(watchBackoff):
		}
	}
}

// watchOnce reads one watch stream into states until the workers settle, the
// stream ends, or it fails.
func watchOnce(ctx context.Context, api *client.Client, target waitTarget, states map[string]v1.Run) error {
	err := api.WatchRuns(ctx, target.parent, "", func(run v1.Run) error {
		states[run.ID] = run
		if workersReady(matchWorkers(statesList(states), target.ids), target.ids, target.all) {
			return errReady
		}
		return nil
	})
	if errors.Is(err, errReady) {
		return errReady
	}
	if err != nil {
		return fmt.Errorf("stream the workers: %w", err)
	}
	return nil
}

// hardWatchError is whether a watch failure cannot heal inside the wait: a
// client error the server answered. Network drops and 5xx answers are worth
// one more connection.
func hardWatchError(err error) bool {
	var apiErr *client.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Status >= http.StatusBadRequest && apiErr.Status < http.StatusInternalServerError
}

// statesList flattens the watch's states for matching.
func statesList(states map[string]v1.Run) []v1.Run {
	out := make([]v1.Run, 0, len(states))
	for id := range states {
		out = append(out, states[id])
	}
	return out
}

// matchWorkers keeps the runs the caller named, by id or by name. No names
// keeps them all.
func matchWorkers(runs []v1.Run, ids []string) []v1.Run {
	if len(ids) == 0 {
		return runs
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := make([]v1.Run, 0, len(ids))
	for i := range runs {
		if want[runs[i].ID] || want[runs[i].Name] {
			out = append(out, runs[i])
		}
	}
	return out
}

// workerSettled is whether a worker's turn has ended: what wait is for. A
// deleted worker is past settling, and the wait says so rather than hanging
// or silently passing it for a settled one.
func workerSettled(run v1.Run) bool {
	if run.Deleted {
		return true
	}
	switch run.State {
	case v1.RunWaiting, v1.RunMoving, v1.RunDone, v1.RunFailed:
		return true
	default:
		return false
	}
}

// workersReady is whether the wait is over: any one settled worker, or with
// --all every worker, and every worker the caller named accounted for.
func workersReady(runs []v1.Run, ids []string, all bool) bool {
	if len(runs) == 0 {
		return false
	}
	if !all {
		for i := range runs {
			if workerSettled(runs[i]) {
				return true
			}
		}
		return false
	}
	if len(ids) > 0 && len(runs) < len(ids) {
		return false
	}
	for i := range runs {
		if !workerSettled(runs[i]) {
			return false
		}
	}
	return true
}

// waitOutcomeText is the wait's answer: the verdict first, then every
// worker's line.
func waitOutcomeText(ready bool, runs []v1.Run, ids []string) string {
	verdict := "timeout\n"
	if ready {
		verdict = "ready\n"
	}
	return verdict + workerStatesText(runs, ids)
}

// workerStateLine is one worker in a list or wait report: its state first,
// then what it has to say. A deleted worker is only that; its last state died
// with it.
func workerStateLine(run v1.Run) string {
	if run.Deleted {
		return run.ID + " deleted"
	}
	line := run.ID + " " + run.State
	if run.Question != "" {
		line += " question=" + strconv.Quote(run.Question)
	}
	if run.Report != "" {
		line += " report=" + strconv.Quote(run.Report)
	}
	return line
}

// workerStatesText is the workers of one answer, sorted by id, with a line
// for every name the caller asked for that nothing reported.
func workerStatesText(runs []v1.Run, ids []string) string {
	sort.Slice(runs, func(i, j int) bool { return runs[i].ID < runs[j].ID })
	var b strings.Builder
	seen := make(map[string]bool, len(runs))
	for i := range runs {
		seen[runs[i].ID] = true
		if runs[i].Name != "" {
			seen[runs[i].Name] = true
		}
		b.WriteString(workerStateLine(runs[i]))
		b.WriteByte('\n')
	}
	for _, id := range ids {
		if !seen[id] {
			b.WriteString(id + " unknown\n")
		}
	}
	return b.String()
}

func workersGet(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("get", o)
	var view workerViewOptions
	fs.StringVar(&view.view, "view", "summary", "summary, transcript, or diff")
	fs.Int64Var(&view.after, "after", 0, "transcript byte offset")
	fs.IntVar(&view.limit, "limit", v1.MaxTranscriptEvents, "transcript events, at most 100")
	fs.BoolVar(&view.stat, "stat", false, "print only diff stats")
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("usage: nightshift workers get WORKER [--view summary|transcript|diff]")
	}
	api, err := workerClient(w)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	text, err := workerView(ctx, api, positional[0], view)
	if err != nil {
		return err
	}
	return printOut(text)
}

// workerViewOptions is which view of a worker get prints, and its paging.
type workerViewOptions struct {
	view  string
	after int64
	limit int
	stat  bool
}

func workerView(ctx context.Context, api *client.Client, id string, vo workerViewOptions) (string, error) {
	switch vo.view {
	case "summary":
		return workerSummaryView(ctx, api, id)
	case "transcript":
		return workerTranscriptView(ctx, api, id, vo.after, vo.limit)
	case "diff":
		return workerDiffView(ctx, api, id, vo.stat)
	}
	return "", fmt.Errorf("unknown view %q", vo.view)
}

func workerSummaryView(ctx context.Context, api *client.Client, id string) (string, error) {
	run, err := api.GetRun(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the worker: %w", err)
	}
	return workerStateLine(run) + "\n", nil
}

func workerTranscriptView(ctx context.Context, api *client.Client, id string, after int64, limit int) (string, error) {
	page, err := api.RunTranscript(ctx, id, after, limit)
	if err != nil {
		return "", fmt.Errorf("read the transcript: %w", err)
	}
	var b strings.Builder
	for i := range page.Events {
		ev := &page.Events[i]
		b.WriteString(ev.Type)
		if ev.Tool != "" {
			b.WriteByte(' ')
			b.WriteString(ev.Tool)
		}
		if text := ev.Content + ev.Output; text != "" {
			b.WriteByte(' ')
			b.WriteString(text)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "next %d truncated %t\n", page.Next, page.Truncated)
	return b.String(), nil
}

func workerDiffView(ctx context.Context, api *client.Client, id string, stat bool) (string, error) {
	diff, err := api.RunDiff(ctx, id, stat)
	if err != nil {
		return "", fmt.Errorf("read the diff: %w", err)
	}
	out := diff.Stat
	if !stat {
		out += diff.Diff
	}
	if diff.Truncated {
		out += "truncated\n"
	}
	return out, nil
}

func workersList(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("list", o)
	parent := defaultParent
	fs.StringVar(&parent, "parent", parent, parentUsage)
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 0 {
		return errors.New("workers list accepts no arguments")
	}
	api, err := workerClient(w)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	runs, err := api.WorkerRuns(ctx, parent)
	if err != nil {
		return fmt.Errorf("list the workers: %w", err)
	}
	return printOut(workerStatesText(runs, nil))
}

func workersStop(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("stop", o)
	var keep bool
	fs.BoolVar(&keep, "keep", false, "keep the worker volume")
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("usage: nightshift workers stop WORKER [--keep]")
	}
	api, err := workerClient(w)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id := positional[0]
	run, err := api.GetRun(ctx, id)
	if err != nil {
		return fmt.Errorf("read the worker: %w", err)
	}
	if err := api.StopRun(ctx, id, keep); err != nil {
		return fmt.Errorf("stop the worker: %w", err)
	}
	return printOut("stopped " + id + " final " + run.State + "\n")
}

// workersToken mints the scoped token a lead carries, locally: the token is
// derived from the full API token, so no server round-trip can leak it.
func workersToken(o options, args []string) error {
	fs, w := newWorkerFlags("token", o)
	parent := defaultParent
	fs.StringVar(&parent, "parent", parent, parentUsage)
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 0 || strings.TrimSpace(parent) == "" {
		return errors.New("usage: nightshift workers token --parent PARENT")
	}
	if w.token == "" {
		return errors.New("workers token needs the full API token in --token or NIGHTSHIFT_TOKEN")
	}
	token, err := v1.WorkerToken(parent, w.token)
	if err != nil {
		return fmt.Errorf("mint the workers token: %w", err)
	}
	return printOut(token + "\n")
}
