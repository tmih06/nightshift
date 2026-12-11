package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
)

// defaultShellPool is the pool `nightshift shell` claims from when --pool
// stays silent: the base image, a shell and no agent.
const defaultShellPool = "base-pool"

// newShellFlags is newWorkerFlags for the shell commands: the shared
// --api/--token pair, seeded from the environment options.
func newShellFlags(name string, o options) (*flag.FlagSet, *workerOptions) {
	w := &workerOptions{api: o.api, token: o.token}
	fs := flag.NewFlagSet("nightshift "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&w.api, "api", w.api, "address of the Nightshift services server")
	fs.StringVar(&w.token, "token", w.token, "bearer token for -api")
	return fs, w
}

// shellClient connects a shell command's client.
func shellClient(ctx context.Context, w *workerOptions) (*client.Client, func(), error) {
	return connect(ctx, options{api: w.api, token: w.token})
}

// sayf writes one progress line to stdout, before the terminal takes it over.
func sayf(format string, args ...any) error {
	if _, err := fmt.Fprintf(os.Stdout, format, args...); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// isTerminal is whether f is an interactive terminal. /dev/null is a
// character device but not a terminal, and reaction to it matters: every
// non-interactive run (a pipe, a redirect, go test) lands there.
func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if target, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd())); err == nil && target == "/dev/null" {
		return false
	}
	return true
}

// claimedPods is the fleet's claimed sandboxes, by name: what ls shows
// and what the picker picks from.
func claimedPods(fleet *v1.Fleet) []v1.Pod {
	var claimed []v1.Pod
	for i := range fleet.Pods {
		if fleet.Pods[i].Role == v1.RoleClaimed {
			claimed = append(claimed, fleet.Pods[i])
		}
	}
	slices.SortFunc(claimed, func(a, b v1.Pod) int { return strings.Compare(a.Name, b.Name) })
	return claimed
}

// shellColor is whether plain command output may carry styling: a real
// terminal, and NO_COLOR unset. Piped output stays plain text, byte for
// byte, so scripts can still read it.
func shellColor() bool {
	if _, no := os.LookupEnv("NO_COLOR"); no {
		return false
	}
	return isTerminal(os.Stdout)
}

func bold(s string) string {
	if !shellColor() {
		return s
	}
	return "\x1b[1m" + s + "\x1b[0m"
}

func dim(s string) string {
	if !shellColor() {
		return s
	}
	return "\x1b[2m" + s + "\x1b[0m"
}

// runShell is `nightshift shell`: claim a sandbox (or check a repository out
// on its own volume) and attach its Herdr terminal over the terminal API,
// tab bar and all. Detaching (ctrl+b q) or the shell ending leaves the sandbox
// and every window in it running — --destroy-on-exit ends the sandbox
// instead, and --attach joins one that already exists. The Codespace-shaped
// command: no dashboard, no kubeconfig, just the API.
func runShell(o options, args []string) error {
	fs, w := newShellFlags("shell", o)
	var so shellArgs
	fs.StringVar(&so.pool, "pool", defaultShellPool, "warm pool to claim from")
	fs.StringVar(&so.branch, "branch", "", "branch to check out (repository only)")
	fs.StringVar(&so.attach, "attach", "", "attach to this sandbox instead of claiming one")
	fs.BoolVar(&so.keep, "keep", false, "leave the sandbox running when the shell exits (the default)")
	fs.BoolVar(&so.destroyOnExit, "destroy-on-exit", false, "destroy the sandbox when the shell session ends")
	fs.BoolVar(&so.destroyVolume, "destroy-volume", false, "delete the repository volume when the shell exits")
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		if helpRequested(err) {
			return printSBXNewHelp()
		}
		return err
	}
	if err := so.parseRepo(positional); err != nil {
		return err
	}
	if !isTerminal(os.Stdin) {
		return errors.New("nightshift shell needs an interactive terminal")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	api, stopForward, err := shellClient(ctx, w)
	if err != nil {
		return err
	}
	defer stopForward()

	sandbox, cleanup, err := so.setup(ctx, api)
	if err != nil {
		return err
	}
	return attachAndFinish(ctx, api, sandbox, cleanup)
}

// attachAndFinish attaches sandbox's terminal, runs the session, and ends
// the sandbox afterwards when cleanup says to.
func attachAndFinish(ctx context.Context, api *client.Client, sandbox string, cleanup func(context.Context) error) error {
	term, err := shellTerminal(ctx, api, sandbox)
	if err != nil {
		return err
	}
	outcome := runShellTerminal(api, sandbox, term)
	return finishShell(ctx, sandbox, cleanup, outcome)
}

// runSBX is `nightshift sbx`: the sandbox commands (new, ls, ssh, stop)
// as one namespace, Codespace-style. Built as `nsh`, it reads `nsh sbx …`.
func runSBX(o options, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		return printSBXHelp()
	}
	switch args[0] {
	case "new":
		return runShell(o, args[1:])
	case "ls":
		return runShellList(o, args[1:])
	case cmdSSH, "attach":
		return runShellAttach(o, args[1:])
	case cmdStop:
		return runShellStop(o, args[1:])
	default:
		return fmt.Errorf("unknown sbx command %q\nRun 'nsh sbx --help' for the list of commands", args[0])
	}
}

// helpRequested is whether err is the flag package asking for help
// (-h/--help): the command prints its help screen instead of an error.
func helpRequested(err error) bool { return errors.Is(err, flag.ErrHelp) }

