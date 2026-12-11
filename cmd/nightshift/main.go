// Command nightshift is the software factory's terminal: a Pods tab to watch
// and drive the agent-sandbox fleet, a GitHub tab that is gh-dash, and an
// Accounts tab. It is a frontend of the Nightshift services and talks to them
// only through their API (docs/api.md), at the server named by -api, or by
// NIGHTSHIFT_API and NIGHTSHIFT_TOKEN. The services run in the cluster as the
// nightshiftd pod; nothing runs on the machine but this terminal.
//
// go run ./cmd/nightshift opens the TUI; -once prints one sandbox frame;
// -pr owner/repo#123 (or a pull request URL) opens on that pull request;
// -repos opens on the GitHub Repo view.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	tea "charm.land/bubbletea/v2"
	"charm.land/log/v2"
	gitm "github.com/aymanbagabas/git-module"
	"github.com/cli/go-gh/v2/pkg/repository"

	"github.com/tmih06/nightshift/api/client"
	"github.com/tmih06/nightshift/internal/ghdash/config"
	"github.com/tmih06/nightshift/internal/ghdash/git"
	ghtui "github.com/tmih06/nightshift/internal/ghdash/tui"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
	"github.com/tmih06/nightshift/internal/tui/app"
	zgh "github.com/tmih06/nightshift/internal/zenocto/gh"
)

// options are what the command line asks for.
type options struct {
	once       bool
	openPR     string
	startRepos bool
	api, token string
	args       []string
}

func parseOptions(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("nightshift", flag.ContinueOnError)
	fs.BoolVar(&o.once, "once", false, "print one frame of the Pods tab and exit")
	fs.StringVar(&o.openPR, "pr", "", "open on a pull request: owner/repo#123 or its URL")
	fs.BoolVar(&o.startRepos, "repos", false, "open on the GitHub Repo view")
	fs.StringVar(&o.api, "api", os.Getenv("NIGHTSHIFT_API"), "address of the Nightshift services server (nightshiftd), e.g. https://nightshift.example.com")
	fs.StringVar(&o.token, "token", os.Getenv("NIGHTSHIFT_TOKEN"), "bearer token for -api")
	if err := fs.Parse(args); err != nil {
		return o, fmt.Errorf("arguments: %w", err)
	}
	o.args = fs.Args()
	return o, nil
}

func main() { os.Exit(runCLI(os.Args[1:], os.Stderr)) }

// runCLI is main with its arguments and error stream handed in, so the
// help routing and exit codes are testable without a process exit. It
// returns the process exit code: 0 when the command ran or showed help,
// 1 when the help or the command failed, 2 for bad flags.
func runCLI(args []string, stderr io.Writer) int {
	code, err := cliRun(args)
	if err != nil {
		if _, werr := fmt.Fprintln(stderr, err); werr != nil {
			return 1
		}
	}
	return code
}

// cliRun is runCLI's decision: the exit code, and the error to print on
// the error stream when there is one (bad flags print nothing, as before).
func cliRun(args []string) (int, error) {
	if handled, err := maybeHelp(args); handled {
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	o, err := parseOptions(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if herr := printTopHelp(); herr != nil {
				return 1, herr
			}
			return 0, nil
		}
		return 2, nil
	}
	if err := run(o); err != nil {
		return 1, err
	}
	return 0, nil
}

// maybeHelp is `nsh --help`, `nsh -h`, and `nsh help [topic...]`: print
// the help screen and stop, before any flag parsing or connection.
func maybeHelp(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "-h", "--help":
		return true, printTopHelp()
	case "help":
		return true, printHelpTopic(args[1:])
	}
	return false, nil
}

// connect is the services client for the server o names. The services never
// run inside this program: they run in the cluster (k8s/nightshiftd.yaml).
// With no server named, it bootstraps the local cluster's (see localAPI):
// the returned cleanup ends the port-forward it started, if any.
func connect(ctx context.Context, o options) (*client.Client, func(), error) {
	if o.api == "" {
		base, token, cleanup, err := localAPI(ctx)
		if err != nil {
			return nil, nil, err
		}
		if o.token != "" {
			token = o.token
		}
		c, err := client.New(base, token)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("connect: %w", err)
		}
		return c, cleanup, nil
	}
	if o.token == "" {
		return nil, nil, errors.New("-api needs a token: pass -token or set NIGHTSHIFT_TOKEN")
	}
	c, err := client.New(o.api, o.token)
	if err != nil {
		return nil, nil, fmt.Errorf("connect: %w", err)
	}
	return c, func() {}, nil
}

