package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/sandbox"
)

func workspaceCodexLogin(proxyURL string, loginFile func(context.Context, string) ([]byte, error)) sandbox.CodexLogin {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	endpoint := strings.TrimRight(proxyURL, "/") + "/workspace-codex"
	return func(ctx context.Context, workspace, account string) (string, []byte, error) {
		result, err := requestCodexPin(ctx, client, endpoint, workspace, account)
		if err != nil {
			return "", nil, err
		}
		login, err := loginFile(ctx, result.Placeholder)
		if err != nil {
			return "", nil, fmt.Errorf("build workspace Codex login: %w", err)
		}
		return result.Account, login, nil
	}
}

type codexPinReply struct {
	Account     string `json:"account"`
	Placeholder string `json:"placeholder"`
}

func requestCodexPin(ctx context.Context, client *http.Client, endpoint, workspace, account string) (_ codexPinReply, err error) {
	body, err := json.Marshal(map[string]string{"workspace": workspace, "account": account})
	if err != nil {
		return codexPinReply{}, fmt.Errorf("encode Codex account selection: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return codexPinReply{}, fmt.Errorf("build Codex account request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return codexPinReply{}, fmt.Errorf("%w: cannot reach Codex account proxy", v1.ErrSandboxCapacity)
	}
	defer func() {
		if closeErr := resp.Body.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close Codex account proxy reply: %w", closeErr)
		}
	}()
	var result codexPinReply
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("%w: Codex account unavailable (proxy HTTP %d)", v1.ErrSandboxCapacity, resp.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&result) != nil ||
		result.Account == "" || (account != "" && result.Account != account) ||
		!strings.HasPrefix(result.Placeholder, "nightshift:workspace:codex:") {
		return codexPinReply{}, fmt.Errorf("%w: invalid Codex account proxy reply", v1.ErrSandboxCapacity)
	}
	return result, nil
}
