package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/tmih06/nightshift/internal/services/tunnel"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	url := flag.String("url", "", "workspace attach tunnel WebSocket URL")
	token := flag.String("token-file", "", "path to the workspace tunnel token")
	t3Dir := flag.String("t3-dir", "/opt/t3code/apps/server/dist", "directory containing the T3 server CLI")
	port := flag.Uint("proxy-port", 18080, "loopback AI proxy port")
	plain := flag.Bool("plain-http", false, "allow ws over an otherwise protected non-loopback transport")
	flag.Parse()
	if *token == "" || *port < 1 || *port > 65535 {
		return errors.New("provide --token-file and a valid --proxy-port")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	proxy, err := (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return fmt.Errorf("listen on the agent proxy port: %w", err)
	}
	agent := tunnel.Agent{URL: *url, TokenFile: *token, Proxy: proxy, T3: "127.0.0.1:3773", PlainHTTP: *plain,
		Pair: func(ctx context.Context) (string, error) { return pairT3(ctx, *t3Dir) }}
	if err := agent.Run(ctx); err != nil {
		return fmt.Errorf("run sandbox agent: %w", err)
	}
	return nil
}

func pairT3(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "node", "./bin.mjs", "auth", "pairing", "create", "--ttl", "2m", "--json")
	cmd.Dir = dir
	raw, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("issue T3 pairing credential: %w", err)
	}
	var result struct{ Credential string }
	if err := json.Unmarshal(raw, &result); err != nil || result.Credential == "" {
		return "", errors.New("T3 did not return a pairing credential")
	}
	return result.Credential, nil
}
