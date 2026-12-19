package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const sandboxAccountSecret = "nightshift-sandbox-accounts"
const sandboxSecretDataField = "data"

var sandboxAccountKind = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
var sandboxAccountID = regexp.MustCompile(`^[a-f0-9]{24}$`)

type sandboxAccountData struct {
	v1.SandboxAccount
	Credential string `json:"credential"`
}

type SandboxAccounts struct {
	RemoteUsage func(context.Context, string) (v1.SandboxAccountUsage, error)
}

func SandboxAccountCredential(ctx context.Context, id string) (kind, credential string, err error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	data, err := sandboxAccountSettings(ctx)
	if err != nil {
		return "", "", err
	}
	raw, ok := data[id]
	if !ok {
		return "", "", v1.ErrSandboxAccountNotFound
	}
	var account sandboxAccountData
	if err := json.Unmarshal(raw, &account); err != nil || account.ID != id || account.Credential == "" {
		return "", "", errors.New("cannot decode sandbox provider credential")
	}
	return account.Provider, account.Credential, nil
}

func sandboxAccountSettings(ctx context.Context) (map[string][]byte, error) {
	var secret struct{ Data map[string][]byte }
	raw, err := Kubectl(ctx, Namespace, "get", "secret", sandboxAccountSecret, "-o", kubectlJSON)
	if err != nil {
		return nil, errors.New("cannot read the sandbox provider account secret")
	}
	if err := json.Unmarshal(raw, &secret); err != nil {
		return nil, errors.New("cannot decode the sandbox provider account secret")
	}
	return secret.Data, nil
}

func (SandboxAccounts) SandboxAccounts(ctx context.Context) ([]v1.SandboxAccount, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	data, err := sandboxAccountSettings(ctx)
	if err != nil {
		return nil, err
	}
	out := []v1.SandboxAccount{{ID: LocalSandboxAccount, Provider: kubernetesProvider, Name: "Local Kubernetes"}}
	for id, raw := range data {
		var meta v1.SandboxAccount
		if err := json.Unmarshal(raw, &meta); err != nil || meta.ID != id {
			return nil, errors.New("cannot decode sandbox provider account metadata")
		}
		out = append(out, meta)
	}
	slices.SortFunc(out, func(a, b v1.SandboxAccount) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (SandboxAccounts) AddSandboxAccount(ctx context.Context, req v1.SandboxAccountRequest) (v1.SandboxAccount, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	req.Name = strings.TrimSpace(req.Name)
	if !sandboxAccountKind.MatchString(req.Provider) || req.Provider == kubernetesProvider ||
		req.Name == "" || len(req.Name) > 120 || strings.TrimSpace(req.Credential) == "" || len(req.Credential) > 16384 ||
		req.Policy.MaxConcurrent < 0 || (req.Policy.MonthlyBudgetUSD != nil && *req.Policy.MonthlyBudgetUSD < 0) {
		return v1.SandboxAccount{}, v1.ErrInvalidSandboxAccount
	}
	var rawID [12]byte
	rand.Read(rawID[:])
	meta := v1.SandboxAccount{ID: hex.EncodeToString(rawID[:]), Provider: req.Provider, Name: req.Name, Policy: req.Policy}
	raw, err := json.Marshal(sandboxAccountData{SandboxAccount: meta, Credential: req.Credential})
	if err != nil {
		return v1.SandboxAccount{}, errors.New("cannot encode sandbox provider account")
	}
	if err := patchSandboxAccount(ctx, meta.ID, raw); err != nil {
		return v1.SandboxAccount{}, err
	}
	return meta, nil
}

func (SandboxAccounts) RemoveSandboxAccount(ctx context.Context, id string) error {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	if id == LocalSandboxAccount {
		return v1.ErrInvalidSandboxAccount
	}
	if !sandboxAccountID.MatchString(id) {
		return v1.ErrSandboxAccountNotFound
	}
	return patchSandboxAccount(ctx, id, nil)
}

func patchSandboxAccount(ctx context.Context, id string, data []byte) error {
	raw, err := json.Marshal(map[string]any{sandboxSecretDataField: map[string][]byte{id: data}})
	if err != nil {
		return fmt.Errorf("encode provider account patch: %w", err)
	}
	if _, err := KubectlInput(ctx, Namespace, raw, patchVerb, "secret", sandboxAccountSecret, "--type=merge", patchFile); err != nil {
		return errors.New("cannot update the sandbox provider account secret")
	}
	return nil
}

func (a SandboxAccounts) SandboxAccountUsage(ctx context.Context, id string) (v1.SandboxAccountUsage, error) {
	items, err := a.SandboxAccounts(ctx)
	if err != nil {
		return v1.SandboxAccountUsage{}, err
	}
	for _, item := range items {
		if item.ID == id {
			if id == LocalSandboxAccount {
				return NewWorkspaceProvider().Usage(ctx, id)
			}
			if a.RemoteUsage != nil {
				return a.RemoteUsage(ctx, id)
			}
			return v1.SandboxAccountUsage{Meters: []v1.SandboxMeter{}}, nil
		}
	}
	return v1.SandboxAccountUsage{}, v1.ErrSandboxAccountNotFound
}
