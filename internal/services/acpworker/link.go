package acpworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const (
	// maxEventBytes and maxEventLine bound one request's events and one line.
	maxEventBytes = 768 << 10
	maxEventLine  = 256 << 10
	cutText       = 64 << 10
	// requestTimeout outlasts the controller's hold on a request with news.
	requestTimeout = 90 * time.Second
	linkPoll       = 500 * time.Millisecond
	backoffStart   = time.Second
	backoffMax     = 30 * time.Second
	finalUpload    = 3 * time.Second
	gitTimeout     = 10 * time.Second
	gitEvery       = 5 * time.Second
)

// ErrUnauthorized ends a link whose token the controller does not accept.
var ErrUnauthorized = errors.New("the controller does not accept the link token")

// LinkOptions connect a conversation to its controller.
type LinkOptions struct {
	StateDir  string
	URL       string
	TokenFile string
	// Client carries the requests. It follows no redirect and honors the
	// proxy environment; nil gets one.
	Client *http.Client
	Stderr io.Writer
}

// linker is one link.
type linker struct {
	o     LinkOptions
	store *Store
	// sent is where the controller has the events file up to; -1 until it
	// has said so.
	acked int64
	after int64
	// gitAt, branch, and diff are the clone's, read now and then.
	gitAt  time.Time
	branch string
	diff   *string
}

// RunLink moves the lead's messages into the control file and the committed
// events out to the controller, until the context ends or the controller
// stops it. On the way out it uploads what is left.
func RunLink(ctx context.Context, o LinkOptions) error {
	store, err := OpenStore(o.StateDir)
	if err != nil {
		return err
	}
	if !store.HasJob() {
		return errors.New("there is no conversation in " + o.StateDir)
	}
	if o.Client == nil {
		o.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	l := &linker{o: o, store: store, acked: -1}
	l.after = controlSeq(store.Job().ControlFile)
	backoff := backoffStart
	for ctx.Err() == nil {
		stop, err := l.round(ctx)
		switch {
		case errors.Is(err, ErrUnauthorized):
			return err
		case err != nil && ctx.Err() == nil:
			note(o.Stderr, "acpworker link: %v", err)
			if !sleep(ctx, backoff) {
				break
			}
			backoff = min(backoff*2, backoffMax)
			continue
		}
		backoff = backoffStart
		if stop {
			break
		}
	}
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalUpload)
	defer cancel()
	if _, err := l.round(final); err != nil {
		note(o.Stderr, "acpworker link: the last upload failed: %v", err)
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// round is one request: the news up, the lead's messages down.
func (l *linker) round(ctx context.Context) (stop bool, err error) {
	job := l.store.Job()
	events, from, end := readEvents(job.EventsFile, l.acked)
	req := v1.LinkRequest{After: l.after, Events: events, Status: l.status(ctx)}
	if len(events) > 0 {
		req.From = &from
	}
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var wg sync.WaitGroup
	var abandoned atomic.Bool
	if len(events) == 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.abandonOnNews(reqCtx, func() { abandoned.Store(true); cancel() }, job.EventsFile, end)
		}()
	}
	resp, err := l.post(reqCtx, req)
	cancel()
	wg.Wait()
	if err != nil {
		if abandoned.Load() && ctx.Err() == nil {
			return false, nil // abandoned for news: go again at once
		}
		return false, err
	}
	l.acked = max(l.acked, resp.AckedOffset)
	if err := l.deliver(job.ControlFile, resp); err != nil {
		return false, err
	}
	return resp.Stop, nil
}

// abandonOnNews cancels a held request when the events file or the state has
// something the controller has not seen, so the news goes up now.
func (l *linker) abandonOnNews(ctx context.Context, abandon func(), events string, seen int64) {
	state := filepath.Join(l.o.StateDir, stateFile)
	last := mtime(state)
	tick := time.NewTicker(linkPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if fileSize(events) > seen || mtime(state) != last {
				abandon()
				return
			}
		}
	}
}

func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