// runShellAttach is `nightshift sbx ssh SANDBOX` (alias attach): join a
// sandbox that already exists (a kept claim, a checkout's) and leave it
// standing when the shell exits. `nightshift sbx ls` names them.
func runShellAttach(o options, args []string) error {
	fs, w := newShellFlags("sbx ssh", o)
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		if helpRequested(err) {
			return printOut(sbxAttachHelpText())
		}
		return err
	}
	if len(positional) > 1 {
		return errors.New("usage: nightshift sbx ssh [SANDBOX]")
	}
	if len(positional) == 0 {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return attachPicked(ctx, w)
	}
	if !isTerminal(os.Stdin) {
		return errors.New("nightshift sbx ssh needs an interactive terminal")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	api, cleanup, err := shellClient(ctx, w)
	if err != nil {
		return err
	}
	defer cleanup()
	return attachAndFinish(ctx, api, positional[0], nil)
}

// attachPicked is `sbx ssh` with no name: pick a sandbox from the
// list with the arrow keys, then attach to it.
func attachPicked(ctx context.Context, w *workerOptions) error {
	api, cleanup, err := shellClient(ctx, w)
	if err != nil {
		return err
	}
	defer cleanup()
	pod, cancelled, err := pickSandbox(ctx, api, "SSH to which sandbox?")
	if err != nil {
		return err
	}
	if pod == nil {
		return printOut("no claimed sandboxes\n")
	}
	if cancelled {
		return printOut("cancelled\n")
	}
	return attachAndFinish(ctx, api, pod.Name, nil)
}

// shellArgs is what `nightshift shell` was asked for.
type shellArgs struct {
	pool, branch, attach, repo string
	keep, destroyOnExit        bool
	destroyVolume              bool
}

// destroysOnExit is whether the session ending ends the sandbox. Detaching
// and shells ending preserve it and everything running in it by default;
// --destroy-on-exit opts back into ending it, and --keep (kept for
// compatibility) wins over that.
func (so *shellArgs) destroysOnExit() bool { return so.destroyOnExit && !so.keep }

// parseRepo validates the positional arguments and reads the repository, if
// any, out of them.
func (so *shellArgs) parseRepo(positional []string) error {
	if len(positional) > 1 {
		return errors.New("usage: nightshift sbx new [--pool POOL] [--keep] [OWNER/REPO]")
	}
	if so.attach != "" && len(positional) > 0 {
		return errors.New("sbx new --attach takes no repository (use sbx ssh SANDBOX)")
	}
	if so.destroyVolume && len(positional) == 0 {
		return errors.New("--destroy-volume only applies to a repository checkout")
	}
	if len(positional) == 0 {
		return nil
	}
	owner, name, ok := strings.Cut(positional[0], "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("repository %q is not owner/name", positional[0])
	}
	so.repo = positional[0]
	return nil
}

// setup puts the sandbox the shell attaches to in place and returns how to
// end it afterwards (nil when it stays: --keep, or an attached sandbox).
func (so *shellArgs) setup(ctx context.Context, api *client.Client) (sandbox string, cleanup func(context.Context) error, err error) {
	switch {
	case so.attach != "":
		return so.attach, nil, nil
	case so.repo != "":
		return so.setupCheckout(ctx, api)
	default:
		return so.setupClaim(ctx, api)
	}
}

func (so *shellArgs) setupCheckout(ctx context.Context, api *client.Client) (sandbox string, cleanup func(context.Context) error, err error) {
	sandbox, err = checkoutShellSandbox(ctx, api, so.repo, so.branch, so.pool)
	if err != nil {
		return "", nil, err
	}
	if !so.destroysOnExit() {
		return sandbox, nil, nil
	}
	cleanup = func(ctx context.Context) error { return api.DeleteSandbox(ctx, sandbox, so.destroyVolume) }
	return sandbox, cleanup, nil
}

func (so *shellArgs) setupClaim(ctx context.Context, api *client.Client) (sandbox string, cleanup func(context.Context) error, err error) {
	var claimName string
	sandbox, claimName, err = claimShellSandbox(ctx, api, so.pool)
	if err != nil {
		return "", nil, err
	}
	if !so.destroysOnExit() {
		return sandbox, nil, nil
	}
	cleanup = func(ctx context.Context) error { return api.DeleteClaim(ctx, claimName) }
	return sandbox, cleanup, nil
}

// finishShell ends the sandbox a shell session created, when cleanup is
// set, and joins its error with the session's. Cleanup runs on a context
// the session's cancellation cannot reach: the user may have interrupted
// the session, and the sandbox still has to go. Without cleanup the
// sandbox and every window in it keep running — detaching (or the shell
// ending) only ends this session, and says how to rejoin or stop it.
func finishShell(ctx context.Context, sandbox string, cleanup func(context.Context) error, outcome shellOutcome) error {
	// Detaching always preserves: it is the user saying "leave it running",
	// even under --destroy-on-exit.
	if outcome.detached && outcome.err == nil {
		return sayf("detached from %s — it keeps running.\n  SSH back: nsh sbx ssh %s\n  Stop:     nsh sbx stop %s\n",
			bold(sandbox), bold(sandbox), bold(sandbox))
	}
	if cleanup != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := cleanup(ctx); err != nil {
			return errors.Join(outcome.err, fmt.Errorf("end the sandbox: %w", err))
		}
		if outcome.err != nil {
			return outcome.err
		}
		return sayf("✓ destroyed %s\n", bold(sandbox))
	}
	if outcome.err != nil {
		return outcome.err
	}
	if outcome.ended {
		return sayf("shell ended; %s keeps running.\n  SSH back: nsh sbx ssh %s\n  Stop:     nsh sbx stop %s\n",
			bold(sandbox), bold(sandbox), bold(sandbox))
	}
	return nil
}

