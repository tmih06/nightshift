package acpworker

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

// Main is the worker program: it answers the commands of the worker contract
// and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, args, stdout, stderr); err != nil {
		note(stderr, "nightshift-acp-worker: %v", err)
		return 1
	}
	return 0
}

const usage = "usage: nightshift-acp-worker --agent NAME durable run|resume|enable|status ARGS, or link ARGS"

// streams are where a command writes: its answers and its diagnostics.
type streams struct{ out, err io.Writer }

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	agent := ""
	for len(args) >= 2 && args[0] == "--agent" {
		agent, args = args[1], args[2:]
	}
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch {
	case args[0] == "link":
		return linkCommand(ctx, args[1:], stderr)
	case args[0] == "durable" && len(args) > 1:
		return durableCommand(ctx, agent, args[1:], streams{out: stdout, err: stderr})
	}
	return errors.New(usage)
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func durableCommand(ctx context.Context, agent string, args []string, out streams) error {
	command, args := args[0], args[1:]
	fs := newFlags("durable " + command)
	var o RunOptions
	var resident bool
	var extension string
	fs.StringVar(&o.StateDir, "state", "", "state directory")
	fs.StringVar(&o.Job.Cwd, "cwd", "", "working directory")
	fs.StringVar(&o.Job.Model, "model", "", "model")
	fs.StringVar(&o.Job.RequestID, "request-id", "", "request id")
	fs.StringVar(&o.Job.EventsFile, "events-file", "", "events file")
	fs.StringVar(&o.Job.ControlFile, "control-file", "", "control file")
	fs.BoolVar(&resident, "resident", false, "stay up between turns")
	fs.StringVar(&extension, "extension", "", "extension pin (none are carried)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("durable %s: %w", command, err)
	}
	if o.StateDir == "" {
		return errors.New("--state is required")
	}
	o.Agent, o.Stdout, o.Stderr = agent, out.out, out.err
	o.Job.Resident = resident
	switch command {
	case "enable":
		return nil // there is no extension to pin: the tools are the worker's own
	case "status":
		return statusCommand(o.StateDir, out.out)
	case "resume":
		o.Resume = true
	case "run":
		o.Job.Prompt = fs.Arg(0)
		if o.Agent == "" || o.Job.RequestID == "" || o.Job.Cwd == "" || o.Job.Prompt == "" {
			return errors.New("durable run needs --agent, --request-id, --cwd, and a prompt after --")
		}
	default:
		return errors.New("unknown durable command " + command)
	}
	return Run(ctx, o)
}

// statusCommand prints the receipt of what the conversation has committed.
func statusCommand(dir string, stdout io.Writer) error {
	store, err := OpenStore(dir)
	if err != nil {
		return err
	}
	if !store.HasJob() {
		return errors.New("there is no conversation in " + dir)
	}
	if err := json.NewEncoder(stdout).Encode(store.Receipt()); err != nil {
		return fmt.Errorf("print the receipt: %w", err)
	}
	return nil
}

func linkCommand(ctx context.Context, args []string, stderr io.Writer) error {
	fs := newFlags("link")
	o := LinkOptions{Stderr: stderr}
	fs.StringVar(&o.StateDir, "state", "", "state directory")
	fs.StringVar(&o.URL, "url", "", "controller link URL")
	fs.StringVar(&o.TokenFile, "token-file", "", "file holding the link token")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("link: %w", err)
	}
	if o.StateDir == "" || o.URL == "" || o.TokenFile == "" {
		return errors.New("link needs --state, --url, and --token-file")
	}
	o.StateDir = filepath.Clean(o.StateDir)
	return RunLink(ctx, o)
}
