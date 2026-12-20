package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"charm.land/log/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// The MCP endpoint speaks JSON-RPC 2.0 over streamable HTTP, one POST per
// message, and holds no session state: any replica answers any request. It is
// dual-era. A modern client (2026-07-28) discovers the server with
// server/discover and declares its version in _meta and the
// MCP-Protocol-Version header on every request; a legacy client opens with
// initialize and sends neither. A request that carries modern metadata is
// validated by the modern rules; one that does not is served by the legacy
// rules, because legacy clients have no way to fall forward.
const (
	mcpModernVersion = "2026-07-28"
	mcpLegacyVersion = "2025-06-18"
	mcpMetaPrefix    = "io.modelcontextprotocol/"
	mcpMetaVersion   = mcpMetaPrefix + "protocolVersion"

	rpcParseError         = -32700
	rpcInvalidRequest     = -32600
	rpcMethodNotFound     = -32601
	rpcInvalidParams      = -32602
	rpcInternalError      = -32603
	rpcHeaderMismatch     = -32020
	rpcUnsupportedVersion = -32022

	// resultComplete is the resultType of a full answer, as the modern spec
	// names a result that needs no follow-up round trips.
	resultComplete = "complete"
)

// rpcCall is one JSON-RPC message from a lead.
type rpcCall struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// rpcError is a JSON-RPC error, which becomes the response's error member.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return e.Message }

// rpcFault is a malformed message, the status it is answered with, and the
// JSON-RPC error the answer carries.
type rpcFault struct {
	status int
	err    *rpcError
}

// serveMCP answers one JSON-RPC message. The MCP endpoint is a worker route:
// a workers token reaches it scoped to its parent, exactly as it reaches the
// run routes.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) error {
	if err := s.mcpOrigin(r); err != nil {
		return err
	}
	call, fault := parseRPC(r)
	if fault != nil {
		s.writeRPC(w, fault.status, nil, nil, fault.err)
		return nil
	}
	// A message without an id is a notification. It is accepted and never
	// answered, whatever it carries: notifications/cancelled is the only one
	// the protocol defines, and this transport cancels by disconnecting.
	if len(call.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return nil
	}
	if rpcErr := s.mcpVersion(r, call); rpcErr != nil {
		s.writeRPC(w, http.StatusBadRequest, call.ID, nil, rpcErr)
		return nil
	}
	s.dispatchRPC(w, r, call)
	return nil
}

// parseRPC reads and structurally validates the one message a POST carries.
// Everything wrong with the body, including a read failure, is a fault:
// the answer is a JSON-RPC error, never a Problem.
func parseRPC(r *http.Request) (rpcCall, *rpcFault) {
	fault := func(code int, message string) *rpcFault {
		return &rpcFault{status: http.StatusBadRequest, err: &rpcError{Code: code, Message: message}}
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return rpcCall{}, fault(rpcParseError, "the body could not be read")
	}
	if !json.Valid(raw) {
		return rpcCall{}, fault(rpcParseError, "the body is not valid JSON")
	}
	if len(raw) > 0 && raw[0] == '[' {
		return rpcCall{}, fault(rpcInvalidRequest, "batches are not supported: send one message per POST")
	}
	var call rpcCall
	if err := json.Unmarshal(raw, &call); err != nil || call.JSONRPC != "2.0" || call.Method == "" {
		return rpcCall{}, fault(rpcInvalidRequest, "not a JSON-RPC 2.0 request")
	}
	return call, nil
}

// dispatchRPC answers one validated request.
func (s *Server) dispatchRPC(w http.ResponseWriter, r *http.Request, call rpcCall) {
	switch call.Method {
	case "server/discover":
		s.writeRPC(w, http.StatusOK, call.ID, s.mcpDiscover(), nil)
	case "initialize":
		s.writeRPC(w, http.StatusOK, call.ID, s.mcpInitialize(call.Params), nil)
	case "ping":
		s.writeRPC(w, http.StatusOK, call.ID, map[string]any{}, nil)
	case "tools/list":
		// A mapping that cannot be read leaves the role without its list of
		// names; the call itself says what is wrong.
		roles, err := s.currentRoles(r.Context())
		if err != nil {
			log.Warn("tools/list without role names", "err", err)
		}
		s.writeRPC(w, http.StatusOK, call.ID, toolListResult{
			ResultType: resultComplete,
			Tools:      mcpToolList(roles),
		}, nil)
	case "tools/call":
		s.mcpCallTool(w, r, call)
	default:
		s.writeRPC(w, http.StatusNotFound, call.ID, nil, &rpcError{Code: rpcMethodNotFound, Message: "method not found: " + call.Method})
	}
}