// claimShellSandbox claims a sandbox from pool and waits for one to adopt.
// It returns the sandbox pod and the claim that keeps it.
func claimShellSandbox(ctx context.Context, api *client.Client, pool string) (sandbox, claim string, err error) {
	made, apiErr := api.Claim(ctx, pool)
	if apiErr != nil {
		return "", "", fmt.Errorf("claim a sandbox from %s: %w", pool, apiErr)
	}
	if err := sayf("claiming a sandbox from %s…\n", bold(pool)); err != nil {
		return "", "", err
	}
	for {
		got, err := api.WaitClaim(ctx, made.Name, 10*time.Second)
		if err != nil {
			if ctx.Err() != nil {
				return "", "", fmt.Errorf("claim a sandbox: %w", ctx.Err())
			}
			return "", "", fmt.Errorf("wait for the claim: %w", err)
		}
		if got.Bound() {
			if err := sayf("✓ claimed %s\n", bold(got.Sandbox)); err != nil {
				return "", "", err
			}
			return got.Sandbox, made.Name, nil
		}
	}
}

// checkoutShellSandbox checks repo out in a sandbox from pool, printing the
// pipeline's step as it moves, and waits for the sandbox to stand.
func checkoutShellSandbox(ctx context.Context, api *client.Client, repo, branch, pool string) (string, error) {
	co, err := api.Checkout(ctx, v1.CheckoutRequest{
		Target: v1.Target{Kind: v1.TargetBranch, Repo: repo, Branch: branch},
		Pool:   pool,
	})
	if err != nil {
		return "", fmt.Errorf("check out %s: %w", repo, err)
	}
	last := ""
	for {
		if sandbox, err, finished := checkoutFinished(co, repo); finished {
			return sandbox, err
		}
		if err := printCheckoutProgress(co, &last); err != nil {
			return "", err
		}
		co, err = pollCheckout(ctx, api, co)
		if err != nil {
			return "", fmt.Errorf("check out %s: %w", repo, err)
		}
	}
}

// checkoutFinished reports a finished checkout: its sandbox, or why it
// failed. The third result is false while it still runs.
func checkoutFinished(co v1.Checkout, repo string) (string, error, bool) {
	switch co.State {
	case v1.CheckoutDone:
		if co.Sandbox == "" {
			return "", fmt.Errorf("checkout of %s finished without a sandbox", repo), true
		}
		return co.Sandbox, nil, true
	case v1.CheckoutFailed:
		detail := ""
		if co.Last != nil {
			detail = co.Last.Error
			if detail == "" {
				detail = co.Last.Detail
			}
		}
		return "", fmt.Errorf("checkout of %s failed: %s", repo, detail), true
	}
	return "", nil, false
}

// printCheckoutProgress prints the checkout's latest step when it changed.
func printCheckoutProgress(co v1.Checkout, last *string) error {
	text := checkoutProgressText(co)
	if text == "" || text == *last {
		return nil
	}
	styled := text
	if i := strings.Index(text, ": "); i >= 0 {
		styled = dim(text[:i]) + text[i:]
	}
	if err := sayf("%s\n", styled); err != nil {
		return err
	}
	*last = text
	return nil
}

// pollCheckout waits a beat, then reads where the checkout stands. A
// transient failure keeps the last known state; a missing checkout or a
// refused token is final.
func pollCheckout(ctx context.Context, api *client.Client, co v1.Checkout) (v1.Checkout, error) {
	select {
	case <-ctx.Done():
		return co, fmt.Errorf("wait: %w", ctx.Err())
	case <-time.After(700 * time.Millisecond):
	}
	got, err := api.GetCheckout(ctx, co.ID)
	if err == nil {
		return got, nil
	}
	if client.IsNotFound(err) || client.IsUnauthorized(err) {
		return co, fmt.Errorf("read the checkout: %w", err)
	}
	if ctx.Err() != nil {
		return co, fmt.Errorf("wait: %w", ctx.Err())
	}
	return co, nil
}

// checkoutProgressText is one checkout progress line: its step, and what the
// step is doing.
func checkoutProgressText(co v1.Checkout) string {
	if co.Last == nil {
		return ""
	}
	text := co.Last.Step
	if co.Last.Detail != "" {
		text += ": " + co.Last.Detail
	}
	return text
}

// shellTerminal is the address of sandbox's first terminal, opening one
// (which starts its session and its bash) when it has none yet.
func shellTerminal(ctx context.Context, api *client.Client, sandbox string) (string, error) {
	terms, err := api.Terminals(ctx, sandbox)
	if err != nil {
		return "", fmt.Errorf("list the terminals of %s: %w", sandbox, err)
	}
	if len(terms) > 0 {
		return terms[0].Address, nil
	}
	term, err := api.OpenTerminal(ctx, sandbox, v1.TerminalRequest{})
	if err != nil {
		return "", fmt.Errorf("open a terminal in %s: %w", sandbox, err)
	}
	return term.Address, nil
}

func runShellList(o options, args []string) error {
	fs, w := newShellFlags("ls", o)
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		if helpRequested(err) {
			return printOut(sbxListHelpText())
		}
		return err
	}
	if len(positional) != 0 {
		return errors.New("usage: nightshift sbx ls")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	api, cleanup, err := shellClient(ctx, w)
	if err != nil {
		return err
	}
	defer cleanup()
	fleet, err := api.Fleet(ctx)
	if err != nil {
		return fmt.Errorf("list the sandboxes: %w", err)
	}
	claimed := claimedPods(&fleet)
	if len(claimed) == 0 {
		return printOut("no claimed sandboxes\n")
	}
	return printOut(sandboxLines(claimed))
}

// sandboxLines is the claimed sandboxes as an aligned table with a
// header: name first (what attach and stop take), then template and
// phase dimmed, then what a volume keeps.
func sandboxLines(pods []v1.Pod) string {
	nameW, tmplW, phaseW := 0, 0, 0
	for i := range pods {
		nameW = max(nameW, ansi.StringWidth(pods[i].Name))
		tmplW = max(tmplW, ansi.StringWidth(pods[i].Template))
		phaseW = max(phaseW, ansi.StringWidth(pods[i].Phase))
	}
	var out strings.Builder
	header := []string{
		dim(padRight("NAME", nameW)),
		dim(padRight("TEMPLATE", tmplW)),
		dim(padRight("PHASE", phaseW)),
		dim("TARGET"),
	}
	out.WriteString(strings.Join(header, "  ") + "\n")
	for i := range pods {
		out.WriteString(sandboxLine(&pods[i], nameW, tmplW, phaseW))
		out.WriteByte('\n')
	}
	return out.String()
}

