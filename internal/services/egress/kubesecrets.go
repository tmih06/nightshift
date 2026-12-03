package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// A SecretObjectSource reads the secret object's data fresh from the API
// server. Volume-mounted secrets lag a write by minutes on the kubelet's
// sync cycle, and every reload of the lagging copy re-publishes stale
// credentials to waiting sandboxes; the API object is current the moment the
// write lands.
type SecretObjectSource interface {
	// SecretData returns the object's decoded keys. A missing object is
	// empty data, not an error: its keys are gone.
	SecretData(ctx context.Context) (map[string][]byte, error)
}

const (
	serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	saTokenFile       = serviceAccountDir + "/token"
	saCAFile          = serviceAccountDir + "/ca.crt"
	saNamespaceFile   = serviceAccountDir + "/namespace"

	// egressSecretName is the Secret nightshift-auth publishes into the
	// proxy's namespace.
	egressSecretName     = "egress-secrets"
	workerLinkSecretName = "worker-link-tokens"
)

// kubeSecretSource is the in-cluster SecretObjectSource: it reads one Secret
// in the pod's own namespace as the pod's service account. No client-go; the
// read is one GET.
type kubeSecretSource struct {
	api       string // API server base URL, no trailing slash
	tokenFile string // service account token, reread each fetch as it rotates
	namespace string
	name      string
	hc        *http.Client
}

// NewInClusterSecretSource builds the source for the egress-secrets object in
// the pod's namespace.
func NewInClusterSecretSource() (SecretObjectSource, error) {
	return newInClusterSecretSource(egressSecretName, "")
}

// NewInClusterWorkerSecretSource builds the source for per-worker link tokens.
func NewInClusterWorkerSecretSource() (SecretObjectSource, error) {
	return newInClusterSecretSource(workerLinkSecretName, "nightshift")
}

func newInClusterSecretSource(name, namespaceOverride string) (SecretObjectSource, error) {
	if os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST is unset")
	}
	if _, err := os.Stat(saTokenFile); err != nil {
		return nil, fmt.Errorf("no service account token: %w", err)
	}
	ca, err := os.ReadFile(saCAFile)
	if err != nil {
		return nil, fmt.Errorf("read the cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("the cluster CA is not PEM")
	}
	ns, err := os.ReadFile(saNamespaceFile)
	if err != nil {
		return nil, fmt.Errorf("read the pod's namespace: %w", err)
	}
	namespace := strings.TrimSpace(string(ns))
	if namespaceOverride != "" {
		namespace = namespaceOverride
	}
	return &kubeSecretSource{
		api:       "https://kubernetes.default.svc",
		tokenFile: saTokenFile,
		namespace: namespace,
		name:      name,
		hc: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

// SecretData reads the secret object once. A 404 is empty data.
func (s *kubeSecretSource) SecretData(ctx context.Context) (map[string][]byte, error) {
	token, err := os.ReadFile(s.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read the service account token: %w", err)
	}
	path := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", s.api, s.namespace, s.name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read the secret object: %w", err)
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if cerr := resp.Body.Close(); rerr == nil {
		rerr = cerr
	}
	if rerr != nil {
		return nil, fmt.Errorf("read the secret object: %w", rerr)
	}
	if resp.StatusCode == http.StatusNotFound {
		return map[string][]byte{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read the secret object: HTTP %d", resp.StatusCode)
	}
	var obj struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("parse the secret object: %w", err)
	}
	out := make(map[string][]byte, len(obj.Data))
	for k, v := range obj.Data {
		decoded, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("decode key %s: %w", k, err)
		}
		out[k] = decoded
	}
	return out, nil
}