// mcpOrigin rejects a browser cross-origin call the Host rules already cover,
// as the MCP spec requires: the Origin header, when present, must name a host
// the server would serve.
func (s *Server) mcpOrigin(r *http.Request) error {
	raw := r.Header.Get("Origin")
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || !s.hostOK(u.Host) {
		return &apiError{status: http.StatusForbidden, code: v1.CodeUnauthorized, detail: "this Origin is not allowed"}
	}
	return nil
}

// mcpVersion validates the protocol version a request declares. Consistency
// is enforced when the request carries modern metadata: the header and the
// _meta field must agree, and a version the server does not speak is refused
// with the versions it does. A request that carries neither is a legacy
// client's, and passes.
func (s *Server) mcpVersion(r *http.Request, call rpcCall) *rpcError {
	metaV := metaVersion(call.Params)
	headV := r.Header.Get("MCP-Protocol-Version")
	switch {
	case metaV != "" && headV == "":
		return &rpcError{Code: rpcHeaderMismatch, Message: "a modern request must carry the MCP-Protocol-Version header"}
	case metaV != "" && headV != metaV:
		return &rpcError{Code: rpcHeaderMismatch, Message: fmt.Sprintf("the MCP-Protocol-Version header %q does not match the _meta protocol version %q", headV, metaV)}
	case metaV == "" && modern(headV):
		return &rpcError{Code: rpcHeaderMismatch, Message: "a modern request must carry its protocol version in _meta"}
	}
	v := metaV
	if v == "" {
		v = headV
	}
	if v != "" && v != mcpModernVersion && !legacyVersion(v) {
		return &rpcError{
			Code:    rpcUnsupportedVersion,
			Message: "unsupported protocol version " + v,
			Data:    map[string]any{"supported": []string{mcpModernVersion}, "requested": v},
		}
	}
	return mirroredHeaders(r, call)
}

func mirroredHeaders(r *http.Request, call rpcCall) *rpcError {
	if method := r.Header.Get("Mcp-Method"); method != "" && method != call.Method {
		return &rpcError{Code: rpcHeaderMismatch, Message: "Mcp-Method does not match the request method"}
	}
	if name := r.Header.Get("Mcp-Name"); name != "" && call.Method == "tools/call" {
		var params struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(call.Params, &params); err != nil || name != params.Name {
			return &rpcError{Code: rpcHeaderMismatch, Message: "Mcp-Name does not match the requested tool"}
		}
	}
	return nil
}

// modern is whether v is a protocol version of the modern, per-request era.
func modern(v string) bool { return v >= mcpModernVersion && len(v) == len(mcpModernVersion) }

// legacyVersion is whether v is a date-shaped version of the handshake era,
// which this server serves by the legacy rules.
func legacyVersion(v string) bool {
	return len(v) == len(mcpModernVersion) && v < mcpModernVersion && v[4] == '-' && v[7] == '-'
}

// metaVersion is the protocol version the request's _meta declares, when the
// params carry one.
func metaVersion(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return ""
	}
	raw, ok := p.Meta[mcpMetaVersion]
	if !ok {
		return ""
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	return v
}

// mcpDiscover is the modern handshake: what the server speaks and offers,
// with no session attached.
func (s *Server) mcpDiscover() discoverResult {
	return discoverResult{
		ResultType:        resultComplete,
		SupportedVersions: []string{mcpModernVersion},
		Capabilities:      capabilities{Tools: &toolsCap{}},
		Meta:              map[string]any{mcpMetaPrefix + "serverInfo": serverInfo{Name: "nightshift", Version: s.cfg.Version}},
		Instructions:      mcpInstructions,
	}
}