func sandboxLine(p *v1.Pod, nameW, tmplW, phaseW int) string {
	fields := []string{bold(padRight(p.Name, nameW))}
	if p.Template != "" {
		fields = append(fields, dim(padRight(p.Template, tmplW)))
	}
	if p.Phase != "" {
		fields = append(fields, dim(padRight(p.Phase, phaseW)))
	}
	if p.Target != nil {
		fields = append(fields, targetText(p.Target))
	}
	return strings.Join(fields, "  ")
}

// padRight pads s with spaces to the given display width.
func padRight(s string, w int) string {
	if d := w - ansi.StringWidth(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}

// targetText is a volume's target as people write it: owner/name#7 for a
// pull request or issue, owner/name@branch for a branch.
func targetText(t *v1.Target) string {
	switch t.Kind {
	case v1.TargetBranch:
		if t.Branch == "" {
			return t.Repo
		}
		return t.Repo + "@" + t.Branch
	default:
		if t.Number == 0 {
			return t.Repo
		}
		return fmt.Sprintf("%s#%d", t.Repo, t.Number)
	}
}

func runShellStop(o options, args []string) error {
	fs, w := newShellFlags("stop", o)
	var destroyVolume bool
	fs.BoolVar(&destroyVolume, "destroy-volume", false, "delete the sandbox's volume too")
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		if helpRequested(err) {
			return printOut(sbxStopHelpText())
		}
		return err
	}
	if len(positional) > 1 {
		return errors.New("usage: nightshift sbx stop [SANDBOX] [--destroy-volume]")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	api, cleanup, err := shellClient(ctx, w)
	if err != nil {
		return err
	}
	defer cleanup()
	if len(positional) == 0 {
		return stopPicked(ctx, api, destroyVolume)
	}
	fleet, err := api.Fleet(ctx)
	if err != nil {
		return fmt.Errorf("list the sandboxes: %w", err)
	}
	name := positional[0]
	pod := findSandboxPod(&fleet, name)
	if pod == nil {
		return fmt.Errorf("unknown sandbox %q (try: nightshift sbx ls)", name)
	}
	return stopAndSay(ctx, api, pod, destroyVolume)
}

// stopPicked is `sbx stop` with no name: pick a sandbox from the list
// with the arrow keys, ask about its volume when it has one, then stop it.
func stopPicked(ctx context.Context, api *client.Client, destroyVolume bool) error {
	pod, cancelled, err := pickSandbox(ctx, api, "Stop which sandbox?")
	if err != nil {
		return err
	}
	if pod == nil {
		return printOut("no claimed sandboxes\n")
	}
	if cancelled {
		return printOut("cancelled\n")
	}
	if pod.Volume != "" && !destroyVolume {
		yes, cancelled, err := pickConfirm(fmt.Sprintf("Delete volume %s (its clone and unpushed work)?", pod.Volume))
		if err != nil {
			return err
		}
		if cancelled {
			return printOut("cancelled\n")
		}
		destroyVolume = yes
	}
	return stopAndSay(ctx, api, pod, destroyVolume)
}

func stopAndSay(ctx context.Context, api *client.Client, pod *v1.Pod, destroyVolume bool) error {
	if err := stopSandboxPod(ctx, api, pod, destroyVolume); err != nil {
		return err
	}
	return printOut("✓ stopped " + bold(pod.Name) + "\n")
}

// findSandboxPod is the fleet pod named name — by its pod name, or by the
// claim that keeps it.
func findSandboxPod(fleet *v1.Fleet, name string) *v1.Pod {
	for i := range fleet.Pods {
		p := &fleet.Pods[i]
		if p.Name == name || (p.Owner.Kind == "SandboxClaim" && p.Owner.Name == name) {
			return p
		}
	}
	return nil
}

// stopSandboxPod ends one claimed sandbox: its claim when a claim keeps it,
// the sandbox itself (and its volume when asked) for a checkout's.
func stopSandboxPod(ctx context.Context, api *client.Client, pod *v1.Pod, destroyVolume bool) error {
	switch {
	case pod.Owner.Kind == "SandboxClaim":
		if err := api.DeleteClaim(ctx, pod.Owner.Name); err != nil {
			return fmt.Errorf("stop %s: %w", pod.Name, err)
		}
	case pod.Volume != "":
		if err := api.DeleteSandbox(ctx, pod.Name, destroyVolume); err != nil {
			return fmt.Errorf("stop %s: %w", pod.Name, err)
		}
	default:
		return fmt.Errorf("%s is not a claimed sandbox (role %s); nothing to stop", pod.Name, pod.Role)
	}
	return nil
}

// --- the attached terminal ---

// shellAPI is the terminal surface the attached shell needs.
type shellAPI interface {
	Screen(ctx context.Context, r client.ScreenRequest) (v1.Screen, error)
	Input(ctx context.Context, sandbox, address string, keys []v1.Key) error
	Terminals(ctx context.Context, sandbox string) ([]v1.Terminal, error)
	OpenTerminal(ctx context.Context, sandbox string, req v1.TerminalRequest) (v1.Terminal, error)
	CloseTerminal(ctx context.Context, sandbox, address string) error
}

type shellScreenMsg struct {
	screen v1.Screen
	err    error
	addr   string // the window the fetch was issued for
	gen    uint64 // the model's generation when it was issued
}

type shellInputMsg struct{ err error }

type shellTermsMsg struct {
	terms []v1.Terminal
	err   error
}

type shellOpenMsg struct {
	term v1.Terminal
	err  error
}

type shellCloseMsg struct {
	addr string
	err  error
}

type shellPrefetchMsg struct {
	addr   string
	screen v1.Screen
	err    error
}

// shellRetryMsg asks for a fresh screen fetch after a transient error.
type shellRetryMsg struct{}

// shellModel is the attached terminal: a Herdr window tab bar over the
// active window's screen, forwarding every key to it in order. Windows are
// the sandbox's Herdr terminals: they keep running when this session
// detaches, and alt+d leaves them all standing.
type shellModel struct {
	api     shellAPI
	sandbox string
	addr    string
	tabs    []v1.Terminal

	cols, rows int
	lines      []string
	cache      map[string][]string // last screen per window, for instant switches
	cursorX    int
	cursorY    int
	cursorHide bool
	resize     bool
	needPaint  bool // until a changed screen lands, keep asking with Resize
	fetching   bool
	gen        uint64 // bumped on every switch: stale fetches are ignored
	cancel     context.CancelFunc
	termsAt    time.Time
	forceTerms bool

	pending []pendingKey
	sending bool

	prefix   bool // ctrl+b pressed: the next key is ours, not the shell's
	zoomed   bool // the tab bar is hidden, the screen has every row
	detached bool // the detach chord: leave every window running
	ended    bool // the last window's shell exited
	err      error
}

// shellOutcome is how an attached session ended: detached (alt+d, every
// window left running), ended (the last window's shell exited), or failed.
type shellOutcome struct {
	detached bool
	ended    bool
	err      error
}

func runShellTerminal(api *client.Client, sandbox, addr string) shellOutcome {
	m := &shellModel{api: api, sandbox: sandbox, addr: addr, cache: map[string][]string{}, cursorHide: true}
	if _, err := tea.NewProgram(m).Run(); err != nil {
		return shellOutcome{detached: m.detached, ended: m.ended, err: fmt.Errorf("shell: %w", err)}
	}
	return shellOutcome{detached: m.detached, ended: m.ended, err: m.err}
}

func (m *shellModel) Init() tea.Cmd {
	cmd := tea.Batch(m.fetchCmd(), m.termsCmdThrottled())
	return cmd
}

func (m *shellModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.cols, m.rows = msg.Width, msg.Height
		m.resize = true
		cmd := m.fetchCmd()
		return m, cmd
	case shellScreenMsg:
		return m.updateScreen(msg)
	case shellGoneMsg:
		if msg.gone {
			return m.updateGone(msg)
		}
		// The terminal stands: the error was transient (a viewer attach
		// racing a switch takes seconds). Retry the fetch instead of
		// ending the session over it, like the dashboard's refresh loop.
		return m, tea.Tick(500*time.Millisecond, func(time.Time) tea.Msg { return shellRetryMsg{} })
	case shellRetryMsg:
		m.fetching = false
		cmd := tea.Batch(m.fetchCmd(), m.termsCmdThrottled())
		return m, cmd
	case shellTermsMsg, shellOpenMsg, shellCloseMsg, shellPrefetchMsg:
		return m.updateWindowMsg(msg)
	case tea.MouseClickMsg:
		return m.updateMouse(msg)
	case shellInputMsg:
		return m.updateInput(msg)
	case tea.KeyPressMsg, tea.PasteMsg:
		return m.updateKeys(msg)
	}
	return m, nil
}

