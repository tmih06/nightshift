package acpworker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	jobFile     = "job.json"
	stateFile   = "state.json"
	eventsName  = "events.jsonl"
	controlName = "control.jsonl"
	// fileMode keeps the state private to the sandbox's user.
	fileMode = 0o600
	dirMode  = 0o700
)

// Job is the immutable assignment a state directory belongs to.
type Job struct {
	RequestID   string `json:"request_id"`
	Agent       string `json:"agent"`
	Cwd         string `json:"cwd"`
	Model       string `json:"model"`
	Prompt      string `json:"prompt"`
	Resident    bool   `json:"resident"`
	EventsFile  string `json:"events_file"`
	ControlFile string `json:"control_file"`
}

// Progress is the worker's latest structured checkpoint. Each update replaces
// the last.
type Progress struct {
	Revision      int      `json:"revision"`
	Criteria      []string `json:"criteria"`
	CompletedWork []string `json:"completedWork"`
	CurrentStep   string   `json:"currentStep"`
	Constraints   []string `json:"constraints"`
	Decisions     []string `json:"decisions"`
	Blockers      []string `json:"blockers"`
	NextAction    string   `json:"nextAction"`
}

// Ask is a question the worker put to its lead and has no answer to yet.
type Ask struct {
	CallID   string `json:"call_id"`
	Question string `json:"question"`
}

// Turn is the input a turn is working on.
type Turn struct {
	RequestID string `json:"request_id"`
	Text      string `json:"text"`
}