// mcpInitialize is the legacy handshake, for clients of the initialization
// era. A version the server does not know answers with the newest legacy one,
// as that era's negotiation rules say. The capabilities omit listChanged:
// the tools never change within a version, and absence says no listChanged
// notifications arrive, which is the truth.
func (s *Server) mcpInitialize(params json.RawMessage) initializeResult {
	version := mcpLegacyVersion
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(params, &p); err == nil && legacyVersion(p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	return initializeResult{
		ProtocolVersion: version,
		Capabilities:    capabilities{Tools: &toolsCap{}},
		ServerInfo:      serverInfo{Name: "nightshift", Version: s.cfg.Version},
		Instructions:    mcpInstructions,
	}
}

// discoverResult is the answer to server/discover.
type discoverResult struct {
	ResultType        string         `json:"resultType"`
	SupportedVersions []string       `json:"supportedVersions"`
	Capabilities      capabilities   `json:"capabilities"`
	Meta              map[string]any `json:"_meta,omitempty"`
	Instructions      string         `json:"instructions,omitempty"`
}

// initializeResult is the answer to the legacy initialize handshake.
type initializeResult struct {
	ProtocolVersion string       `json:"protocolVersion"`
	Capabilities    capabilities `json:"capabilities"`
	ServerInfo      serverInfo   `json:"serverInfo"`
	Instructions    string       `json:"instructions,omitempty"`
}

// capabilities is what the server offers. Tools is the only capability this
// phase has; the pointer keeps it out of the answer entirely if that changes.
type capabilities struct {
	Tools *toolsCap `json:"tools,omitempty"`
}

// toolsCap is the tools capability, which has nothing to declare.
type toolsCap struct{}

// serverInfo names the server in both handshakes.
type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// toolListResult is the answer to tools/list.
type toolListResult struct {
	ResultType string     `json:"resultType"`
	Tools      []toolSpec `json:"tools"`
}

// toolResult is the answer to a tools/call that ran: text content, with
// IsError when the tool could not do what was asked.
type toolResult struct {
	ResultType string        `json:"resultType"`
	Content    []toolContent `json:"content"`
	IsError    bool          `json:"isError,omitempty"`
}

// toolContent is one piece of a tool result. Only text exists.
type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

const mcpInstructions = "Nightshift runs coding workers in sandboxes. Spawn one with spawn_worker, steer or answer it with message_worker, block on it with wait_for_workers, read it with get_worker, and end it with stop_worker. A worker that is waiting with a question needs an answer before it can go on. When a task needs a tool the sandbox snapshot lacks, suggest it with suggest_snapshot_addition so the next build bakes it in."

// mcpCallTool runs one tools/call.
func (s *Server) mcpCallTool(w http.ResponseWriter, r *http.Request, call rpcCall) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(call.Params, &params); err != nil || params.Name == "" {
		s.writeRPC(w, http.StatusOK, call.ID, nil, &rpcError{Code: rpcInvalidParams, Message: "tools/call needs params.name"})
		return
	}
	runs, err := s.runsFor(r)
	if err != nil {
		s.writeRPC(w, http.StatusOK, call.ID, nil, &rpcError{Code: rpcInternalError, Message: "this server does not offer runs"})
		return
	}
	who := principalOf(r)
	l := lead{runs: runs, roles: s.currentRoles, snapshot: s.cfg.Snapshot, scoped: who.scoped, parent: who.parent, cluster: s.cfg.Cluster.Context}
	tool, ok := findTool(params.Name)
	if !ok {
		s.writeRPC(w, http.StatusOK, call.ID, nil, &rpcError{Code: rpcInvalidParams, Message: "unknown tool: " + params.Name})
		return
	}
	out := newBounded(tool.maxOut)
	callErr := tool.run(l, r.Context(), out, params.Arguments)
	var fb *feedback
	var rpcErr *rpcError
	switch {
	case callErr == nil:
		s.writeRPC(w, http.StatusOK, call.ID, toolResult{ResultType: resultComplete, Content: []toolContent{{Type: textField, Text: out.String()}}}, nil)
	case errors.As(callErr, &fb):
		s.writeRPC(w, http.StatusOK, call.ID, toolResult{ResultType: resultComplete, Content: []toolContent{{Type: textField, Text: clip(fb.text, maxToolResult)}}, IsError: true}, nil)
	case errors.As(callErr, &rpcErr):
		s.writeRPC(w, http.StatusOK, call.ID, nil, rpcErr)
	default:
		s.writeRPC(w, http.StatusOK, call.ID, nil, &rpcError{Code: rpcInternalError, Message: "the tool failed"})
	}
}

// writeRPC is one JSON-RPC response: result or error, never both, with the
// request's id echoed. A nil id writes null, as the spec asks of errors whose
// request could not be read.
func (s *Server) writeRPC(w http.ResponseWriter, status int, id json.RawMessage, result any, rpcErr *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	writeJSON(w, status, resp)
}