// updateKeys is one key press or paste: the shell's own chords first,
// everything else on its way to the active window.
func (m *shellModel) updateKeys(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if next, cmd, handled := m.prefixKey(msg); handled {
			return next, cmd
		}
		key, ok := shellKeyFromTea(msg)
		if !ok {
			return m, nil
		}
		return m.enqueue(key)
	case tea.PasteMsg:
		if msg.Content == "" {
			return m, nil
		}
		return m.enqueue(v1.Key{Text: msg.Content})
	}
	return m, nil
}

// updateWindowMsg is a message about the window list: terminals polled,
// a window opened or closed, a sibling screen prefetched.
func (m *shellModel) updateWindowMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case shellTermsMsg:
		return m.updateTerms(msg)
	case shellOpenMsg:
		return m.updateOpen(msg)
	case shellCloseMsg:
		return m.updateClose(msg)
	case shellPrefetchMsg:
		if msg.err == nil && msg.screen.Changed {
			if m.cache == nil {
				m.cache = map[string][]string{}
			}
			m.cache[msg.addr] = msg.screen.Lines
		}
		return m, nil
	}
	return m, nil
}

func (m *shellModel) updateScreen(msg shellScreenMsg) (tea.Model, tea.Cmd) {
	if msg.gen != m.gen || msg.addr != m.addr {
		// A fetch from before a switch: its window is not the one on
		// screen, and a fetch for this one is already in flight.
		return m, nil
	}
	m.fetching = false
	if msg.err != nil {
		cmd := m.fail(msg.err)
		return m, cmd
	}
	m.cursorX, m.cursorY, m.cursorHide = msg.screen.CursorX, msg.screen.CursorY, msg.screen.CursorHidden
	if msg.screen.Changed {
		m.lines = msg.screen.Lines
		if m.cache == nil {
			m.cache = map[string][]string{}
		}
		m.cache[msg.addr] = msg.screen.Lines
		m.needPaint = false
	}
	cmd := tea.Batch(m.fetchCmd(), m.termsCmdThrottled(), m.prefetchCmds())
	return m, cmd
}

// updateGone is fail's verdict landing: the active window is gone. When
// others survive, move to one (a close we asked for races the screen
// error it causes); when none do, the session ended.
func (m *shellModel) updateGone(msg shellGoneMsg) (tea.Model, tea.Cmd) {
	if len(msg.terms) == 0 {
		m.ended = true
		return m, tea.Quit
	}
	m.tabs = msg.terms
	for i := range msg.terms {
		if msg.terms[i].Address == m.addr {
			// Already moved (a close or a poll beat the verdict to it).
			return m, nil
		}
	}
	return m.selectAddr(msg.terms[0].Address)
}

