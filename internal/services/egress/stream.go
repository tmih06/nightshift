package egress

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	streamChunkSize      = 32 << 10 // 32 KiB per streaming read/write
	minScrubPrefixLen    = 4        // buildScrubForms drops anything shorter
	maxUnaryProtoBytes   = 16 << 20 // 16 MiB cap for unary protobuf rewrites
	maxTokenCaptureBytes = 4 << 20  // 4 MiB cap for non-SSE JSON token capture
	maxSSELineBytes      = 4 << 20  // matches extractSSEMetrics scanner cap
)

// responseStream tracks live scrubbing and token extraction while a response
// body streams from upstream to the client.
type responseStream struct {
	headerScrubbed bool
	bodyScrubbed   func() bool
	metrics        func() TokenMetrics
	streaming      bool
}

func (rs *responseStream) scrubbed() bool {
	return rs.headerScrubbed || (rs.bodyScrubbed != nil && rs.bodyScrubbed())
}

func (rs *responseStream) tokens() TokenMetrics {
	if rs.metrics == nil {
		return TokenMetrics{}
	}
	return rs.metrics()
}

// responseHasBody reports whether resp carries an HTTP message body.
func responseHasBody(req *http.Request, resp *http.Response) bool {
	if req != nil && req.Method == http.MethodHead {
		return false
	}
	code := resp.StatusCode
	if (code >= 100 && code < 200) || code == http.StatusNoContent || code == http.StatusNotModified {
		return false
	}
	return resp.Body != nil && resp.Body != http.NoBody
}

// prepareResponse inspects headers and wraps resp.Body for streaming secret
// scrubbing, protobuf frame rewriting, and token telemetry without buffering
// unbounded responses in memory.
func (p *Proxy) prepareResponse(req *http.Request, resp *http.Response, bindings []injectedBinding, rule *Rule, snap *policySnapshot) (*responseStream, error) {
	for _, b := range bindings {
		p.quota.observeHeaders(b.secret, b.account, b.label, resp.Header)
	}
	rs := &responseStream{}
	wantScrub := p.cfg.ShouldScrubResponses() && snap.engine != nil && len(snap.engine.scrubForms) > 0
	if wantScrub {
		rs.headerScrubbed = snap.engine.scrubHeaders(resp.Header)
	}
	if !responseHasBody(req, resp) {
		return rs, nil
	}

	var proto *protoReply
	if rule != nil && rule.ProtoBodies {
		proto = &protoReply{email: rule.ProtoEmail}
	}
	if err := attachBodyCleaner(resp, snap.engine, wantScrub, proto, rs); err != nil {
		return nil, err
	}

	wantTokens := len(bindings) > 0 && resp.StatusCode < http.StatusBadRequest
	if wantTokens {
		tap := newTokenMetricsReader(resp.Body, resp.Header.Get("Content-Type"))
		resp.Body = tap
		rs.metrics = tap.Metrics
	}
	return rs, nil
}

func attachBodyCleaner(resp *http.Response, eng *SecretEngine, wantScrub bool, proto *protoReply, rs *responseStream) error {
	framing := protoNone
	if proto != nil && (wantScrub || proto.email != "") {
		framing = protoFramingOf(resp.Header.Get("Content-Type"))
	}
	switch framing {
	case protoUnary:
		return attachUnaryProtoCleaner(resp, eng, wantScrub, proto, rs)
	case protoEnveloped:
		pr := newProtoEnvelopeReader(resp.Body, resp.Header, eng, wantScrub, proto.email)
		resp.Body = pr
		rs.bodyScrubbed = pr.Scrubbed
		markChunkedResponse(resp)
		rs.streaming = true
		return nil
	case protoNone:
		if !wantScrub {
			rs.streaming = resp.ContentLength < 0
			return nil
		}
		sr := newScrubReader(resp.Body, eng.scrubForms, eng.maxFormLen)
		resp.Body = sr
		rs.bodyScrubbed = sr.Scrubbed
		markChunkedResponse(resp)
		rs.streaming = true
		return nil
	}
	return nil
}