// State is everything about a conversation that is not in the events file.
type State struct {
	// Status is pending, placed (a turn is running), or done.
	Status string `json:"status"`
	// Turn counts the turns that finished.
	Turn     int    `json:"turn"`
	Waiting  bool   `json:"waiting"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Reason   string `json:"reason,omitempty"`
	// LastSeq and LastOffset are the control messages admitted so far: the
	// highest seq, and the end of the last line that carried none.
	LastSeq    int64 `json:"last_seq"`
	LastOffset int64 `json:"last_offset"`
	// SessionID is the agent's own id for the conversation, to load it again.
	SessionID string    `json:"session_id"`
	Progress  *Progress `json:"progress,omitempty"`
	// Ask is a question asked during the running turn.
	Ask *Ask `json:"ask,omitempty"`
	// InFlight is the turn that was running when the state was last saved.
	InFlight *Turn `json:"in_flight,omitempty"`
	// Events counts the records in the events file, for their ids.
	Events int `json:"events"`
}

// Event is one committed record of the conversation, in the events file.
type Event struct {
	ID         string         `json:"id,omitempty"`
	Type       string         `json:"type"`
	CallID     string         `json:"call_id,omitempty"`
	Tool       string         `json:"tool,omitempty"`
	Content    string         `json:"content,omitempty"`
	Input      map[string]any `json:"input,omitempty"`
	Output     string         `json:"output,omitempty"`
	Usage      map[string]any `json:"usage,omitempty"`
	RequestID  string         `json:"request_id,omitempty"`
	StopReason string         `json:"stop_reason,omitempty"`
	At         int64          `json:"at,omitempty"`
}

// Store is one conversation's files: the job, the state, the events it wrote,
// and the control file messages arrive in.
type Store struct {
	dir string
	job Job

	mu     sync.Mutex
	state  State
	events *os.File
}

// OpenStore opens the state directory, creating it. The job is empty until
// SetJob or a previous run's job.json fills it.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("create the state directory: %w", err)
	}
	s := &Store{dir: dir}
	if err := readJSON(filepath.Join(dir, jobFile), &s.job); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, stateFile), &s.state); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if s.state.Status == "" {
		s.state.Status = "pending"
	}
	return s, nil
}

// HasJob is whether a previous run left an assignment here.
func (s *Store) HasJob() bool { return s.job.RequestID != "" }

// Job is the assignment.
func (s *Store) Job() Job { return s.job }

// SetJob records the assignment of a new conversation.
func (s *Store) SetJob(j Job) error {
	if j.EventsFile == "" {
		j.EventsFile = filepath.Join(s.dir, eventsName)
	}
	if j.ControlFile == "" {
		j.ControlFile = filepath.Join(s.dir, controlName)
	}
	s.job = j
	return writeJSON(filepath.Join(s.dir, jobFile), j)
}

// State is a copy of the state.
func (s *Store) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Update changes the state and saves it before returning.
func (s *Store) Update(change func(*State)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.state)
	return writeJSON(filepath.Join(s.dir, stateFile), s.state)
}

// Append commits one event to the events file and returns where it ends. A
// half-written last line from a crash is cut off first.
func (s *Store) Append(e Event) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		f, err := openEvents(s.job.EventsFile)
		if err != nil {
			return 0, err
		}
		s.events = f
	}
	s.state.Events++
	if e.ID == "" {
		e.ID = fmt.Sprintf("e%d", s.state.Events)
	}
	if e.At == 0 {
		e.At = time.Now().UnixMilli()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return 0, fmt.Errorf("encode an event: %w", err)
	}
	if _, err := s.events.Write(append(line, '\n')); err != nil {
		return 0, fmt.Errorf("write an event: %w", err)
	}
	if err := s.events.Sync(); err != nil {
		return 0, fmt.Errorf("sync the events file: %w", err)
	}
	end, err := s.events.Seek(0, 1)
	if err != nil {
		return 0, fmt.Errorf("locate the end of the events file: %w", err)
	}
	return end, nil
}

// reload reads the state another process saved, for a reader of its own.
func (s *Store) reload() *Store {
	var fresh State
	if readJSON(filepath.Join(s.dir, stateFile), &fresh) == nil {
		s.mu.Lock()
		s.state = fresh
		s.mu.Unlock()
	}
	return s
}

// Close releases the events file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		return nil
	}
	err := s.events.Close()
	s.events = nil
	if err != nil {
		return fmt.Errorf("close the events file: %w", err)
	}
	return nil
}

// openEvents opens the events file for appending after cutting a last line a
// crash left unfinished.
func openEvents(path string) (*os.File, error) {
	raw, err := readFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read the events file: %w", err)
	}
	keep := int64(bytes.LastIndexByte(raw, '\n') + 1)
	f, err := openFile(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, fmt.Errorf("open the events file: %w", err)
	}
	if err := f.Truncate(keep); err != nil {
		return nil, errors.Join(fmt.Errorf("cut the events file: %w", err), f.Close())
	}
	if _, err := f.Seek(keep, 0); err != nil {
		return nil, errors.Join(fmt.Errorf("seek the events file: %w", err), f.Close())
	}
	return f, nil
}

// EventsOffset is the size of the events file.
func (s *Store) EventsOffset() int64 {
	info, err := os.Stat(s.job.EventsFile)
	if err != nil {
		return 0
	}
	return info.Size()
}

// Receipt is the status `durable status` prints and the link reports.
func (s *Store) Receipt() map[string]any {
	st := s.State()
	out := map[string]any{
		"request_id":    s.job.RequestID,
		"status":        st.Status,
		"turn":          st.Turn,
		"waiting":       st.Waiting,
		keyQuestion:     st.Question,
		"answer":        st.Answer,
		"last_seq":      st.LastSeq,
		"events_offset": s.EventsOffset(),
		"progress":      map[string]any{"present": false},
	}
	if st.Reason != "" {
		out["reason"] = st.Reason
	}
	if st.Progress != nil {
		out["progress"] = map[string]any{"present": true, "checkpoint": st.Progress}
	}
	return out
}

func readJSON(path string, into any) error {
	raw, err := readFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("parse %s: %w", filepath.Base(path), err)
	}
	return nil
}

// writeJSON replaces a file whole, so a crash leaves the old or the new one.
func writeJSON(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", filepath.Base(path), err)
	}
	tmp := path + ".tmp"
	f, err := openFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if _, err := f.Write(raw); err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", filepath.Base(path), err), f.Close())
	}
	if err := f.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync %s: %w", filepath.Base(path), err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", filepath.Base(path), err)
	}
	return renameFile(tmp, path)
}