func (m *shellModel) updateTerms(msg shellTermsMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m, nil
	}
	m.tabs = msg.terms
	for i := range msg.terms {
		if msg.terms[i].Address == m.addr {
			cmd := m.prefetchCmds()
			return m, cmd
		}
	}
	if len(msg.terms) == 0 {
		// No window stands: the session ended with its last shell.
		m.ended = true
		return m, tea.Quit
	}
	// Our window is gone but others stand: move to the first of them.
	return m.selectAddr(msg.terms[0].Address)
}

func (m *shellModel) updateOpen(msg shellOpenMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		cmd := m.fail(msg.err)
		return m, cmd
	}
	if !slices.ContainsFunc(m.tabs, func(t v1.Terminal) bool { return t.Address == msg.term.Address }) {
		m.tabs = append(m.tabs, msg.term)
	}
	return m.selectAddr(msg.term.Address)
}

func (m *shellModel) updateClose(msg shellCloseMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		cmd := m.fail(msg.err)
		return m, cmd
	}
	var remaining []v1.Terminal
	for i := range m.tabs {
		if m.tabs[i].Address != msg.addr {
			remaining = append(remaining, m.tabs[i])
		}
	}
	m.tabs = remaining
	if len(remaining) == 0 {
		m.ended = true
		m.addr = ""
		return m, tea.Quit
	}
	if msg.addr == m.addr {
		return m.selectAddr(remaining[0].Address)
	}
	return m, nil
}

// prefixKey is the Herdr way: ctrl+b is reserved, and the key after it
// goes to the shell session's own chords instead of the program inside —
// c new window, n/p (and h/l, arrows) the next/previous tab, 1-9 jump to
// a tab, x close this window, z zoom, q detach, ctrl+b a literal ctrl+b.
// It reports whether the key was its to handle; anything else after the
// prefix is swallowed, like tmux and Herdr.
func (m *shellModel) prefixKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	s := msg.String()
	if !m.prefix {
		if s != "ctrl+b" {
			return m, nil, false
		}
		m.prefix = true
		return m, nil, true
	}
	m.prefix = false
	switch s {
	case "ctrl+b":
		next, cmd := m.enqueue(v1.Key{Name: "C-b"})
		return next, cmd, true
	case "c":
		cmd := m.openCmd()
		return m, cmd, true
	case "x", "X", "&":
		if m.addr == "" {
			return m, nil, true
		}
		cmd := m.closeCmd(m.addr)
		return m, cmd, true
	case "q", "d":
		m.detached = true
		return m, tea.Quit, true
	case "z", "f":
		next, cmd := m.toggleZoom()
		return next, cmd, true
	}
	if next, cmd, handled := m.prefixMove(s); handled {
		return next, cmd, true
	}
	if next, cmd, handled := m.prefixJump(s); handled {
		return next, cmd, true
	}
	return m, nil, true
}

// prefixMove is the tab-cycling chords: n/l/right next, p/h/left previous.
func (m *shellModel) prefixMove(s string) (tea.Model, tea.Cmd, bool) {
	switch s {
	case "n", "l", keyRight:
		next, cmd := m.stepTab(1)
		return next, cmd, true
	case "p", "h", keyLeft:
		next, cmd := m.stepTab(-1)
		return next, cmd, true
	}
	return m, nil, false
}

// prefixJump is a digit chord (1-9) jumping straight to that tab.
func (m *shellModel) prefixJump(s string) (tea.Model, tea.Cmd, bool) {
	if len(s) != 1 || s[0] < '1' || s[0] > '9' {
		return m, nil, false
	}
	if tab := int(s[0] - '1'); tab < len(m.tabs) {
		next, cmd := m.selectAddr(m.tabs[tab].Address)
		return next, cmd, true
	}
	return m, nil, false
}

// stepTab moves to the next (dir>0) or previous window, cycling.
func (m *shellModel) stepTab(dir int) (tea.Model, tea.Cmd) {
	if len(m.tabs) == 0 {
		return m, nil
	}
	idx := slices.IndexFunc(m.tabs, func(t v1.Terminal) bool { return t.Address == m.addr })
	if idx < 0 {
		if dir > 0 {
			return m.selectAddr(m.tabs[0].Address)
		}
		return m.selectAddr(m.tabs[len(m.tabs)-1].Address)
	}
	target := (idx + dir) % len(m.tabs)
	if target < 0 {
		target += len(m.tabs)
	}
	return m.selectAddr(m.tabs[target].Address)
}

// toggleZoom hides (or brings back) the tab bar, giving the screen its row.
func (m *shellModel) toggleZoom() (tea.Model, tea.Cmd) {
	m.zoomed = !m.zoomed
	m.resize = true
	cmd := m.restartFetch()
	return m, cmd
}

// restartFetch cancels the in-flight fetch, bumps the generation so its
// answer lands stale, and fetches the active window's screen afresh.
func (m *shellModel) restartFetch() tea.Cmd {
	m.gen++
	if m.cancel != nil {
		m.cancel()
	}
	m.fetching = false
	cmd := tea.Batch(m.fetchCmd(), m.termsCmdThrottled())
	return cmd
}

// updateMouse clicks the tab bar: a tab switches, the + opens a window.
func (m *shellModel) updateMouse(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	if m.zoomed || msg.Button != tea.MouseLeft || msg.Y != 0 {
		return m, nil
	}
	for _, seg := range m.tabSegments() {
		if msg.X < seg.start || msg.X >= seg.end {
			continue
		}
		if seg.plus {
			cmd := m.openCmd()
			return m, cmd
		}
		if seg.addr != "" {
			return m.selectAddr(seg.addr)
		}
	}
	return m, nil
}