func attachUnaryProtoCleaner(resp *http.Response, eng *SecretEngine, wantScrub bool, proto *protoReply, rs *responseStream) error {
	head, overflow, rest, err := readBoundedBody(resp.Body, maxUnaryProtoBytes)
	if err != nil {
		return err
	}
	if overflow {
		joined := &multiReadCloser{r: io.MultiReader(bytes.NewReader(head), rest), c: resp.Body}
		if wantScrub {
			sr := newScrubReader(joined, eng.scrubForms, eng.maxFormLen)
			resp.Body = sr
			rs.bodyScrubbed = sr.Scrubbed
			markChunkedResponse(resp)
			rs.streaming = true
		} else {
			resp.Body = joined
			rs.streaming = resp.ContentLength < 0
		}
		return nil
	}
	if err := resp.Body.Close(); err != nil {
		return fmt.Errorf("close response body: %w", err)
	}
	out := head
	if cleaned, hit := eng.cleanBody(resp.Header, head, wantScrub, proto); hit {
		out = cleaned
		rs.bodyScrubbed = func() bool { return true }
	}
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Del("Content-Length")
	resp.Header.Del("Transfer-Encoding")
	return nil
}

func markChunkedResponse(resp *http.Response) {
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	resp.Header.Del("Transfer-Encoding")
	resp.TransferEncoding = []string{"chunked"}
}

type multiReadCloser struct {
	r io.Reader
	c io.Closer
}

func (m *multiReadCloser) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	if errors.Is(err, io.EOF) {
		return n, io.EOF
	}
	if err != nil {
		return n, fmt.Errorf("read joined body: %w", err)
	}
	return n, nil
}

func (m *multiReadCloser) Close() error {
	if err := m.c.Close(); err != nil {
		return fmt.Errorf("close joined body: %w", err)
	}
	return nil
}

// scrubReader streams bytes from src while redacting any occurrence of forms,
// including secrets split across arbitrary chunk boundaries, in O(chunk + maxFormLen) memory.
type scrubReader struct {
	src      io.ReadCloser
	forms    [][]byte
	tailLen  int
	readBuf  []byte
	pending  []byte
	out      []byte
	eof      bool
	readErr  error
	scrubbed bool
}

func newScrubReader(src io.ReadCloser, forms [][]byte, maxFormLen int) *scrubReader {
	tail := max(0, maxFormLen-1)
	return &scrubReader{
		src:     src,
		forms:   forms,
		tailLen: tail,
		readBuf: make([]byte, streamChunkSize),
	}
}

func (s *scrubReader) Scrubbed() bool { return s.scrubbed }

func (s *scrubReader) Close() error {
	if err := s.src.Close(); err != nil {
		return fmt.Errorf("close scrubbed body: %w", err)
	}
	return nil
}

