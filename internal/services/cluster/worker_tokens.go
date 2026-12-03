package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	// WorkerLinkSecretName holds one link token per worker, keyed by the
	// worker's name, which is how the egress proxy reads it. k8s/egress.yaml
	// creates it empty.
	WorkerLinkSecretName = "worker-link-tokens"
	workerLinkSecretPath = "/api/v1/namespaces/" + Namespace + "/secrets/" + WorkerLinkSecretName

	metadataField = "metadata"
	patchVerb     = "patch"
	patchFile     = "--patch-file=/dev/stdin"
)

type workerLinkSecret struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	} `json:"metadata"`
	Data map[string][]byte `json:"data"`
}

// GetWorkerLinkToken reads one worker's bearer token.
func (c *KubeClient) GetWorkerLinkToken(ctx context.Context, worker string) (string, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	secret, err := c.getWorkerLinkSecret(ctx)
	if err != nil {
		return "", err
	}
	if token := string(secret.Data[worker]); token != "" {
		return token, nil
	}
	return "", errors.New("(NotFound)")
}

// EnsureWorkerLinkToken creates a worker's token once and returns the existing
// one on retries.
func (c *KubeClient) EnsureWorkerLinkToken(ctx context.Context, worker string) (string, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	var err error
	for range 3 {
		var secret workerLinkSecret
		if secret, err = c.getWorkerLinkSecret(ctx); err != nil {
			return "", err
		}
		if token := string(secret.Data[worker]); token != "" {
			return token, nil
		}
		var raw [32]byte
		if _, err = rand.Read(raw[:]); err != nil {
			return "", fmt.Errorf("generate worker link token: %w", err)
		}
		token := hex.EncodeToString(raw[:])
		// The resourceVersion makes two writers converge on one token.
		err = c.patchWorkerLinkSecret(ctx, map[string]any{
			metadataField: map[string]string{"resourceVersion": secret.Metadata.ResourceVersion},
			"data":        map[string][]byte{worker: []byte(token)},
		})
		if err == nil {
			return token, nil
		}
		if !IsConflict(err) {
			break
		}
	}
	return "", err
}

// DeleteWorkerLinkToken removes the token of a deleted worker.
func (c *KubeClient) DeleteWorkerLinkToken(ctx context.Context, worker string) error {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	// A null in a merge patch removes the key.
	return c.patchWorkerLinkSecret(ctx, map[string]any{"data": map[string]any{worker: nil}})
}

func (c *KubeClient) getWorkerLinkSecret(ctx context.Context) (workerLinkSecret, error) {
	var secret workerLinkSecret
	raw, err := c.fetchWorkerLinkSecret(ctx)
	if err != nil {
		return secret, err
	}
	if err := json.Unmarshal(raw, &secret); err != nil {
		return secret, fmt.Errorf("parse worker link tokens: %w", err)
	}
	return secret, nil
}

func (c *KubeClient) fetchWorkerLinkSecret(ctx context.Context) ([]byte, error) {
	if c.api == nil {
		return kubectlIn(ctx, Namespace, nil, []string{kubectlGet, "secret", WorkerLinkSecretName, "-o", kubectlJSON})
	}
	status, raw, err := c.api.request(ctx, http.MethodGet, workerLinkSecretPath, "", nil)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, newStatusError("get worker link tokens", status, raw)
	}
	return raw, nil
}

func (c *KubeClient) patchWorkerLinkSecret(ctx context.Context, patch map[string]any) error {
	if c.api == nil {
		payload, err := json.Marshal(patch)
		if err != nil {
			return fmt.Errorf("encode worker link token patch: %w", err)
		}
		_, err = kubectlIn(ctx, Namespace, payload, []string{
			patchVerb, "secret", WorkerLinkSecretName, "--type=merge", patchFile, "-o", kubectlJSON,
		})
		return err
	}
	status, raw, err := c.api.request(ctx, http.MethodPatch, workerLinkSecretPath, contentTypeMerge, patch)
	if err != nil {
		return err
	}
	if status >= 300 {
		return newStatusError("patch worker link tokens", status, raw)
	}
	return nil
}