// logTo points the program's log at the NIGHTSHIFT_DEBUG file, or nowhere:
// gh-dash logs to stderr, which would draw over the TUI. close ends it.
func logTo(path string) (closeLog func(), err error) {
	log.SetOutput(io.Discard)
	if path == "" {
		return func() {}, nil
	}
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("open the debug log's directory: %w", err)
	}
	f, err := dir.OpenFile(filepath.Base(path), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the debug log: %w", err)
	}
	log.SetOutput(f)
	log.SetLevel(log.DebugLevel)
	return func() {
		if err := f.Close(); err != nil {
			log.Debug("close the debug log", "err", err)
		}
	}, nil
}

// cmdStop is the stop word the workers and sbx namespaces share.
const cmdStop = "stop"

// cmdSSH is the sbx namespace's ssh word (attach is its alias).
const cmdSSH = "ssh"

// subcommand runs the command o.args names, one that is not the TUI, and
// says whether it named one.
func subcommand(o options) (bool, error) {
	if len(o.args) == 0 {
		return false, nil
	}
	switch o.args[0] {
	case "workers":
		return true, runWorkers(o, o.args[1:])
	case "roles":
		return true, runRoles(o, o.args[1:])
	case "sbx":
		return true, runSBX(o, o.args[1:])
	case "shell":
		return true, runShell(o, o.args[1:])
	case "ls":
		return true, runShellList(o, o.args[1:])
	case cmdStop:
		return true, runShellStop(o, o.args[1:])
	default:
		return true, fmt.Errorf("unknown command %q\nRun 'nsh --help' for the list of commands", o.args[0])
	}
}

func run(o options) error {
	if ran, err := subcommand(o); ran {
		return err
	}
	var start *zgh.PRRef
	if o.openPR != "" {
		ref, err := zgh.ParsePRRef(o.openPR)
		if err != nil {
			return fmt.Errorf("-pr: %w", err)
		}
		start = &ref
	}
	closeLog, err := logTo(os.Getenv("NIGHTSHIFT_DEBUG"))
	if err != nil {
		return err
	}
	defer closeLog()

	svc, cleanup, err := connect(context.Background(), o)
	if err != nil {
		return err
	}
	defer cleanup()
	if o.once {
		if _, err := fmt.Fprintln(os.Stdout, app.Once(120, 32, svc)); err != nil {
			return fmt.Errorf("print the frame: %w", err)
		}
		return nil
	}
	root, err := newRoot(svc, start, o.startRepos)
	if err != nil {
		return err
	}
	if _, err := tea.NewProgram(root).Run(); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	return nil
}

// newRoot builds the root model: gh-dash for the repository the program was
// started in, over the services.
func newRoot(svc app.Services, start *zgh.PRRef, startRepos bool) (app.Model, error) {
	gitRepo, ghRepo := currentRepos()
	var repoPath string
	if gitRepo != nil {
		repoPath = gitRepo.Path()
	}
	location := config.Location{RepoPath: repoPath}

	// gh-dash exits the process on a bad config once it is running, so the
	// config is checked first, while the terminal is still ours.
	cfg, err := config.ParseConfig(location)
	if err != nil {
		return app.Model{}, fmt.Errorf("gh-dash config: %w", err)
	}
	theme := ghtheme.ParseTheme(&cfg)
	dash := ghtui.NewModel(location, ghtui.Repositories{GitRepo: gitRepo, GHRepo: &ghRepo})

	root := app.New(theme, &dash, nil, svc)
	if ghRepo.Owner != "" && ghRepo.Name != "" {
		root = root.WithCurrentRepo(ghRepo.Owner + "/" + ghRepo.Name)
	}
	if start != nil {
		root = root.StartOn(*start)
	} else if startRepos {
		root = root.StartOnRepos()
	}
	return root, nil
}

// currentRepos finds the git and GitHub repositories of the working
// directory, as gh-dash does, so its repo-scoped sections and branch view work.
func currentRepos() (*gitm.Repository, repository.Repository) {
	var (
		gitRepo *gitm.Repository
		ghRepo  repository.Repository
		wg      sync.WaitGroup
	)
	wg.Go(func() {
		r, err := git.GetRepoInPwd()
		if err == nil {
			gitRepo = r
		}
	})
	wg.Go(func() {
		if r, err := repository.Current(); err == nil {
			ghRepo = r
		}
	})
	wg.Wait()
	return gitRepo, ghRepo
}
