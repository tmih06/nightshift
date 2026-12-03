package runs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

// A volume cloned before resident workers kept their workdesk on it gets the
// state directory before a sandbox mounts it.
func TestAClonedVolumeGetsItsStateDirBeforeAResidentSandbox(t *testing.T) {
	for _, upgrade := range []struct {
		name, mounted string
		want          []string
	}{
		{name: "no sandbox", want: []string{"job mkdir -p state", "sandbox"}},
		{name: "a sandbox holds the volume", mounted: "sbx-old", want: nil},
	} {
		t.Run(upgrade.name, func(t *testing.T) { setUpClonedVolume(t, upgrade.mounted, upgrade.want) })
	}
}

// setUpClonedVolume sets up a resident worker on a volume cloned already, which
// the sandbox mounted holds, and checks what was done until it was working.
func setUpClonedVolume(t *testing.T, mounted string, want []string) {
	t.Helper()
	c := newFakeResidentCluster()
	var mu sync.Mutex
	var did []string
	note := func(step string) {
		mu.Lock()
		did = append(did, step)
		mu.Unlock()
	}
	ops := c.ops("upgrade", nil)
	create := ops.CreateSandbox
	ops.Clone = func(_, _, script string, _ time.Duration, _ func(string)) error {
		note("job " + script)
		return nil
	}
	ops.CreateSandbox = func(template string, pod map[string]any, id, dir string) (string, error) {
		note("sandbox")
		return create(template, pod, id, dir)
	}
	m := NewManager(ops)
	m.poll = 5 * time.Millisecond
	t.Cleanup(func() { m.Close(context.Background()) })

	req := residentReq("lead-1", "upgraded")
	id := workerName(req.Parent, req.Name)
	c.volumes[id], c.cloned[id] = true, true
	if mounted != "" {
		c.sandboxes[id] = mounted
	}
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.Resume()

	deadline := time.Now().Add(5 * time.Second)
	for {
		w, err := c.store.Get(t.Context(), id)
		if err == nil && w.Status.State == v1.RunWorking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker never started: %+v, %v", w.Status, err)
		}
		pause(context.Background(), 5*time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(did, want) {
		t.Errorf("did %q, want %q", did, want)
	}
}

// A launch that did not start leaves no run script, so the status does not call
// it running and the controller launches it again.
func TestAFailedLaunchStaysRetryable(t *testing.T) {
	for hc, started := range map[string]bool{"true": true, "false": false} {
		home, bin := t.TempDir(), t.TempDir()
		stand, err := exec.LookPath(hc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(stand, filepath.Join(bin, "hc")); err != nil {
			t.Fatal(err)
		}
		words := launchCommand("#!/usr/bin/env bash\n", home)
		for i := range words {
			words[i] = checkout.Quote(words[i])
		}
		env := append(os.Environ(), "HOME="+home, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		_, runErr := shell(t.Context(), "echo the prompt | "+strings.Join(words, " "), env)
		_, statErr := os.Stat(filepath.Join(home, ".nightshift", scriptFile))
		if (runErr == nil) != started || (statErr == nil) != started {
			t.Errorf("hc = %s: launch = %v, run script: %v", hc, runErr, statErr)
		}
	}
}

func TestAnUnreadableEventsFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	script := eventsScript(1, 100, checkout.Quote(dir))
	if out, err := shell(t.Context(), script, nil); err != nil || len(out) != 0 {
		t.Fatalf("no events file: %q, %v", out, err)
	}
	path := filepath.Join(dir, eventsName)
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := shell(t.Context(), script, nil); err != nil || string(out) != "{}\n" {
		t.Fatalf("a readable events file: %q, %v", out, err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if out, err := shell(t.Context(), script, nil); err == nil {
		t.Errorf("an unreadable events file read as %q", out)
	}
}

// A read that fails partway must not pass for the end of the file, so the
// reading command's own status is the script's.
func TestAFailedReadOfTheEventsFileIsAnError(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, eventsName), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	for _, reader := range []string{"tail", "dd"} {
		if err := os.Symlink(broken, filepath.Join(bin, reader)); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := shell(t.Context(), eventsScript(1, 100, checkout.Quote(dir)), env); err == nil {
		t.Errorf("a failed read passed for %q", out)
	}
}

// A read starts at the byte asked for and gives no more than the limit.
func TestTheEventsScriptReadsTheBytesAsked(t *testing.T) {
	dir := t.TempDir()
	content := strings.Repeat("0123456789", 20000)
	if err := os.WriteFile(filepath.Join(dir, eventsName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, read := range []struct{ start, limit int }{{1, 4}, {8, 150000}, {199999, 100}, {200001, 100}} {
		out, err := shell(t.Context(), eventsScript(int64(read.start), read.limit, checkout.Quote(dir)), nil)
		from := min(read.start-1, len(content))
		want := content[from:min(from+read.limit, len(content))]
		if err != nil || string(out) != want {
			t.Errorf("from %d up to %d: %d bytes, want %d, %v", read.start, read.limit, len(out), len(want), err)
		}
	}
}

// Two creates of one name race a delete that keeps the volume: the later
// Create looked for a tombstone before there was one.
func TestACreateThatLostToAKeepingDeleteIsWithdrawn(t *testing.T) {
	v := newFakeVolumes(t)
	m := v.manager()
	req := residentReq("lead-1", "raced")
	id := workerName(req.Parent, req.Name)
	var looks int
	m.ops.KeptVolume = func(string) ([]byte, error) {
		looks++
		if looks == 1 {
			return nil, nil
		}
		return []byte("{}"), nil
	}
	var conflict *checkout.ConflictError
	if _, err := m.Create(req); !errors.As(err, &conflict) {
		t.Errorf("Create = %v, want a conflict", err)
	}
	if _, err := v.c.store.Get(t.Context(), id); !cluster.IsNotFound(err) {
		t.Errorf("the withdrawn worker is still there: %v", err)
	}
}

// A Worker that outlives its withdrawal still must not run on the kept volume.
func TestAKeptVolumeIsNeverSetUpAgain(t *testing.T) {
	v := newFakeVolumes(t)
	m := v.manager()
	v.c.volumes["wk-kept"] = true
	if err := m.ops.KeepVolume("wk-kept", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	var conflict *checkout.ConflictError
	if _, err := m.ensureVolume(t.Context(), "wk-kept", v1.RunSource{}); !errors.As(err, &conflict) {
		t.Errorf("ensureVolume = %v, want a conflict", err)
	}
}

// The second of two keeping deletes finds the Worker gone and the volume kept.
func TestKeepingAVolumeTwiceAtOnceSucceeds(t *testing.T) {
	v := newFakeVolumes(t)
	v.worker("wk-twice", "lead-1", "twice", cluster.WorkerStatus{State: v1.RunDone})
	m := v.manager()
	w, err := v.c.store.Get(t.Context(), "wk-twice")
	if err != nil {
		t.Fatal(err)
	}
	m.syncEntry(w) // both deletes resolved the run before either finished
	if err := m.ops.KeepVolume("wk-twice", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := v.c.store.Delete(t.Context(), "wk-twice"); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete("wk-twice", true); err != nil {
		t.Errorf("Delete = %v", err)
	}
}

func TestTheLinkCannotGrowACachedLogPastItsBound(t *testing.T) {
	var store transcriptStore
	l := store.log("chatty", "u")
	content := bytes.Repeat([]byte("x"), eventsText)
	var from int64
	for range 2 * logBytes / eventsText {
		next := from + eventsText
		store.feed("chatty", "u", &from, []v1.WorkerEvent{{Offset: next, Content: string(content)}})
		from = next
	}
	if l.size > logBytes || l.high != from || l.base == 0 {
		t.Errorf("size %d, base %d, high %d of %d", l.size, l.base, l.high, from)
	}
}