func (s *scrubReader) Read(p []byte) (int, error) {
	for len(s.out) == 0 {
		if s.eof {
			if s.readErr != nil {
				err := s.readErr
				s.readErr = nil
				return 0, err
			}
			return 0, io.EOF
		}
		s.fill()
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	return n, nil
}

func (s *scrubReader) fill() {
	n, err := s.src.Read(s.readBuf)
	if n > 0 {
		s.pending = append(s.pending, s.readBuf[:n]...)
	}
	if err != nil {
		s.eof = true
		if !errors.Is(err, io.EOF) {
			s.readErr = fmt.Errorf("read scrubbed body: %w", err)
		}
		s.flushEOF()
		return
	}
	s.flushSafe()
}

func (s *scrubReader) flushEOF() {
	if len(s.pending) == 0 {
		return
	}
	cleaned, changed := scrubAllForms(s.pending, s.forms)
	if changed {
		s.scrubbed = true
	}
	s.out = append(s.out[:0], cleaned...)
	s.pending = s.pending[:0]
}

// flushSafe emits every byte guaranteed not to be part of a spanning secret.
// When no 4-byte secret prefix appears in pending, only the last 3 bytes can
// begin a future secret, so streaming SSE chunks flush almost immediately.
func (s *scrubReader) flushSafe() {
	if len(s.pending) <= minScrubPrefixLen-1 {
		return
	}
	if !hasAnyPrefix(s.pending, s.forms) {
		safe := len(s.pending) - (minScrubPrefixLen - 1)
		s.out = append(s.out[:0], s.pending[:safe]...)
		remaining := copy(s.pending, s.pending[safe:])
		s.pending = s.pending[:remaining]
		return
	}
	if len(s.pending) <= s.tailLen {
		return
	}
	s.scrubWindow()
}

func (s *scrubReader) scrubWindow() {
	s.out = s.out[:0]
	buf := s.pending
	for len(buf) > s.tailLen {
		safe := len(buf) - s.tailLen
		idx, matchLen := earliestFormMatch(buf, safe, s.forms)
		if idx < 0 {
			s.out = append(s.out, buf[:safe]...)
			buf = buf[safe:]
			break
		}
		s.out = append(s.out, buf[:idx]...)
		s.out = append(s.out, redactedMarker...)
		s.scrubbed = true
		buf = buf[idx+matchLen:]
	}
	remaining := copy(s.pending, buf)
	s.pending = s.pending[:remaining]
}

func hasAnyPrefix(buf []byte, forms [][]byte) bool {
	for _, f := range forms {
		if len(f) >= minScrubPrefixLen && bytes.Contains(buf, f[:minScrubPrefixLen]) {
			return true
		}
	}
	return false
}

// earliestFormMatch finds the earliest match in buf starting at index < safe,
// breaking ties in favor of the longest form.
func earliestFormMatch(buf []byte, safe int, forms [][]byte) (bestIdx, bestLen int) {
	bestIdx = -1
	for _, f := range forms {
		if len(f) == 0 {
			continue
		}
		end := min(len(buf), safe+len(f)-1)
		if bestIdx >= 0 {
			end = min(len(buf), bestIdx+len(f))
		}
		idx := bytes.Index(buf[:end], f)
		if idx < 0 || idx >= safe {
			continue
		}
		if bestIdx < 0 || idx < bestIdx || (idx == bestIdx && len(f) > bestLen) {
			bestIdx, bestLen = idx, len(f)
		}
	}
	return bestIdx, bestLen
}

func scrubAllForms(data []byte, forms [][]byte) ([]byte, bool) {
	if len(data) == 0 || len(forms) == 0 {
		return data, false
	}
	idx, matchLen := earliestFormMatch(data, len(data), forms)
	if idx < 0 {
		return data, false
	}
	out := make([]byte, 0, len(data))
	buf := data
	for idx >= 0 {
		out = append(out, buf[:idx]...)
		out = append(out, redactedMarker...)
		buf = buf[idx+matchLen:]
		idx, matchLen = earliestFormMatch(buf, len(buf), forms)
	}
	out = append(out, buf...)
	return out, true
}

// protoEnvelopeReader streams Connect/gRPC enveloped protobuf responses one
// frame at a time so streaming LLM turns flush immediately with bounded memory.
type protoEnvelopeReader struct {
	src      io.ReadCloser
	encoding string
	engine   *SecretEngine
	scrub    bool
	email    string
	out      []byte
	eof      bool
	scrubbed bool
}

func newProtoEnvelopeReader(src io.ReadCloser, hdr http.Header, eng *SecretEngine, scrub bool, email string) *protoEnvelopeReader {
	enc := hdr.Get("Connect-Content-Encoding")
	if enc == "" {
		enc = hdr.Get("Grpc-Encoding")
	}
	return &protoEnvelopeReader{
		src:      src,
		encoding: enc,
		engine:   eng,
		scrub:    scrub,
		email:    email,
	}
}

func (r *protoEnvelopeReader) Scrubbed() bool { return r.scrubbed }

func (r *protoEnvelopeReader) Close() error {
	if err := r.src.Close(); err != nil {
		return fmt.Errorf("close protobuf stream: %w", err)
	}
	return nil
}

func (r *protoEnvelopeReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.eof {
			return 0, io.EOF
		}
		if err := r.nextFrame(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

func (r *protoEnvelopeReader) nextFrame() error {
	var hdr [envelopeHeader]byte
	n, err := io.ReadFull(r.src, hdr[:])
	if errors.Is(err, io.EOF) && n == 0 {
		r.eof = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("read protobuf envelope header: %w", err)
	}
	frameLen := binary.BigEndian.Uint32(hdr[1:envelopeHeader])
	if uint64(frameLen) > maxInflatedBytes {
		return fmt.Errorf("protobuf frame size %d exceeds limit", frameLen)
	}
	payload := make([]byte, frameLen)
	if _, err := io.ReadFull(r.src, payload); err != nil {
		return fmt.Errorf("read protobuf frame payload: %w", err)
	}
	flags := hdr[0]
	rewritten, hit, ferr := rewriteFrame(flags, r.encoding, payload, func(s []byte) ([]byte, bool) {
		return r.engine.scrubProtoString(s, r.scrub, r.email)
	})
	if ferr != nil {
		rewritten = payload
	} else if hit {
		r.scrubbed = true
	}
	out, ok := appendFrame(r.out[:0], flags, rewritten)
	if !ok {
		return errors.New("protobuf frame too large")
	}
	r.out = out
	return nil
}

type tokenTapMode int

const (
	tapDetect tokenTapMode = iota
	tapSSE
	tapJSON
	tapSkip
)

// tokenMetricsReader extracts LLM token usage as a response body streams past,
// scanning SSE lines on the fly and capping JSON capture so binary transfers
// buffer zero bytes.
type tokenMetricsReader struct {
	src     io.ReadCloser
	mode    tokenTapMode
	metrics TokenMetrics
	buf     []byte
	line    []byte
	dropLn  bool
	done    bool
}

func newTokenMetricsReader(src io.ReadCloser, contentType string) *tokenMetricsReader {
	ct := strings.ToLower(contentType)
	mode := tapDetect
	switch {
	case strings.Contains(ct, "text/event-stream"):
		mode = tapSSE
	case protoFramingOf(ct) != protoNone,
		strings.Contains(ct, "application/x-git-"),
		strings.Contains(ct, "application/octet-stream"):
		mode = tapSkip
	}
	return &tokenMetricsReader{src: src, mode: mode}
}

func (t *tokenMetricsReader) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 {
		t.observe(p[:n])
	}
	if errors.Is(err, io.EOF) {
		t.finish()
		return n, io.EOF
	}
	if err != nil {
		return n, fmt.Errorf("read token stream: %w", err)
	}
	return n, nil
}

func (t *tokenMetricsReader) Close() error {
	t.finish()
	if err := t.src.Close(); err != nil {
		return fmt.Errorf("close token stream: %w", err)
	}
	return nil
}

func (t *tokenMetricsReader) Metrics() TokenMetrics {
	t.finish()
	return t.metrics
}

func (t *tokenMetricsReader) observe(chunk []byte) {
	switch t.mode {
	case tapSkip:
		return
	case tapDetect:
		t.detect(chunk)
	case tapSSE:
		t.observeSSE(chunk)
	case tapJSON:
		t.observeJSON(chunk)
	}
}

func (t *tokenMetricsReader) detect(chunk []byte) {
	if len(t.buf) == 0 {
		chunk = bytes.TrimLeft(chunk, " \t\r\n")
		if len(chunk) == 0 {
			return
		}
	}
	t.buf = append(t.buf, chunk...)
	if bytes.HasPrefix(t.buf, []byte("event:")) || bytes.HasPrefix(t.buf, []byte("data:")) {
		seed := t.buf
		t.buf = nil
		t.mode = tapSSE
		t.observeSSE(seed)
		return
	}
	if t.buf[0] == '{' {
		t.mode = tapJSON
		if len(t.buf) > maxTokenCaptureBytes {
			t.buf = nil
			t.mode = tapSkip
		}
		return
	}
	// Wait if the prefix could still turn into "event:" or "data:".
	if isShortPrefix(t.buf, []byte("event:")) || isShortPrefix(t.buf, []byte("data:")) {
		return
	}
	t.buf = nil
	t.mode = tapSkip
}

func isShortPrefix(prefix, target []byte) bool {
	return len(prefix) < len(target) && bytes.Equal(prefix, target[:len(prefix)])
}

func (t *tokenMetricsReader) observeJSON(chunk []byte) {
	if len(t.buf)+len(chunk) > maxTokenCaptureBytes {
		t.buf = nil
		t.mode = tapSkip
		return
	}
	t.buf = append(t.buf, chunk...)
}

func (t *tokenMetricsReader) observeSSE(chunk []byte) {
	for len(chunk) > 0 {
		nl := bytes.IndexByte(chunk, '\n')
		if nl < 0 {
			t.appendSSELine(chunk)
			return
		}
		t.appendSSELine(chunk[:nl])
		t.flushSSELine()
		chunk = chunk[nl+1:]
	}
}

func (t *tokenMetricsReader) appendSSELine(part []byte) {
	if t.dropLn {
		return
	}
	if len(t.line)+len(part) > maxSSELineBytes {
		t.line = nil
		t.dropLn = true
		return
	}
	t.line = append(t.line, part...)
}

func (t *tokenMetricsReader) flushSSELine() {
	if !t.dropLn && len(t.line) > 0 {
		line := bytes.TrimSpace(t.line)
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			payload = bytes.TrimSpace(payload)
			if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) && payload[0] == '{' {
				t.metrics.mergeMax(extractJSONMetrics(payload))
			}
		}
	}
	t.line = t.line[:0]
	t.dropLn = false
}

