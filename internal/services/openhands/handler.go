package openhands

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"charm.land/log/v2"
	"golang.org/x/sync/singleflight"
)

const (
	conversationsAPIPath = "/api/conversations"
	agentServerPort      = 8000
	maxSpecialBody       = 8 << 20
	maxBackendResponse   = 32 << 20
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type routeKey struct {
	method string
	path   string
}

// Handler is the OpenHands Agent Server facade. It presents one API to Agent
// Canvas while distributing conversations over Nightshift sandboxes.
type Handler struct {
	key     string
	keyHash [32]byte
	store   Store

	transport http.RoundTripper
	control   singleflight.Group
	copies    singleflight.Group
	routes    map[routeKey]func(http.ResponseWriter, *http.Request)
}

// NewHandler returns the facade. sessionKey is the OpenHands session key the
// Canvas deployment injects into the frontend; it is not Nightshift's bearer
// token and reaches none of Nightshift's /v1 API.
func NewHandler(sessionKey string, store Store) (*Handler, error) {
	if strings.TrimSpace(sessionKey) == "" {
		return nil, errors.New("an OpenHands session key is required")
	}
	if store == nil {
		return nil, errors.New("an OpenHands sandbox store is required")
	}
	h := &Handler{
		key:     sessionKey,
		keyHash: sha256.Sum256([]byte(sessionKey)),
		store:   store,
		transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
	}
	h.routes = map[routeKey]func(http.ResponseWriter, *http.Request){
		{http.MethodPost, conversationsAPIPath}:        h.createConversation,
		{http.MethodPost, "/api/conversations/"}:       h.createConversation,
		{http.MethodGet, conversationsAPIPath}:         h.batchConversations,
		{http.MethodGet, "/api/conversations/"}:        h.batchConversations,
		{http.MethodGet, "/api/conversations/search"}:  h.searchConversations,
		{http.MethodGet, "/api/conversations/count"}:   h.countConversations,
		{http.MethodPost, "/api/conversations/unload"}: h.unloadConversations,
		{http.MethodPost, "/api/acp/models"}:           h.acpModels,
	}
	return h, nil
}

// ServeHTTP routes OpenHands's API surface.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if !h.authorized(r) && !firstFrameSocket(r) {
		writeDetail(w, http.StatusUnauthorized, "send X-Session-API-Key")
		return
	}
	if handler, ok := h.routes[routeKey{method: r.Method, path: path}]; ok {
		handler(w, r)
		return
	}
	switch {
	case strings.HasPrefix(path, "/api/conversations/"):
		h.conversation(w, r)
	case strings.HasPrefix(path, "/sockets/events/"), strings.HasPrefix(path, "/sockets/session/"):
		h.eventSocket(w, r)
	default:
		h.controlProxy(w, r)
	}
}

func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// firstFrameSocket accepts only the conversation sockets whose backend reads
// the credential as its first frame. A browser WebSocket cannot set headers,
// and accepting every claimed upgrade would bypass the facade's key check.
func firstFrameSocket(r *http.Request) bool {
	if !isWebSocket(r) {
		return false
	}
	return strings.HasPrefix(r.URL.Path, "/sockets/events/") || strings.HasPrefix(r.URL.Path, "/sockets/session/")
}

func (h *Handler) authorized(r *http.Request) bool {
	candidates := []string{
		r.Header.Get("X-Session-API-Key"),
		r.URL.Query().Get("session_api_key"),
	}
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		candidates = append(candidates, bearer)
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		sum := sha256.Sum256([]byte(candidate))
		if subtle.ConstantTimeCompare(sum[:], h.keyHash[:]) == 1 {
			return true
		}
	}
	return false
}

func writeDetail(w http.ResponseWriter, status int, detail string) {
	writeJSONStatus(w, status, map[string]string{"detail": detail})
}

func writeJSONStatus(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Error("could not write an OpenHands response", "err", err)
	}
}

func writeOKJSON(w http.ResponseWriter, value any) {
	writeJSONStatus(w, http.StatusOK, value)
}

func (h *Handler) ensureControl(ctx context.Context) (Sandbox, error) {
	v, err, _ := h.control.Do("control", func() (any, error) {
		return h.store.Control(ctx)
	})
	if err != nil {
		return Sandbox{}, fmt.Errorf("ensure the OpenHands control sandbox: %w", err)
	}
	sandbox, ok := v.(Sandbox)
	if !ok {
		return Sandbox{}, errors.New("the OpenHands control store answered with the wrong type")
	}
	return sandbox, nil
}

