package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// noServerMessage is the answer when no services server is named and none
// can be bootstrapped locally.
const noServerMessage = "no services server: pass -api, or set NIGHTSHIFT_API and NIGHTSHIFT_TOKEN " +
	"(deploy one with k8s/nightshiftd-setup.sh; docs/api.md says how to reach it)"

// localAPI bootstraps the local cluster's services the way scripts/dev/with-api
// does for `go run`: read the API token from the nightshiftd-token secret in
// the cluster NIGHTSHIFT_CONTEXT (default kind-agent-sandbox) names, and
// port-forward nightshiftd to 127.0.0.1:$PORT (default 7777) unless
// something healthy already answers there. The returned cleanup ends the
// forward. It exists so a bare `nsh`, `nsh sbx new`, or `nsh workers …` just
// works on the machine that runs the cluster, with no environment to set.
func localAPI(ctx context.Context) (base, token string, cleanup func(), err error) {
	noop := func() {}
	if _, err := exec.LookPath("kubectl"); err != nil {
		return "", "", noop, errors.New(noServerMessage)
	}
	ctxName := localClusterContext()
	token, err = localToken(ctx, ctxName)
	if err != nil {
		return "", "", noop, err
	}
	port, err := localPort()
	if err != nil {
		return "", "", noop, err
	}
	base = localBase(port)
	if localHealthy(ctx, base) {
		return base, token, noop, nil
	}
	cleanup, err = startLocalForward(ctx, ctxName, port, base)
	if err != nil {
		return "", "", noop, err
	}
	return base, token, cleanup, nil
}

// localPort is the local API port $PORT names, validated as one.
func localPort() (int, error) {
	text := os.Getenv("PORT")
	if text == "" {
		text = "7777"
	}
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid PORT %q: want a port number", text)
	}
	return port, nil
}

// localBase is the loopback address of the local API on port.
func localBase(port int) string {
	u := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
	return u.String()
}

// localClusterContext is the kubeconfig context the bootstrap acts on.
func localClusterContext() string {
	if v := os.Getenv("NIGHTSHIFT_CONTEXT"); v != "" {
		return v
	}
	if v := os.Getenv("KUBE_CONTEXT"); v != "" {
		return v
	}
	return "kind-agent-sandbox"
}

// kubectlCmd builds a kubectl run. The arguments go straight to kubectl's
// argv, never through a shell.
func kubectlCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "kubectl")
	cmd.Args = append(cmd.Args, args...)
	return cmd
}

// localToken reads the nightshiftd API token from the cluster.
func localToken(ctx context.Context, ctxName string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := kubectlCmd(ctx, "--context", ctxName, "-n", "nightshift",
		"get", "secret", "nightshiftd-token", "-o", "jsonpath={.data.token}")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("no API token in %s; run: make up", ctxName)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
	if err != nil || len(raw) == 0 {
		return "", fmt.Errorf("no API token in %s; run: make up", ctxName)
	}
	return string(raw), nil
}

// localHealthy is whether a Nightshift API answers at base.
func localHealthy(ctx context.Context, base string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/healthz", http.NoBody)
	if err != nil {
		return false
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, copyErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	return copyErr == nil && closeErr == nil && resp.StatusCode == http.StatusOK
}

// startLocalForward port-forwards svc/nightshiftd on the local cluster to
// 127.0.0.1:port and waits for it to answer. The returned cleanup ends it.
func startLocalForward(ctx context.Context, ctxName string, port int, base string) (func(), error) {
	cleanup, done, logf, err := launchForward(ctx, ctxName, port)
	if err != nil {
		return nil, err
	}
	if waitForwardHealthy(ctx, base, done) {
		return cleanup, nil
	}
	text := forwardLog(logf)
	cleanup()
	return nil, fmt.Errorf("cannot reach nightshiftd in %s on port %d: %s", ctxName, port, text)
}

// launchForward starts the port-forward process and returns how to end it,
// a channel closed when it exits, and its log file.
func launchForward(ctx context.Context, ctxName string, port int) (cleanup func(), done <-chan struct{}, logf *os.File, err error) {
	logf, err = os.CreateTemp("", "nightshift-forward-*")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("forward the API: %w", err)
	}
	// The forward deliberately outlives the setup context: cancellation of
	// a health probe must not kill a forward whose lifetime is owned by the
	// returned cleanup.
	forwardCtx, cancelForward := context.WithCancel(context.WithoutCancel(ctx))
	cmd := kubectlCmd(forwardCtx, "--context", ctxName, "-n", "nightshift",
		"port-forward", "svc/nightshiftd", strconv.Itoa(port)+":7777")
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := startForward(cmd, logf); err != nil {
		cancelForward()
		return nil, nil, nil, err
	}
	finished := watchForward(cmd)
	return forwardCleanup(cmd, finished, logf, cancelForward), finished, logf, nil
}

// startForward starts cmd, removing its log file when the start fails.
func startForward(cmd *exec.Cmd, logf *os.File) error {
	if err := cmd.Start(); err != nil {
		if cerr := logf.Close(); cerr != nil {
			return fmt.Errorf("forward the API: %w", err)
		}
		if rerr := os.Remove(logf.Name()); rerr != nil {
			return fmt.Errorf("forward the API: %w", err)
		}
		return fmt.Errorf("forward the API: %w", err)
	}
	return nil
}

// watchForward runs cmd to its end in the background, closing the channel
// when it exits.
func watchForward(cmd *exec.Cmd) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := cmd.Wait(); err != nil {
			return
		}
	}()
	return done
}

// forwardCleanup ends a port-forward process and removes its log file.
func forwardCleanup(cmd *exec.Cmd, done <-chan struct{}, logf *os.File, cancelForward context.CancelFunc) func() {
	return func() {
		cancelForward()
		defer func() {
			if err := logf.Close(); err != nil {
				return
			}
			if err := os.Remove(logf.Name()); err != nil {
				return
			}
		}()
		if cmd.Process == nil {
			return
		}
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return
		}
		<-done
	}
}

// waitForwardHealthy polls base until it answers, the forward dies, or ctx ends.
func waitForwardHealthy(ctx context.Context, base string, done <-chan struct{}) bool {
	for range 50 {
		if localHealthy(ctx, base) {
			return true
		}
		select {
		case <-done:
			return false
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
	return false
}

// forwardLog is what a failed port-forward said, for the error that carries it.
func forwardLog(logf *os.File) string {
	if _, err := logf.Seek(0, io.SeekStart); err != nil {
		return "(no log)"
	}
	raw, err := io.ReadAll(logf)
	if err != nil {
		return "(no log)"
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "(no output)"
	}
	return text
}
