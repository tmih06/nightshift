package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

var repositoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var remoteName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

const remoteCommandTimeout = 130 * time.Second
const remoteExecTimeout = 135 * time.Second

type remoteHTTP struct {
	client *http.Client
	base   string
	token  string
}

type remoteRequest struct {
	method, path string
	body         any
	headers      map[string]string
	timeout      time.Duration
}

type remoteStatus struct {
	code  int
	retry string
}

func (s remoteStatus) Error() string {
	if s.retry != "" {
		return fmt.Sprintf("provider returned HTTP %d (retry after %s)", s.code, s.retry)
	}
	return fmt.Sprintf("provider returned HTTP %d", s.code)
}

func (c remoteHTTP) do(ctx context.Context, in remoteRequest, out any) (resultErr error) {
	timeout := in.timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := c.request(ctx, in)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("call sandbox provider: %w", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close sandbox provider response: %w", err))
		}
	}()
	if resp.StatusCode == http.StatusNotFound {
		return v1.ErrWorkspaceNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return remoteStatus{code: resp.StatusCode, retry: resp.Header.Get("Retry-After")}
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
			return fmt.Errorf("decode sandbox provider response: %w", err)
		}
	}
	return nil
}

func (c remoteHTTP) request(ctx context.Context, in remoteRequest) (*http.Request, error) {
	var payload io.Reader
	if in.body != nil {
		raw, err := json.Marshal(in.body)
		if err != nil {
			return nil, fmt.Errorf("encode sandbox provider request: %w", err)
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, in.method, c.base+in.path, payload)
	if err != nil {
		return nil, fmt.Errorf("build sandbox provider request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range in.headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

func providerHTTP(base, token string) remoteHTTP {
	return remoteHTTP{base: base, token: token, client: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func remotePath(prefix, id string) (string, error) {
	if !remoteName.MatchString(id) || id == "." || id == ".." {
		return "", v1.ErrInvalidWorkspace
	}
	return prefix + id, nil
}

func waitRemote(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for sandbox provider: %w", ctx.Err())
	}
}

func remoteAttach(lease Lease) (Endpoint, error) {
	if lease.State != stateReady {
		return Endpoint{}, v1.ErrWorkspaceNotReady
	}
	return Endpoint{Generation: lease.ExternalID}, nil
}

var ErrSuspendUnsupported = errors.New("sandbox provider does not support suspension")