func (h *Handler) copyState(ctx context.Context, control, target Sandbox) error {
	_, err, _ := h.copies.Do(target.Claim, func() (any, error) {
		return nil, h.store.CopyState(ctx, control, target)
	})
	if err != nil {
		return fmt.Errorf("copy OpenHands state to %s: %w", target.Pod, err)
	}
	return nil
}

func (h *Handler) controlProxy(w http.ResponseWriter, r *http.Request) {
	control, err := h.ensureControl(r.Context())
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands control sandbox is not ready: "+err.Error())
		return
	}
	h.proxy(w, r, control, nil)
}

type createPayload struct {
	id   string
	body []byte
}

func decodeCreatePayload(raw []byte) (createPayload, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return createPayload{}, errors.New("the body is not a conversation JSON object")
	}
	id, ok := payload["conversation_id"].(string)
	if !ok {
		id = ""
	}
	if !uuidPattern.MatchString(id) {
		generated, err := newUUID()
		if err != nil {
			return createPayload{}, err
		}
		id = generated
	}
	id = strings.ToLower(id)
	payload["conversation_id"] = id
	rewriteOpenCodeSettings(payload)
	encoded, err := json.Marshal(payload)
	if err != nil {
		return createPayload{}, errors.New("the conversation JSON cannot be encoded")
	}
	return createPayload{id: id, body: encoded}, nil
}

func (h *Handler) acpModels(w http.ResponseWriter, r *http.Request) {
	raw, err := readLimited(r.Body, maxSpecialBody)
	if err != nil {
		writeDetail(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	control, err := h.ensureControl(r.Context())
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands control sandbox is not ready: "+err.Error())
		return
	}
	call := backendCall{
		method: r.Method,
		path:   r.URL.Path,
		query:  r.URL.Query(),
		body:   rewriteOpenCodeBody(raw),
	}
	resp, err := h.backendRequest(r, control, call)
	if err != nil {
		writeDetail(w, http.StatusBadGateway, "the OpenHands control sandbox did not answer: "+err.Error())
		return
	}
	if openCodeACPRequest(raw) {
		resp.body = filterOpenCodeModels(resp.body)
	}
	resp.write(w)
}

func (h *Handler) createConversation(w http.ResponseWriter, r *http.Request) {
	raw, err := readLimited(r.Body, maxSpecialBody)
	if err != nil {
		writeDetail(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	payload, err := decodeCreatePayload(raw)
	if err != nil {
		writeDetail(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	control, err := h.ensureControl(r.Context())
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands control sandbox is not ready: "+err.Error())
		return
	}
	sandbox, created, err := h.store.EnsureConversation(r.Context(), payload.id)
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands conversation sandbox is not ready: "+err.Error())
		return
	}
	if err := h.copyState(r.Context(), control, sandbox); err != nil {
		h.cleanupNewClaim(r.Context(), created, sandbox.Claim)
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands settings could not reach the sandbox: "+err.Error())
		return
	}

	call := backendCall{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: payload.body}
	resp, err := h.backendRequest(r, sandbox, call)
	if err != nil {
		h.cleanupNewClaim(r.Context(), created, sandbox.Claim)
		writeDetail(w, http.StatusBadGateway, "the OpenHands sandbox did not answer: "+err.Error())
		return
	}
	if resp.status >= 400 {
		h.cleanupNewClaim(r.Context(), created, sandbox.Claim)
	}
	resp.write(w)
}

func (h *Handler) cleanupNewClaim(ctx context.Context, created bool, claim string) {
	if created {
		h.cleanupClaim(ctx, claim)
	}
}

func (h *Handler) cleanupClaim(ctx context.Context, claim string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := h.store.Delete(ctx, claim); err != nil {
		log.Error("could not delete an unused OpenHands claim", "claim", claim, "err", err)
	}
}

func (h *Handler) conversation(w http.ResponseWriter, r *http.Request) {
	id, suffix, ok := conversationPath(r.URL.Path, "/api/conversations/")
	if !ok {
		writeDetail(w, http.StatusNotFound, "conversation not found")
		return
	}
	sandbox, found, err := h.store.Lookup(r.Context(), id)
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands sandbox map could not be read: "+err.Error())
		return
	}
	if !found || sandbox.IP == "" {
		writeDetail(w, http.StatusNotFound, "conversation not found")
		return
	}

	if r.Method == http.MethodDelete && suffix == "" {
		h.deleteConversation(w, r, sandbox, id)
		return
	}
	if r.Method == http.MethodPost && (suffix == "/fork" || suffix == "/children") {
		h.createRelatedConversation(w, r, sandbox, suffix)
		return
	}
	if h.needsStateRefresh(r.Method, suffix) && !h.refreshState(w, r, sandbox) {
		return
	}
	h.proxy(w, r, sandbox, nil)
}

func (h *Handler) refreshState(w http.ResponseWriter, r *http.Request, sandbox Sandbox) bool {
	control, err := h.ensureControl(r.Context())
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands control sandbox is not ready: "+err.Error())
		return false
	}
	if err := h.copyState(r.Context(), control, sandbox); err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands settings could not reach the sandbox: "+err.Error())
		return false
	}
	return true
}