// selectAddr makes addr the active window and fetches its screen.
func (m *shellModel) selectAddr(addr string) (tea.Model, tea.Cmd) {
	if addr == m.addr {
		return m, nil
	}
	m.forceTerms = true
	m.addr = addr
	m.lines = m.cache[addr] // shown at once while the fresh fetch lands
	m.cursorHide = true     // until that fetch reports the cursor again
	m.resize = true
	m.needPaint = true
	cmd := m.restartFetch()
	return m, cmd
}

// openCmd opens a new Herdr window in the sandbox, starting in the active
// window's directory.
func (m *shellModel) openCmd() tea.Cmd {
	from := m.addr
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		term, err := m.api.OpenTerminal(ctx, m.sandbox, v1.TerminalRequest{From: from})
		return shellOpenMsg{term: term, err: err}
	}
}

// closeCmd closes one Herdr window; its shell and task end with it.
func (m *shellModel) closeCmd(addr string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return shellCloseMsg{addr: addr, err: m.api.CloseTerminal(ctx, m.sandbox, addr)}
	}
}

func (m *shellModel) updateInput(msg shellInputMsg) (tea.Model, tea.Cmd) {
	m.sending = false
	if msg.err != nil {
		cmd := m.fail(msg.err)
		return m, cmd
	}
	if len(m.pending) > 0 {
		cmd := m.drainCmd()
		return m, cmd
	}
	return m, nil
}

// pendingKey is one queued key and the window it was typed into.
type pendingKey struct {
	key  v1.Key
	addr string
}

// enqueue queues one key for the active window, starting the send when
// none is in flight.
func (m *shellModel) enqueue(key v1.Key) (tea.Model, tea.Cmd) {
	m.pending = append(m.pending, pendingKey{key: key, addr: m.addr})
	if m.sending {
		return m, nil
	}
	cmd := m.drainCmd()
	return m, cmd
}

func (m *shellModel) View() tea.View {
	content := m.content()
	if !m.zoomed {
		content = m.renderTabBar() + "\n" + content
	} else if m.prefix {
		// Zoomed hides the tab bar; the armed prefix still shows, marked
		// at the head of the first screen row until the next key.
		content = "\x1b[1;7mctrl+b\x1b[0m " + content
	}
	v := tea.NewView(content)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	if !m.cursorHide && m.cursorX >= 0 && m.cursorX < m.screenCols() &&
		m.cursorY >= 0 && m.cursorY < m.screenRows() {
		x, y := m.cursorX, m.cursorY
		if !m.zoomed {
			y++ // below the tab bar
		} else if m.prefix && y == 0 {
			x += len("ctrl+b ") // past the armed marker on this row
		}
		v.Cursor = tea.NewCursor(x, y)
	}
	return v
}

// content is the sandbox screen to draw, below the tab bar.
func (m *shellModel) content() string {
	if len(m.lines) == 0 {
		return "connecting to " + m.sandbox + "…"
	}
	return strings.Join(m.lines, "\n")
}

// tabSeg is one tab-bar segment and the columns it spans.
type tabSeg struct {
	text       string
	addr       string
	plus       bool
	start, end int
}

// tabSegments lays out the tab bar: one segment per Herdr window, their
// labels as the services report them, then the + that opens a window.
func (m *shellModel) tabSegments() []tabSeg {
	var segs []tabSeg
	x := 0
	appendSeg := func(text, addr string, plus bool) {
		w := ansi.StringWidth(text)
		segs = append(segs, tabSeg{text: text, addr: addr, plus: plus, start: x, end: x + w})
		x += w + 1 // the separator space after the segment
	}
	for i := range m.tabs {
		label := m.tabs[i].Label
		if label == "" {
			label = m.tabs[i].Address
		}
		appendSeg(" "+label+" ", m.tabs[i].Address, false)
	}
	appendSeg(" + ", "", true)
	return segs
}

// renderTabBar draws the window tabs — the active one bold and reversed,
// the rest dim — with the chord hints dimmed beside them when they fit.
// While the ctrl+b prefix is armed the hints are bold and reversed too,
// so the next key's audience is unmistakable; when the full hint does
// not fit, a lone reversed ctrl+b still shows it.
func (m *shellModel) renderTabBar() string {
	segs := m.tabSegments()
	var b strings.Builder
	width := 0
	for i, seg := range segs {
		if i > 0 {
			b.WriteByte(' ')
			width++
		}
		width += seg.end - seg.start
		text := seg.text
		if seg.addr != "" && seg.addr == m.addr {
			text = "\x1b[1;7m" + text + "\x1b[0m"
		} else {
			text = "\x1b[2m" + text + "\x1b[0m"
		}
		b.WriteString(text)
	}
	hint := "ctrl+b: c new · n/p tabs · x close · z zoom · q detach"
	fits := m.cols > 0 && width+2+ansi.StringWidth(hint) <= m.cols
	if fits {
		if m.prefix {
			hint = "\x1b[1;7m" + hint + "\x1b[0m"
		} else {
			hint = "\x1b[2m" + hint + "\x1b[0m"
		}
		b.WriteString("  " + hint)
	} else if m.prefix {
		b.WriteString(" \x1b[1;7mctrl+b\x1b[0m")
	}
	return b.String()
}

// fail checks a terminal error against the terminal list. The error alone
// does not say whether the shell ended or the terminal merely failed:
// when the shell exits, the screen answer is a server error like "hc
// viewer closed", not a NotFound. So the list decides: gone (with the
// survivors, so the shell can move to one) is a clean switch or exit;
// still there, the caller retries the fetch — a viewer attach racing a
// switch can take seconds and fail in between.
func (m *shellModel) fail(err error) tea.Cmd {
	if client.IsNotFound(err) {
		return tea.Quit
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		terms, terr := m.api.Terminals(ctx, m.sandbox)
		if terr != nil {
			if client.IsNotFound(terr) {
				return shellGoneMsg{gone: true}
			}
			return shellGoneMsg{err: err}
		}
		for i := range terms {
			if terms[i].Address == m.addr {
				return shellGoneMsg{err: err}
			}
		}
		return shellGoneMsg{gone: true, terms: terms}
	}
}

