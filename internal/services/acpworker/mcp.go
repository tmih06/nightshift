package acpworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// The tools the worker gives its agent. Their names are the ones a lead reads
// in the events file.
const (
	askTool      = "ask_lead"
	progressTool = "update_progress"
	// maxProgressItems and maxProgressText bound a checkpoint.
	maxProgressItems = 16
	maxProgressText  = 500
)

// toolHost is what the tools act on.
type toolHost interface {
	ask(question string) string
	progress(p Progress) string
}

// mcpServer is a local, stateless streamable-HTTP MCP endpoint: one JSON-RPC
// message per POST, answered as JSON. The agent is told its address when the
// session starts, so it is the only caller.
type mcpServer struct {
	host toolHost
	srv  *http.Server
	url  string
	logf func(string, ...any)
	// served closes when the server's goroutine has returned.
	served chan struct{}
}

func startMCP(ctx context.Context, host toolHost, logf func(string, ...any)) (*mcpServer, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for the agent's tools: %w", err)
	}
	m := &mcpServer{host: host, logf: logf, url: "http://" + ln.Addr().String() + "/mcp", served: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", m.serve)
	m.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		defer close(m.served)
		if err := m.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logf("the agent's tools stopped: %v", err)
		}
	}()
	return m, nil
}

func (m *mcpServer) stop(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := m.srv.Shutdown(ctx); err != nil {
		m.logf("could not stop the agent's tools cleanly: %v", err)
	}
	<-m.served
}

func (m *mcpServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "this endpoint takes POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	var req rpcMessage
	if json.Unmarshal(body, &req) != nil {
		http.Error(w, "not JSON-RPC", http.StatusBadRequest)
		return
	}
	if len(req.ID) == 0 { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	reply := rpcMessage{JSONRPC: jsonrpcVersion, ID: req.ID}
	result, rpcErr := m.call(req)
	if rpcErr != nil {
		reply.Error = rpcErr
	} else if raw, err := json.Marshal(result); err != nil {
		reply.Error = &rpcError{Code: -32603, Message: err.Error()}
	} else {
		reply.Result = raw
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(reply); err != nil {
		m.logf("could not answer the agent's tool request: %v", err)
	}
}

func (m *mcpServer) call(req rpcMessage) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &p) != nil {
			return nil, &rpcError{Code: -32602, Message: "initialize needs its parameters"}
		}
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{keyName: "nightshift-worker", "version": "1"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": toolSpecs()}, nil
	case "tools/call":
		return m.callTool(req.Params)
	}
	return nil, &rpcError{Code: -32601, Message: "no such method " + req.Method}
}

func (m *mcpServer) callTool(params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil, &rpcError{Code: -32602, Message: "tools/call needs a name and arguments"}
	}
	text, failed := m.run(p.Name, p.Arguments)
	out := map[string]any{"content": []any{map[string]any{keyType: keyText, keyText: text}}}
	if failed {
		out["isError"] = true
	}
	return out, nil
}

// run calls a tool and says what it answered, and whether that is a failure
// the agent should read and correct.
func (m *mcpServer) run(name string, args json.RawMessage) (text string, failed bool) {
	text, err := m.invoke(name, args)
	if err != nil {
		return err.Error(), true
	}
	return text, false
}

func (m *mcpServer) invoke(name string, args json.RawMessage) (string, error) {
	switch name {
	case askTool:
		var in struct {
			Question string `json:"question"`
		}
		if json.Unmarshal(args, &in) != nil || strings.TrimSpace(in.Question) == "" {
			return "", errors.New("question is required: what you need the lead to decide")
		}
		return m.host.ask(strings.TrimSpace(in.Question)), nil
	case progressTool:
		var in struct {
			Criteria      []string `json:"criteria"`
			CompletedWork []string `json:"completed_work"`
			CurrentStep   string   `json:"current_step"`
			Constraints   []string `json:"constraints"`
			Decisions     []string `json:"decisions"`
			Blockers      []string `json:"blockers"`
			NextAction    string   `json:"next_action"`
		}
		if json.Unmarshal(args, &in) != nil {
			return "", errors.New("the arguments are not an object")
		}
		return m.host.progress(Progress{
			Criteria: boundList(in.Criteria), CompletedWork: boundList(in.CompletedWork),
			CurrentStep: boundText(in.CurrentStep), Constraints: boundList(in.Constraints),
			Decisions: boundList(in.Decisions), Blockers: boundList(in.Blockers),
			NextAction: boundText(in.NextAction),
		}), nil
	}
	return "", fmt.Errorf("no such tool %q", name)
}

func boundText(s string) string {
	if r := []rune(s); len(r) > maxProgressText {
		return string(r[:maxProgressText])
	}
	return s
}

func boundList(list []string) []string {
	if len(list) > maxProgressItems {
		list = list[:maxProgressItems]
	}
	out := make([]string, len(list))
	for i := range list {
		out[i] = boundText(list[i])
	}
	return out
}

func toolSpecs() []map[string]any {
	str := map[string]any{keyType: "string"}
	list := map[string]any{keyType: "array", "items": str}
	return []map[string]any{
		{
			keyName: askTool,
			"description": "Ask your lead a question you cannot settle yourself, and end your turn. " +
				"Call it alone, with no other tool call in the same step. The lead's answer arrives as your next message. " +
				"Use it for a decision or input only the lead can give; for routine progress use " + progressTool + ".",
			"inputSchema": map[string]any{
				keyType: "object", "required": []string{keyQuestion},
				"properties": map[string]any{keyQuestion: str},
			},
		},
		{
			keyName: progressTool,
			"description": "Replace your progress checkpoint, which your lead reads: the criteria for done, " +
				"what is completed, your current step, constraints, decisions, blockers, and the next action. " +
				"Each call replaces the last, so send the whole checkpoint.",
			"inputSchema": map[string]any{
				keyType: "object",
				"properties": map[string]any{
					"criteria": list, "completed_work": list, "current_step": str,
					"constraints": list, "decisions": list, "blockers": list, "next_action": str,
				},
			},
		},
	}
}
