package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"charm.land/log/v2"
)

// WorkerChange is a Worker version read from a Kubernetes watch or its initial snapshot.
type WorkerChange struct {
	Worker   Worker
	Deleted  bool
	Bookmark string
}

type workerWatchEvent struct {
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

const workerWatchQuery = "?watch=true&allowWatchBookmarks=true&timeoutSeconds=20&resourceVersion="

// WatchWorkerChanges sends an initial snapshot when after is empty, followed
// by each subsequent Kubernetes change. Resuming skips the snapshot.
func (c *KubeClient) WatchWorkerChanges(ctx context.Context, after string, send func(WorkerChange) error) error {
	if after == "" {
		var err error
		after, err = c.sendWorkerSnapshot(ctx, send)
		if err != nil {
			return err
		}
	}
	for ctx.Err() == nil {
		path := workerAPIPath + workerWatchQuery + url.QueryEscape(after)
		var err error
		after, err = c.watchWorkerBatch(ctx, path, after, send)
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *KubeClient) sendWorkerSnapshot(ctx context.Context, send func(WorkerChange) error) (string, error) {
	items, cursor, err := c.workerSnapshot(ctx)
	if err != nil {
		return "", err
	}
	if cursor == "" {
		return "", errors.New("worker snapshot has no resourceVersion")
	}
	items = slices.Clone(items)
	// Sort numeric versions without assuming a fixed width or integer size.
	slices.SortFunc(items, func(a, b Worker) int {
		x, y := a.Metadata.ResourceVersion, b.Metadata.ResourceVersion
		if len(x) != len(y) {
			return len(x) - len(y)
		}
		return strings.Compare(x, y)
	})
	for i := range items {
		if err := send(WorkerChange{Worker: items[i]}); err != nil {
			return "", err
		}
	}
	return cursor, send(WorkerChange{Bookmark: cursor})
}

func (c *KubeClient) watchWorkerBatch(ctx context.Context, path, after string, send func(WorkerChange) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, runCallTimeout)
	defer cancel()
	if c.api == nil {
		return watchWorkersKubectl(ctx, path, after, send)
	}
	resp, err := c.api.open(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return after, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Debug("close worker watch", "err", err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIReply))
		if err != nil {
			return after, fmt.Errorf("read worker watch status: %w", err)
		}
		return after, newStatusError("watch workers", resp.StatusCode, raw)
	}
	return scanWorkerWatch(resp.Body, after, send)
}

func watchWorkersKubectl(ctx context.Context, path, after string, send func(WorkerChange) error) (string, error) {
	cmd := command(ctx, Namespace, []string{kubectlGet, "--raw", path})
	out, err := cmd.StdoutPipe()
	if err != nil {
		return after, fmt.Errorf("open kubectl worker watch: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return after, fmt.Errorf("start kubectl worker watch: %w", err)
	}
	next, scanErr := scanWorkerWatch(out, after, send)
	if scanErr != nil {
		if err := cmd.Process.Kill(); err != nil {
			log.Debug("stop kubectl worker watch", "err", err)
		}
	}
	waitErr := cmd.Wait()
	if scanErr != nil {
		return next, scanErr
	}
	if waitErr != nil {
		return next, fmt.Errorf("kubectl worker watch: %w", waitErr)
	}
	return next, nil
}

func scanWorkerWatch(src io.Reader, after string, send func(WorkerChange) error) (string, error) {
	scan := bufio.NewScanner(src)
	scan.Buffer(nil, maxAPIReply)
	for scan.Scan() {
		next, err := readWorkerChange(scan.Bytes(), send)
		if err != nil {
			return after, err
		}
		after = next
	}
	if err := scan.Err(); err != nil {
		return after, fmt.Errorf("read worker watch: %w", err)
	}
	return after, nil
}

func readWorkerChange(raw []byte, send func(WorkerChange) error) (string, error) {
	var event workerWatchEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return "", fmt.Errorf("decode worker watch event: %w", err)
	}
	if event.Type == "ERROR" {
		var status struct {
			Code int `json:"code"`
		}
		if err := json.Unmarshal(event.Object, &status); err != nil {
			return "", fmt.Errorf("decode worker watch problem: %w", err)
		}
		return "", newStatusError("watch workers", status.Code, event.Object)
	}
	w, err := decodeWorker("watch event", event.Object)
	if err != nil {
		return "", err
	}
	if w.Metadata.ResourceVersion == "" {
		return "", errors.New("worker watch event has no resourceVersion")
	}
	change := WorkerChange{Worker: w, Deleted: event.Type == "DELETED"}
	if event.Type == "BOOKMARK" {
		change = WorkerChange{Bookmark: w.Metadata.ResourceVersion}
	}
	return w.Metadata.ResourceVersion, send(change)
}