func (t *tokenMetricsReader) finish() {
	if t.done {
		return
	}
	t.done = true
	switch t.mode {
	case tapSSE:
		t.flushSSELine()
		t.line = nil
	case tapJSON:
		if len(t.buf) > 0 {
			t.metrics.mergeMax(extractJSONMetrics(bytes.TrimSpace(t.buf)))
		}
		t.buf = nil
	case tapDetect, tapSkip:
		t.buf = nil
	}
	t.metrics.finalize()
}

// writeMITMResponse streams resp onto conn, flushing every chunk immediately
// for streaming responses. onBodyDone runs after EOF is observed on resp.Body
// and before the final chunk terminator hits the wire, so audit/usage state is
// already committed when the client finishes reading the body.
func writeMITMResponse(conn io.Writer, req *http.Request, resp *http.Response, streaming bool, onBodyDone func()) error {
	if !streaming || !responseHasBody(req, resp) {
		if onBodyDone != nil {
			onBodyDone()
		}
		if err := resp.Write(conn); err != nil {
			return fmt.Errorf("write mitm response: %w", err)
		}
		return nil
	}
	chunked := req == nil || req.ProtoAtLeast(1, 1)
	if !chunked {
		resp.Close = true
	}
	bw := bufio.NewWriterSize(conn, streamChunkSize)
	if err := writeResponseHead(bw, resp, chunked); err != nil {
		return err
	}
	if err := streamResponseBody(bw, resp.Body, chunked); err != nil {
		return err
	}
	if onBodyDone != nil {
		onBodyDone()
	}
	return finishStreamResponse(bw, resp.Trailer, chunked)
}

