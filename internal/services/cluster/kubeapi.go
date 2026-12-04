package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"golang.org/x/sync/singleflight"
)

const (
	kubeAPIServer     = "https://kubernetes.default.svc"
	serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

	contentTypeJSON      = "application/json"
	contentTypeMerge     = "application/merge-patch+json"
	contentTypeJSONPatch = "application/json-patch+json"

	kubectlGet    = "get"
	kubectlCreate = "create"
	kubectlJSON   = "json"

	maxAPIReply = 4 << 20
)

// KubeClient talks directly to the in-cluster Kubernetes API over HTTPS when
// running in-cluster, and falls back to kubectl for out-of-cluster development.
type KubeClient struct {
	api     *kubeAPI
	listing singleflight.Group
}

// NewKubeClient returns a KubeClient configured for the current environment.
func NewKubeClient() *KubeClient {
	if KubeContext() != InCluster || os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return &KubeClient{}
	}
	api, err := newInClusterAPI()
	if err != nil {
		return &KubeClient{}
	}
	return &KubeClient{api: api}
}

type kubeAPI struct {
	baseURL   string
	hc        *http.Client
	readToken func() ([]byte, error)
}

func newInClusterAPI() (*kubeAPI, error) {
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("cluster CA is not valid PEM")
	}
	return &kubeAPI{
		baseURL: kubeAPIServer,
		hc: &http.Client{
			Timeout: runCallTimeout,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			},
		},
		readToken: func() ([]byte, error) {
			raw, err := os.ReadFile(serviceAccountDir + "/token")
			if err != nil {
				return nil, fmt.Errorf("read service account token: %w", err)
			}
			return raw, nil
		},
	}, nil
}

func (a *kubeAPI) request(ctx context.Context, method, path, contentType string, body any) (status int, reply []byte, err error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("encode %s: %w", path, err)
		}
		rd = bytes.NewReader(raw)
	}
	resp, err := a.open(ctx, method, path, contentType, rd)
	if err != nil {
		return 0, nil, err
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxAPIReply+1))
	if cerr := resp.Body.Close(); rerr == nil {
		rerr = cerr
	}
	if rerr != nil {
		return 0, nil, fmt.Errorf("read %s %s: %w", method, path, rerr)
	}
	if len(raw) > maxAPIReply {
		return 0, nil, fmt.Errorf("response from %s exceeds %d bytes", path, maxAPIReply)
	}
	return resp.StatusCode, raw, nil
}

func (a *kubeAPI) open(ctx context.Context, method, path, contentType string, rd io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, rd)
	if err != nil {
		return nil, fmt.Errorf("build %s %s: %w", method, path, err)
	}
	token, err := a.readToken()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", contentTypeJSON)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	return resp, nil
}

// statusError carries an HTTP error returned by the Kubernetes API server.
type statusError struct {
	what    string
	status  int
	message string
}

func (e *statusError) Error() string {
	if e.message != "" {
		return fmt.Sprintf("%s: %s (HTTP %d)", e.what, e.message, e.status)
	}
	return fmt.Sprintf("%s: HTTP %d", e.what, e.status)
}

func newStatusError(what string, status int, raw []byte) error {
	var st struct {
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(raw, &st) == nil {
		msg = st.Message
	}
	return &statusError{what: what, status: status, message: msg}
}

// IsNotFound reports whether err represents a missing Kubernetes resource.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.status == http.StatusNotFound
	}
	return strings.Contains(err.Error(), "(NotFound)")
}

// IsConflict reports whether err represents an optimistic concurrency conflict
// or an AlreadyExists collision.
func IsConflict(err error) bool {
	if err == nil {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.status == http.StatusConflict
	}
	msg := err.Error()
	return strings.Contains(msg, "(Conflict)") || strings.Contains(msg, "(AlreadyExists)")
}

func boundedCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, runCallTimeout)
}
