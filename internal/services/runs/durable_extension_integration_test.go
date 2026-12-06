//go:build linux

package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

func TestNightshiftDurableExtension(t *testing.T) {
	binary, configured := os.LookupEnv("NIGHTSHIFT_DURABLE_WORKER_BINARY")
	if !configured {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	manager, clusterFixture := linkedController(t, cluster.WorkerStatus{State: v1.RunWorking})
	row, err := clusterFixture.store.Get(ctx, linkWorkerID)
	if err != nil {
		t.Fatal(err)
	}
	manager.transcripts.log(linkWorkerID, row.Metadata.UID)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req v1.LinkRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Problem() != "" {
			http.Error(w, "bad link request", http.StatusBadRequest)
			return
		}
		reply, authorized, err := manager.Link(r.Context(), linkWorkerID, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), req)
		if err != nil || !authorized {
			http.Error(w, "link failed", http.StatusInternalServerError)
			return
		}
		if err := json.NewEncoder(w).Encode(reply); err != nil && r.Context().Err() == nil {
			t.Error(err)
		}
	}))
	defer controller.Close()
	var rounds atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var responseErr error
		switch rounds.Add(1) {
		case 1:
			responseErr = workerModelResponse(w, "update_progress", `{"criteria":["answer received"],"completedWork":[],"currentStep":"decide schema","constraints":[],"decisions":[],"blockers":[],"nextAction":"ask the lead"}`)
		case 2:
			responseErr = workerModelResponse(w, "ask_lead", `{"question":"Use the existing table?"}`)
		default:
			if strings.Count(string(raw), "Reuse it once.") != 1 || !strings.Contains(string(raw), "Use the existing table?") {
				t.Error("the resumed model context did not contain the question and one answer")
			}
			responseErr = workerModelResponse(w, "", "Kept the table.")
		}
		if responseErr != nil && r.Context().Err() == nil {
			t.Error(responseErr)
		}
	}))
	defer model.Close()

	home := t.TempDir()
	dir := filepath.Join(home, ".nightshift")
	workspace := t.TempDir()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeWorkerFixture(t, filepath.Join(dir, "prompt"), "Choose a schema.")
	writeWorkerFixture(t, filepath.Join(dir, "models.json"), fmt.Sprintf(`{"providers":{"desk":{"api":"openai-completions","baseUrl":%q,"apiKey":"fixture-key","models":[{"id":"fixture","name":"fixture","contextWindow":128000,"maxTokens":1024}]}}}`, model.URL+"/v1"))
	writeWorkerFixture(t, filepath.Join(dir, "run.sh"), residentAgentScript(residentLaunchSpec{
		worker: ompigWorker(t), dir: workspace, id: linkWorkerID, model: "desk/fixture",
		linkURL: controller.URL, linkPlaceholder: linkToken,
	}))
	initWorkerGit(t, ctx, workspace)
	env := append(os.Environ(), "HOME="+home, "PIG_HOME="+home, "PI_OFFLINE=1", "NO_PROXY=127.0.0.1", "OMPIG_SLIM_CODING_AGENT_DIR="+dir, "PATH="+filepath.Dir(binary)+":"+os.Getenv("PATH"))
	start := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, "bash", "-c", `exec bash "$HOME/.nightshift/run.sh"`)
		cmd.Env = env
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState != nil {
				return
			}
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Error(err)
			}
			var exit *exec.ExitError
			if err := cmd.Wait(); err != nil && !errors.As(err, &exit) {
				t.Error(err)
			}
		})
		return cmd
	}
	worker := start()
	question := waitForWorkerLink(t, ctx, clusterFixture, func(s cluster.WorkerStatus) bool { return s.Question != "" })
	if question.Question != "Use the existing table?" || question.Progress == nil || question.Progress.Revision != 1 || question.Branch != "verify" || !strings.Contains(question.DiffStat, "tracked.txt") {
		t.Fatalf("question status = %+v", question)
	}
	if err := syscall.Kill(-worker.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := worker.Wait(); err == nil {
		t.Fatal("worker did not die")
	}
	worker = start()
	waitForWorkerLink(t, ctx, clusterFixture, func(s cluster.WorkerStatus) bool {
		return s.LinkSeenAt != nil && question.LinkSeenAt != nil && s.LinkSeenAt.After(*question.LinkSeenAt)
	})
	for range 2 {
		message, err := manager.Message(linkWorkerID, v1.RunMessageRequest{ID: "answer", Text: "Reuse it once."})
		if err != nil || message.Seq != 1 {
			t.Fatalf("queue answer = %+v, %v", message, err)
		}
	}
	result := waitForWorkerLink(t, ctx, clusterFixture, func(s cluster.WorkerStatus) bool {
		return s.State == v1.RunWaiting && s.Report == "Kept the table." && s.EventsOffset > question.EventsOffset
	})
	if result.Question != "" || result.DeliveredSeq != 1 || rounds.Load() != 3 || result.Progress == nil || result.Progress.Revision != 1 {
		t.Fatalf("answered status = %+v, model rounds %d", result, rounds.Load())
	}
	transcript, err := manager.Transcript(ctx, linkWorkerID, v1.TranscriptQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var answers int
	for _, event := range transcript.Events {
		if event.Type == "input" && event.Content == "Reuse it once." {
			answers++
		}
	}
	if answers != 1 || transcript.Next != result.EventsOffset {
		t.Fatalf("transcript has %d answers and byte cursor %d, want 1 and %d", answers, transcript.Next, result.EventsOffset)
	}
	row, err = clusterFixture.store.Get(ctx, linkWorkerID)
	if err != nil {
		t.Fatal(err)
	}
	row.Status.State = v1.RunDone
	if _, err := clusterFixture.store.UpdateStatus(ctx, linkWorkerID, "", row.Status); err != nil {
		t.Fatal(err)
	}
	if err := worker.Wait(); err != nil {
		t.Fatalf("worker stop: %v", err)
	}
	t.Log("Nightshift worker asked, reconnected, admitted one answer, uploaded progress and transcript, and stopped")
}

func writeWorkerFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func initWorkerGit(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	writeWorkerFixture(t, filepath.Join(dir, "tracked.txt"), "original\n")
	command := exec.CommandContext(ctx, "bash", "-c", `git init -b verify && git add tracked.txt && git -c user.name=Fixture -c user.email=fixture@example.test commit -m fixture`)
	command.Dir = dir
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("initialize Git fixture: %v\n%s", err, output)
	}
	writeWorkerFixture(t, filepath.Join(dir, "tracked.txt"), "changed\n")
}

func waitForWorkerLink(t *testing.T, ctx context.Context, c *fakeResidentCluster, predicate func(cluster.WorkerStatus) bool) cluster.WorkerStatus {
	t.Helper()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		row, err := c.store.Get(ctx, linkWorkerID)
		if err != nil {
			t.Fatal(err)
		}
		status := row.Status
		if predicate(status) {
			return status
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for the worker link: %+v", status)
		case <-tick.C:
		}
	}
}

func workerModelResponse(w http.ResponseWriter, tool, text string) error {
	delta := map[string]any{"role": "assistant", "content": text}
	finish := "stop"
	if tool != "" {
		delta = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "fixture-call", "type": "function", "function": map[string]string{"name": tool, "arguments": text}}}}
		finish = "tool_calls"
	}
	chunk, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}})
	if err != nil {
		return fmt.Errorf("encode model fixture: %w", err)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if _, err := fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", chunk, finish); err != nil {
		return fmt.Errorf("write model fixture: %w", err)
	}
	return nil
}