func finishStreamResponse(bw *bufio.Writer, trailer http.Header, chunked bool) error {
	if !chunked {
		if err := bw.Flush(); err != nil {
			return fmt.Errorf("flush streamed response: %w", err)
		}
		return nil
	}
	if _, err := bw.WriteString("0\r\n"); err != nil {
		return fmt.Errorf("write final chunk: %w", err)
	}
	if len(trailer) > 0 {
		if err := trailer.Write(bw); err != nil {
			return fmt.Errorf("write response trailers: %w", err)
		}
	}
	if _, err := bw.WriteString("\r\n"); err != nil {
		return fmt.Errorf("write chunk terminator: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush streamed response: %w", err)
	}
	return nil
}

func writeResponseHead(bw *bufio.Writer, resp *http.Response, chunked bool) error {
	major, minor := resp.ProtoMajor, resp.ProtoMinor
	if major == 0 {
		major, minor = 1, 1
	}
	status := resp.Status
	if status == "" {
		status = strconv.Itoa(resp.StatusCode) + " " + http.StatusText(resp.StatusCode)
	}
	if _, err := fmt.Fprintf(bw, "HTTP/%d.%d %s\r\n", major, minor, status); err != nil {
		return fmt.Errorf("write response status: %w", err)
	}
	exclude := map[string]bool{
		"Content-Length":    true,
		"Transfer-Encoding": true,
	}
	if err := resp.Header.WriteSubset(bw, exclude); err != nil {
		return fmt.Errorf("write response headers: %w", err)
	}
	if resp.Close && resp.Header.Get("Connection") == "" {
		if _, err := bw.WriteString("Connection: close\r\n"); err != nil {
			return fmt.Errorf("write connection header: %w", err)
		}
	}
	if chunked {
		if _, err := bw.WriteString("Transfer-Encoding: chunked\r\n"); err != nil {
			return fmt.Errorf("write chunked header: %w", err)
		}
	}
	if _, err := bw.WriteString("\r\n"); err != nil {
		return fmt.Errorf("write header end: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush response head: %w", err)
	}
	return nil
}

func streamResponseBody(bw *bufio.Writer, body io.Reader, chunked bool) error {
	buf := make([]byte, streamChunkSize)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if err := writeStreamChunk(bw, buf[:n], chunked); err != nil {
				return err
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("read streamed response: %w", rerr)
		}
	}
}

func writeStreamChunk(bw *bufio.Writer, data []byte, chunked bool) error {
	if chunked {
		if _, err := fmt.Fprintf(bw, "%x\r\n", len(data)); err != nil {
			return fmt.Errorf("write chunk size: %w", err)
		}
	}
	if _, err := bw.Write(data); err != nil {
		return fmt.Errorf("write chunk data: %w", err)
	}
	if chunked {
		if _, err := bw.WriteString("\r\n"); err != nil {
			return fmt.Errorf("write chunk crlf: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush chunk: %w", err)
	}
	return nil
}

// copyFlushing streams src into w, flushing after each chunk so SSE and large
// forward-HTTP transfers never stall in the HTTP server's write buffer.
func copyFlushing(w http.ResponseWriter, src io.Reader) error {
	rc := http.NewResponseController(w)
	buf := make([]byte, streamChunkSize)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return fmt.Errorf("write http chunk: %w", werr)
			}
			if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				return fmt.Errorf("flush http chunk: %w", err)
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("read http stream: %w", rerr)
		}
	}
}
