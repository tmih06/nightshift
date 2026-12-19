package egress

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	workspaceCodexPrefix = "nightshift:workspace:codex:"
	workspaceCodexSecret = "CODEX_ACCESS_TOKEN"
)

var workspacePinID = regexp.MustCompile(`^workspace-[a-f0-9]{24}$`)

type workspacePin struct {
	Workspace string `json:"workspace"`
	Account   string `json:"account"`
}

func (u *usageStore) workspaceSigningKey() ([]byte, error) {
	key := make([]byte, 32)
	rand.Read(key)
	if u.db == nil {
		return key, nil
	}
	ctx, cancel := usageDBContext(context.Background())
	defer cancel()
	if _, err := u.db.ExecContext(ctx, "INSERT OR IGNORE INTO usage_meta (key, value) VALUES ('workspace_pin_key', ?)", key); err != nil {
		return nil, fmt.Errorf("store workspace signing key: %w", err)
	}
	if err := u.db.QueryRowContext(ctx, "SELECT value FROM usage_meta WHERE key = 'workspace_pin_key'").Scan(&key); err != nil {
		return nil, fmt.Errorf("load workspace signing key: %w", err)
	}
	return key, nil
}

func (p *Proxy) issueWorkspaceCodex(w http.ResponseWriter, r *http.Request) {
	var pin workspacePin
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&pin) != nil || !workspacePinID.MatchString(pin.Workspace) {
		http.Error(w, "invalid workspace", http.StatusBadRequest)
		return
	}
	pool, ok := workspaceCodexPool(p.policy.Load().engine)
	if !ok {
		http.Error(w, "no connected Codex account", http.StatusServiceUnavailable)
		return
	}
	if pin.Account == "" {
		pin.Account = pool.accounts[0].name
	}
	index := workspaceAccountIndex(pool.accounts, pin.Account)
	if index < 0 {
		http.Error(w, "Codex account is unavailable", http.StatusNotFound)
		return
	}
	data, err := json.Marshal(pin)
	if err != nil {
		http.Error(w, "cannot encode workspace credential", http.StatusInternalServerError)
		return
	}
	value := base64.RawURLEncoding.EncodeToString(data)
	w.Header().Set("Cache-Control", "no-store")
	writeAdminJSON(w, map[string]string{"account": pin.Account, "placeholder": workspaceCodexPrefix + value + "." + p.signWorkspacePin(value)}, "encode workspace credential")
}

func workspaceCodexPool(engine *SecretEngine) (resolvedSecret, bool) {
	if engine == nil {
		return resolvedSecret{}, false
	}
	pool := engine.byName[workspaceCodexSecret]
	return pool, len(pool.accounts) > 0 && pool.accounts[0].name != workspaceCodexSecret
}

func workspaceAccountIndex(accounts []resolvedAccount, name string) int {
	return slices.IndexFunc(accounts, func(account resolvedAccount) bool { return account.name == name })
}

func (p *Proxy) signWorkspacePin(value string) string {
	mac := hmac.New(sha256.New, p.workspaceKey)
	mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (p *Proxy) readWorkspacePin(header string) (workspacePin, bool) {
	raw := strings.TrimPrefix(header, "Bearer "+workspaceCodexPrefix)
	value, signature, ok := strings.Cut(raw, ".")
	var pin workspacePin
	if !ok || len(value) > 4096 || !hmac.Equal([]byte(signature), []byte(p.signWorkspacePin(value))) {
		return pin, false
	}
	data, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || json.Unmarshal(data, &pin) != nil {
		return pin, false
	}
	return pin, workspacePinID.MatchString(pin.Workspace) && pin.Account != ""
}

func (p *Proxy) roundTripWorkspaceCodex(fr forwardReq) (*http.Response, []injectedBinding, error) {
	pin, valid := p.readWorkspacePin(fr.req.Header.Get("Authorization"))
	pool, ok := workspaceCodexPool(fr.snap.engine)
	if !valid || !ok || !slices.Contains(fr.secrets, workspaceCodexSecret) {
		return workspaceCodexResponse(http.StatusUnauthorized, 0), nil, nil
	}
	index := workspaceAccountIndex(pool.accounts, pin.Account)
	if index < 0 {
		return workspaceCodexResponse(http.StatusUnauthorized, 0), nil, nil
	}
	pinned := pool.accounts[index]
	wait := p.pool.rateLimitWait(pool.name, pinned)
	candidates := p.workspaceCodexCandidates(pool, index, wait)
	if len(candidates) == 0 {
		return workspaceCodexResponse(http.StatusTooManyRequests, wait), nil, nil
	}
	fr.req = fr.req.Clone(fr.ctx)
	fr.req.Header.Set("Authorization", "Bearer "+pool.placeholder)
	if len(candidates) == 1 {
		body := io.Reader(http.NoBody)
		if fr.req.Body != nil {
			body = fr.req.Body
		}
		return p.roundTripOverflow(fr, fr.snap.engine, pool.name, candidates[0], body)
	}
	return p.roundTripCandidates(fr, pool.name, candidates)
}

func (p *Proxy) workspaceCodexCandidates(pool resolvedSecret, index int, wait time.Duration) []resolvedAccount {
	pinned := pool.accounts[index]
	var candidates []resolvedAccount
	if wait <= 0 {
		candidates = append(candidates, pinned)
	}
	if !pinned.allowFailover {
		return candidates
	}
	for i := range pool.accounts {
		account := pool.accounts[i]
		if i != index && !p.pool.isCooling(pool.name, account) {
			candidates = append(candidates, account)
		}
	}
	return candidates
}

func workspaceCodexResponse(status int, wait time.Duration) *http.Response {
	header := make(http.Header)
	if wait > 0 {
		header.Set("Retry-After", strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10))
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(http.StatusText(status)))}
}