func conversationPath(path, prefix string) (id, suffix string, ok bool) {
	rest := strings.TrimPrefix(path, prefix)
	if rest == path {
		return "", "", false
	}
	parts := strings.SplitN(rest, "/", 2)
	rawID := parts[0]
	if unescaped, err := url.PathUnescape(rawID); err == nil {
		rawID = unescaped
	}
	if !uuidPattern.MatchString(rawID) {
		return "", "", false
	}
	id = strings.ToLower(rawID)
	if len(parts) == 2 {
		suffix = "/" + parts[1]
	}
	return id, suffix, true
}

func (h *Handler) needsStateRefresh(method, suffix string) bool {
	if method != http.MethodPost && method != http.MethodPatch {
		return false
	}
	for _, part := range []string{"/switch-profile", "/switch-llm", "/secrets", "/mcp", "/load_plugin", "/acp"} {
		if strings.HasPrefix(suffix, part) {
			return true
		}
	}
	return false
}

func (h *Handler) deleteConversation(w http.ResponseWriter, r *http.Request, sandbox Sandbox, id string) {
	resp, ok := h.forwardConversation(w, r, sandbox)
	if !ok {
		return
	}
	if deleted(resp.status) {
		h.forgetConversation(r, sandbox, id)
	}
	resp.write(w)
}

func (h *Handler) forwardConversation(w http.ResponseWriter, r *http.Request, sandbox Sandbox) (*backendResponse, bool) {
	body, err := readLimited(r.Body, maxSpecialBody)
	if err != nil {
		writeDetail(w, http.StatusRequestEntityTooLarge, err.Error())
		return nil, false
	}
	call := backendCall{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: body}
	resp, err := h.backendRequest(r, sandbox, call)
	if err != nil {
		writeDetail(w, http.StatusBadGateway, "the OpenHands sandbox did not answer: "+err.Error())
		return nil, false
	}
	return resp, true
}

func deleted(status int) bool {
	return status >= 200 && status < 300 || status == http.StatusNotFound
}

func (h *Handler) forgetConversation(r *http.Request, sandbox Sandbox, id string) {
	remaining, err := h.store.RemoveConversation(r.Context(), sandbox.Claim, id)
	if err != nil {
		log.Error("could not forget an OpenHands conversation", "claim", sandbox.Claim, "conversation", id, "err", err)
		return
	}
	if remaining != 0 {
		return
	}
	if err := h.store.Delete(r.Context(), sandbox.Claim); err != nil {
		log.Error("could not delete an empty OpenHands claim", "claim", sandbox.Claim, "err", err)
	}
}

func (h *Handler) createRelatedConversation(w http.ResponseWriter, r *http.Request, sandbox Sandbox, suffix string) {
	resp, ok := h.forwardConversation(w, r, sandbox)
	if !ok {
		return
	}
	if resp.status >= 200 && resp.status < 300 {
		h.associateRelated(r, sandbox, suffix, resp.body)
	}
	resp.write(w)
}