// shellGoneMsg is fail's verdict: whether the terminal is gone (and which
// terminals survive it), and the error to report when it is not.
type shellGoneMsg struct {
	gone  bool
	terms []v1.Terminal
	err   error
}

// fetchCmd asks for the screen below the tab bar at this client's size,
// waiting briefly for it to change. One fetch is in flight at a time. A
// terminal that reports no size yet (a fresh pty) is asked at a plain 80×24
// until it reports one.
func (m *shellModel) fetchCmd() tea.Cmd {
	if m.fetching {
		return nil
	}
	m.fetching = true
	req := client.ScreenRequest{
		Sandbox: m.sandbox, Address: m.addr,
		Cols: m.screenCols(), Rows: m.screenRows(), Resize: m.resize || m.needPaint, Wait: 2 * time.Second,
	}
	m.resize = false
	addr, gen := m.addr, m.gen
	// Generous: attaching a viewer to a window after a switch can take
	// seconds on the server, and aborting it mid-attach would starve
	// every retry. A switch cancels the stale fetch instead.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	m.cancel = cancel
	return func() tea.Msg {
		defer cancel()
		screen, err := m.api.Screen(ctx, req)
		return shellScreenMsg{screen: screen, err: err, addr: addr, gen: gen}
	}
}

// termsCmdThrottled is termsCmd at most every few seconds, unless a
// switch or window change forced the question: the terminal list only
// moves when windows are opened externally or a shell exits, and asking
// every screen cycle is a request for nothing.
func (m *shellModel) termsCmdThrottled() tea.Cmd {
	if !m.forceTerms && time.Since(m.termsAt) < 5*time.Second {
		return nil
	}
	m.forceTerms = false
	m.termsAt = time.Now()
	return m.termsCmd()
}

// screenCols is the width screens are asked at: ours, or 80 on a terminal
// that has not reported a size yet.
func (m *shellModel) screenCols() int {
	if m.cols <= 0 {
		return 80
	}
	return m.cols
}

// screenRows is the height screens are asked at: ours below the tab bar
// (or the plain 24 of a sizeless terminal), every row when zoomed.
func (m *shellModel) screenRows() int {
	rows := m.rows
	if rows <= 0 {
		rows = 24
	}
	if !m.zoomed && rows > 1 {
		rows--
	}
	return rows
}

// prefetchCmds attaches this client's viewers to the other windows in the
// background and caches their screens. Attaching after a switch waits on
// the server (and on any stale viewer another client left); attaching
// during idle time makes the switch itself instant.
func (m *shellModel) prefetchCmds() tea.Cmd {
	var cmds []tea.Cmd
	for i := range m.tabs {
		addr := m.tabs[i].Address
		if addr == m.addr {
			continue
		}
		if _, ok := m.cache[addr]; ok {
			continue
		}
		cmds = append(cmds, m.prefetchCmd(addr))
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

func (m *shellModel) prefetchCmd(addr string) tea.Cmd {
	req := client.ScreenRequest{
		Sandbox: m.sandbox, Address: addr,
		Cols: m.screenCols(), Rows: m.screenRows(), Wait: 0,
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		screen, err := m.api.Screen(ctx, req)
		return shellPrefetchMsg{addr: addr, screen: screen, err: err}
	}
}

// termsCmd asks which terminals live, so a shell that exits ends this one.
func (m *shellModel) termsCmd() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		terms, err := m.api.Terminals(ctx, m.sandbox)
		return shellTermsMsg{terms: terms, err: err}
	}
}

// drainCmd sends the queued keys for one window as one ordered batch.
// One drain is in flight at a time, so typing cannot reorder, and a
// batch never crosses a switch: keys typed before it stay with the
// window they were typed into.
func (m *shellModel) drainCmd() tea.Cmd {
	if len(m.pending) == 0 {
		return nil
	}
	m.sending = true
	addr := m.pending[0].addr
	n := 0
	for n < len(m.pending) && m.pending[n].addr == addr {
		n++
	}
	keys := make([]v1.Key, 0, n)
	for _, p := range m.pending[:n] {
		keys = append(keys, p.key)
	}
	m.pending = slices.Delete(m.pending, 0, n)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return shellInputMsg{err: m.api.Input(ctx, m.sandbox, addr, keys)}
	}
}

// shellCLIKeyName maps a Bubble Tea key name to the terminal key name the
// services expect, the same table the dashboard shell uses.
func shellCLIKeyName(s string) (string, bool) {
	names := map[string]string{
		keyEnter:    "Enter",
		keyEscape:   "Escape",
		"up":        "Up",
		"down":      "Down",
		keyLeft:     "Left",
		keyRight:    "Right",
		"backspace": "BSpace",
		"delete":    "DC",
		"home":      "Home",
		"end":       "End",
		"pgup":      "PageUp",
		"pgdown":    "PageDown",
		"tab":       "Tab",
		"shift+tab": "BTab",
	}
	name, ok := names[s]
	return name, ok
}

// shellKeyFromTea is one Bubble Tea key press as a terminal key: typed text
// as text, a named key by name, a control chord as C-<letter>.
func shellKeyFromTea(msg tea.KeyPressMsg) (v1.Key, bool) {
	if msg.Text != "" && msg.Mod&^tea.ModShift == 0 {
		return v1.Key{Text: msg.Text}, true
	}
	s := msg.String()
	if name, ok := shellCLIKeyName(s); ok {
		return v1.Key{Name: name}, true
	}
	if s == "space" {
		return v1.Key{}, false
	}
	if strings.HasPrefix(s, "ctrl+") && len(s) == 6 {
		return v1.Key{Name: "C-" + s[5:]}, true
	}
	return v1.Key{}, false
}