func mtime(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

func (l *linker) post(ctx context.Context, req v1.LinkRequest) (out v1.LinkResponse, err error) {
	token, err := readFile(l.o.TokenFile)
	if err != nil {
		return v1.LinkResponse{}, fmt.Errorf("read the link token: %w", err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return v1.LinkResponse{}, fmt.Errorf("encode the link request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, l.o.URL, bytes.NewReader(body))
	if err != nil {
		return v1.LinkResponse{}, fmt.Errorf("make the link request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	httpReq.Header.Set("Content-Type", "application/json")
	res, err := l.o.Client.Do(httpReq)
	if err != nil {
		return v1.LinkResponse{}, fmt.Errorf("reach the controller: %w", err)
	}
	defer func() { err = errors.Join(err, res.Body.Close()) }()
	if res.StatusCode == http.StatusUnauthorized {
		return v1.LinkResponse{}, ErrUnauthorized
	}
	if res.StatusCode != http.StatusOK {
		return v1.LinkResponse{}, fmt.Errorf("the controller answered %s", res.Status)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&out); err != nil {
		return v1.LinkResponse{}, fmt.Errorf("read the controller's answer: %w", err)
	}
	return out, nil
}

// deliver appends the lead's messages, and a stop, to the control file and
// syncs it before the link counts them as taken.
func (l *linker) deliver(path string, resp v1.LinkResponse) (err error) {
	var lines []byte
	next := l.after
	for _, m := range resp.Messages {
		if m.Seq <= l.after {
			continue
		}
		line, err := json.Marshal(map[string]any{"seq": m.Seq, "id": m.ID, keyText: m.Text})
		if err != nil {
			return fmt.Errorf("encode a message: %w", err)
		}
		lines = append(append(lines, line...), '\n')
		next = max(next, m.Seq)
	}
	if resp.Stop && !controlHasStop(path) {
		lines = append(lines, []byte("{\"stop\":true}\n")...)
	}
	if len(lines) == 0 {
		return nil
	}
	f, err := openFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE)
	if err != nil {
		return fmt.Errorf("open the control file: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := f.Write(lines); err != nil {
		return fmt.Errorf("write the control file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync the control file: %w", err)
	}
	l.after = next
	return nil
}

// status is the receipt, with what the clone looks like.
func (l *linker) status(ctx context.Context) map[string]any {
	out := l.store.reload().Receipt()
	if time.Since(l.gitAt) > gitEvery {
		l.gitAt = time.Now()
		l.branch, l.diff = cloneState(ctx, l.store.Job().Cwd)
	}
	out["branch"] = l.branch
	out["diffStat"] = l.diff
	return out
}

// cloneState is the branch the clone is on and its diff against the base.
func cloneState(parent context.Context, dir string) (branch string, diff *string) {
	ctx, cancel := context.WithTimeout(parent, gitTimeout)
	defer cancel()
	branchCmd := exec.CommandContext(ctx, "git", "rev-parse", "--abbrev-ref", "HEAD")
	branchCmd.Dir = dir
	raw, err := branchCmd.Output()
	if err != nil {
		return "", nil
	}
	branch = strings.TrimSpace(string(raw))
	diffCmd := exec.CommandContext(ctx, "git", "diff", "--stat")
	diffCmd.Dir = dir
	raw, err = diffCmd.Output()
	if err != nil {
		return branch, nil
	}
	stat := strings.TrimSpace(string(raw))
	return branch, &stat
}

// readEvents is the whole event lines after from, as the link sends them, and
// where the first begins and the last ends. A from below zero is not yet known
// to the controller, and sends none.
func readEvents(path string, from int64) (events []v1.WorkerEvent, start, end int64) {
	if from < 0 {
		return nil, 0, fileSize(path)
	}
	data, from, err := readTail(path, from, 4*maxEventBytes)
	if err != nil {
		return nil, from, from
	}
	offset, size := from, 0
	for len(events) < v1.MaxLinkEvents {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			break
		}
		line := data[:nl]
		if size+len(line) > maxEventBytes && len(events) > 0 {
			break
		}
		offset += int64(nl) + 1
		size += len(line)
		data = data[nl+1:]
		var e v1.WorkerEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		e.Offset = offset
		events = append(events, fit(e, len(line)))
	}
	return events, from, offset
}

// fit cuts an event too long to send, and says so.
func fit(e v1.WorkerEvent, size int) v1.WorkerEvent {
	if size <= maxEventLine {
		return e
	}
	e.Input, e.Truncated = nil, true
	e.Content, e.Output = cut(e.Content), cut(e.Output)
	return e
}

func cut(s string) string {
	if len(s) > cutText {
		return strings.ToValidUTF8(s[:cutText], "")
	}
	return s
}

// controlSeq is the highest seq the control file holds.
func controlSeq(path string) int64 {
	raw, err := readFile(path)
	if err != nil {
		return 0
	}
	var top int64
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		var m struct {
			Seq int64 `json:"seq"`
		}
		if json.Unmarshal(line, &m) == nil {
			top = max(top, m.Seq)
		}
	}
	return top
}

func controlHasStop(path string) bool {
	raw, err := readFile(path)
	return err == nil && bytes.Contains(raw, []byte(`"stop":true`))
}