func (h *Handler) associateRelated(r *http.Request, sandbox Sandbox, suffix string, body []byte) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return
	}
	field := "id"
	if suffix == "/children" {
		field = "conversation_id"
	}
	id, ok := payload[field].(string)
	if !ok {
		return
	}
	if !uuidPattern.MatchString(id) {
		return
	}
	if err := h.store.Associate(r.Context(), sandbox.Claim, strings.ToLower(id)); err != nil {
		log.Error("could not record an OpenHands related conversation", "claim", sandbox.Claim, "conversation", id, "err", err)
	}
}

func (h *Handler) eventSocket(w http.ResponseWriter, r *http.Request) {
	prefix := "/sockets/events/"
	if strings.HasPrefix(r.URL.Path, "/sockets/session/") {
		prefix = "/sockets/session/"
	}
	id, _, ok := conversationPath(r.URL.Path, prefix)
	if !ok {
		writeDetail(w, http.StatusNotFound, "conversation not found")
		return
	}
	sandbox, found, err := h.store.Lookup(r.Context(), id)
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands sandbox map could not be read: "+err.Error())
		return
	}
	if !found || sandbox.IP == "" {
		writeDetail(w, http.StatusNotFound, "conversation not found")
		return
	}
	h.proxy(w, r, sandbox, nil)
}

func readLimited(body io.Reader, limit int64) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read the request body: %w", err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("the body is larger than %d bytes", limit)
	}
	return raw, nil
}

func newUUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate a conversation id: %w", err)
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	hexed := hex.EncodeToString(raw[:])
	return hexed[0:8] + "-" + hexed[8:12] + "-" + hexed[12:16] + "-" + hexed[16:20] + "-" + hexed[20:32], nil
}

type backendResponse struct {
	status int
	header http.Header
	body   []byte
}

func (r *backendResponse) write(w http.ResponseWriter) {
	copyHeaders(w.Header(), r.header)
	w.WriteHeader(r.status)
	if _, err := io.Copy(w, bytes.NewReader(r.body)); err != nil {
		log.Error("could not write an OpenHands backend response", "err", err)
	}
}

type backendCall struct {
	method string
	path   string
	query  url.Values
	body   []byte
}

func backendAddress(ip string) (string, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.IsGlobalUnicast() {
		return "", errors.New("the sandbox has no valid pod IP")
	}
	return netip.AddrPortFrom(addr, agentServerPort).String(), nil
}

func (h *Handler) backendRequest(inbound *http.Request, sandbox Sandbox, call backendCall) (*backendResponse, error) {
	address, err := backendAddress(sandbox.IP)
	if err != nil {
		return nil, err
	}
	target := url.URL{Scheme: "http", Host: address, Path: call.path, RawQuery: call.query.Encode()}
	var reader io.Reader
	if call.body != nil {
		reader = bytes.NewReader(call.body)
	}
	req, err := http.NewRequestWithContext(inbound.Context(), call.method, target.String(), reader)
	if err != nil {
		return nil, fmt.Errorf("build the OpenHands backend request: %w", err)
	}
	copyHeaders(req.Header, inbound.Header)
	deleteHopHeaders(req.Header)
	req.Header.Del("Accept-Encoding")
	client := &http.Client{Transport: h.transport}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call the OpenHands sandbox: %w", err)
	}
	raw, readErr := readLimited(resp.Body, maxBackendResponse)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read the OpenHands sandbox response: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close the OpenHands sandbox response: %w", closeErr)
	}
	return &backendResponse{status: resp.StatusCode, header: resp.Header.Clone(), body: raw}, nil
}

func deleteHopHeaders(header http.Header) {
	for name := range header {
		if isHopHeader(name) {
			header.Del(name)
		}
	}
}

func copyHeaders(dst, src http.Header) {
	for name := range dst {
		dst.Del(name)
	}
	for name, values := range src {
		if isHopHeader(name) || strings.EqualFold(name, "Content-Length") || strings.EqualFold(name, "Content-Encoding") {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func isHopHeader(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "proxy-connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func (h *Handler) proxy(w http.ResponseWriter, r *http.Request, sandbox Sandbox, modify func(*http.Response) error) {
	address, err := backendAddress(sandbox.IP)
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	target := &url.URL{Scheme: "http", Host: address}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = h.transport
	proxy.FlushInterval = 100 * time.Millisecond
	proxy.ModifyResponse = modify
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		writeDetail(w, http.StatusBadGateway, "the OpenHands sandbox did not answer: "+err.Error())
	}
	r.Header.Del("Accept-Encoding")
	proxy.ServeHTTP(w, r)
}
