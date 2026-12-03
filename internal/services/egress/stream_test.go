package egress

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newStreamTestClient(t *testing.T, upstream *httptest.Server, rule Rule, secrets map[string]SecretBinding) (*Proxy, *http.Client) {
	t.Helper()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	rule.Hosts, rule.Ports, rule.Mode = []string{host}, []int{port}, ModeMITM
	ca, _, _, err := GenerateCA("Stream Test CA")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := NewProxy(Config{
		BlockPrivateIPs: boolPtr(false),
		ScrubResponses:  boolPtr(true),
		Rules:           []Rule{rule},
		Secrets:         secrets,
	}, Options{
		CA:          ca,
		UpstreamTLS: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: upstreamRoots(upstream)},
		AuditWriter: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	proxyURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM())
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		},
	}
	return proxy, client
}

// A MITM response must stream to the client before upstream closes, so large
// git packfiles never buffer in memory and SSE turns reach the sandbox as they
// are generated.
func TestProxyStreamsResponsesWithoutBufferingToEOF(t *testing.T) {
	const realKey = "sk-ant-streaming-secret-987654321"
	const phKey = "nightshift:secret:ANTHROPIC_API_KEY"

	releaseSecond := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream ResponseWriter is not a Flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, "data: {\"type\":\"delta\",\"text\":\"first-event-payload\"}\n\n"); err != nil {
			t.Error(err)
			return
		}
		flusher.Flush()

		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			return
		}
		if _, err := io.WriteString(w, "data: {\"usage\":{\"input_tokens\":120,\"output_tokens\":45},\"leak\":\""+realKey+"\"}\n\n"); err != nil {
			t.Error(err)
			return
		}
		flusher.Flush()
	}))
	defer upstream.Close()

	proxy, client := newStreamTestClient(t, upstream,
		Rule{Name: "anthropic", Secrets: []string{"ANTHROPIC_API_KEY"}},
		map[string]SecretBinding{"ANTHROPIC_API_KEY": {Placeholder: phKey, Value: realKey}},
	)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, upstream.URL+"/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", phKey)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Errorf("close body: %v", cerr)
		}
	}()

	// The first SSE event must arrive BEFORE upstream is allowed to finish.
	firstChunk := make(chan string, 1)
	firstErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 256)
		n, rerr := resp.Body.Read(buf)
		if rerr != nil {
			firstErr <- rerr
			return
		}
		firstChunk <- string(buf[:n])
	}()

	var gotFirst string
	select {
	case err := <-firstErr:
		t.Fatalf("reading first streamed chunk: %v", err)
	case gotFirst = <-firstChunk:
	case <-time.After(3 * time.Second):
		close(releaseSecond)
		t.Fatal("proxy buffered response until EOF instead of streaming first chunk")
	}
	if !strings.Contains(gotFirst, "first-event-payload") {
		t.Errorf("first streamed chunk = %q, want first-event-payload", gotFirst)
	}

	close(releaseSecond)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading remainder: %v", err)
	}
	full := gotFirst + string(rest)
	if strings.Contains(full, realKey) {
		t.Errorf("streamed response leaked real secret: %q", full)
	}
	if !strings.Contains(full, redactedMarker) {
		t.Errorf("streamed response missing %s: %q", redactedMarker, full)
	}

	an := proxy.Analytics(t.Context())
	if an.InputTokens != 120 || an.OutputTokens != 45 {
		t.Errorf("streamed SSE analytics = %+v, want input=120 output=45", an)
	}
}

// Connect/gRPC streaming protobuf replies (used by Devin GetChatMessage) must
// scrub and emit each envelope as it arrives instead of waiting for EOF.
func TestProtoEnvelopeStreamScrubsFrameByFrame(t *testing.T) {
	releaseSecond := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream ResponseWriter is not a Flusher")
			return
		}
		w.Header().Set("Content-Type", "application/connect+proto")
		frame1 := envelope(t, 0, field(1, append(field(2, []byte("alice@example.com")), field(7, []byte("tok "+longDevinKey()))...)))
		if _, err := w.Write(frame1); err != nil {
			t.Error(err)
			return
		}
		flusher.Flush()

		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			return
		}
		frame2 := envelope(t, flagEndStream, []byte(`{"done":true}`))
		if _, err := w.Write(frame2); err != nil {
			t.Error(err)
		}
		flusher.Flush()
	}))
	defer upstream.Close()

	_, client := newStreamTestClient(t, upstream,
		Rule{
			Name: "devin", Methods: []string{"POST"}, Secrets: []string{"DEVIN_API_KEY"},
			ProtoBodies: true, ProtoEmail: "nightshift@proxy.local",
		},
		map[string]SecretBinding{"DEVIN_API_KEY": {Placeholder: phDevin, Value: longDevinKey()}},
	)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, upstream.URL+"/chat", bytes.NewReader(envelope(t, 0, field(1, field(3, []byte(phDevin))))))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/connect+proto")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Errorf("close body: %v", cerr)
		}
	}()

	frame1Ch := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		var hdr [envelopeHeader]byte
		if _, err := io.ReadFull(resp.Body, hdr[:]); err != nil {
			errCh <- err
			return
		}
		n := int(hdr[1])<<24 | int(hdr[2])<<16 | int(hdr[3])<<8 | int(hdr[4])
		payload := make([]byte, n)
		if _, err := io.ReadFull(resp.Body, payload); err != nil {
			errCh <- err
			return
		}
		frame1Ch <- payload
	}()

	var payload1 []byte
	select {
	case err := <-errCh:
		t.Fatalf("reading first protobuf frame: %v", err)
	case payload1 = <-frame1Ch:
	case <-time.After(3 * time.Second):
		close(releaseSecond)
		t.Fatal("proxy buffered Connect stream until EOF instead of forwarding frame 1")
	}

	if got := string(lookup(t, payload1, 1, 2)); got != "nightshift@proxy.local" {
		t.Errorf("frame 1 email = %q, want nightshift@proxy.local", got)
	}
	if got := string(lookup(t, payload1, 1, 7)); got != "tok "+redactedMarker {
		t.Errorf("frame 1 secret = %q, want scrubbed", got)
	}

	close(releaseSecond)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading frame 2: %v", err)
	}
	flags, payload2, trailing, ok := splitFrame(rest)
	if !ok || len(trailing) != 0 || flags != flagEndStream || string(payload2) != `{"done":true}` {
		t.Errorf("frame 2 = (ok=%v flags=%d payload=%q trailing=%d)", ok, flags, payload2, len(trailing))
	}
}

type chunkedTestReader struct {
	chunks [][]byte
	idx    int
}

func (r *chunkedTestReader) Read(p []byte) (int, error) {
	for r.idx < len(r.chunks) {
		c := r.chunks[r.idx]
		if len(c) == 0 {
			r.idx++
			continue
		}
		n := copy(p, c)
		r.chunks[r.idx] = c[n:]
		return n, nil
	}
	return 0, io.EOF
}

func (r *chunkedTestReader) Close() error { return nil }

// Secrets split at any offset across arbitrary chunk boundaries (including
// raw, base64, overlapping prefix forms, and false-positive 4-byte prefixes)
// must always be redacted cleanly without leaking any fragment.
func TestScrubReaderRedactsSecretsSplitAcrossChunkBoundaries(t *testing.T) {
	val := "sk-ant-" + strings.Repeat("b", 24)
	b64 := base64.StdEncoding.EncodeToString([]byte(val))
	eng := newSecretEngine(map[string]SecretBinding{
		"API_KEY": {Placeholder: "nightshift:secret:API_KEY", Value: val},
	}, nil, nil)

	// Include a false-positive 4-byte prefix ("sk-a"), the raw secret, and its base64 form.
	input := []byte("prefix sk-anything middle " + val + " gap " + b64 + " suffix")
	want := []byte("prefix sk-anything middle " + redactedMarker + " gap " + redactedMarker + " suffix")

	for _, chunkSize := range []int{1, 2, 3, 4, 5, 7, 13, 32, len(input)} {
		var chunks [][]byte
		for i := 0; i < len(input); i += chunkSize {
			chunks = append(chunks, input[i:min(len(input), i+chunkSize)])
		}
		sr := newScrubReader(&chunkedTestReader{chunks: chunks}, eng.scrubForms, eng.maxFormLen)
		got, err := io.ReadAll(sr)
		if err != nil {
			t.Fatalf("chunkSize=%d: %v", chunkSize, err)
		}
		if err := sr.Close(); err != nil {
			t.Fatalf("chunkSize=%d close: %v", chunkSize, err)
		}
		if !sr.Scrubbed() {
			t.Errorf("chunkSize=%d: Scrubbed() = false, want true", chunkSize)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("chunkSize=%d:\ngot:  %q\nwant: %q", chunkSize, got, want)
		}
	}
}

// Large binary responses (like git-upload-pack) must stream end-to-end with
// secret scrubbing active and without dropping or corrupting data.
func TestProxyStreamsLargeBinaryResponseWithScrubbing(t *testing.T) {
	sampleVal := "ghp_" + strings.Repeat("9", 30)
	const phToken = "nightshift:secret:GITHUB_TOKEN"
	const totalChunks = 256 // 256 * 32 KiB = 8 MiB
	block := bytes.Repeat([]byte{0x50, 0x41, 0x43, 0x4b, 0x00, 0x01, 0x02, 0x03}, (32<<10)/8)

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		for i := range totalChunks {
			if i == totalChunks/2 {
				if _, err := io.WriteString(w, sampleVal); err != nil {
					return
				}
			}
			if _, err := w.Write(block); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	proxy, client := newStreamTestClient(t, upstream,
		Rule{Name: "github", Methods: []string{"POST"}, Secrets: []string{"GITHUB_TOKEN"}},
		map[string]SecretBinding{"GITHUB_TOKEN": {Placeholder: phToken, Value: sampleVal}},
	)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, upstream.URL+"/repo.git/git-upload-pack", strings.NewReader("want"))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("x-access-token", phToken)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("large git fetch failed: %v", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Errorf("close body: %v", cerr)
		}
	}()

	var totalBytes int64
	var sawRedacted, sawLeak bool
	var window []byte
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			totalBytes += int64(n)
			window = append(window, buf[:n]...)
			if bytes.Contains(window, []byte(redactedMarker)) {
				sawRedacted = true
			}
			if bytes.Contains(window, []byte(sampleVal)) {
				sawLeak = true
			}
			keep := min(len(window), len(sampleVal))
			copy(window, window[len(window)-keep:])
			window = window[:keep]
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("reading large response: %v", rerr)
		}
	}

	wantBytes := int64(totalChunks*len(block) + len(redactedMarker))
	if totalBytes != wantBytes {
		t.Errorf("received %d bytes, want %d", totalBytes, wantBytes)
	}
	if sawLeak || !sawRedacted {
		t.Errorf("sawLeak=%v sawRedacted=%v, want false/true", sawLeak, sawRedacted)
	}
	events := proxy.Events()
	if len(events) == 0 || !events[len(events)-1].Scrubbed {
		t.Errorf("audit event did not record Scrubbed=true: %+v", events)
	}
}

func TestTokenMetricsReaderStreamsSSEAndSkipsBinary(t *testing.T) {
	sse := "event: message_start\ndata: {\"message\":{\"model\":\"claude-opus\",\"usage\":{\"input_tokens\":100}}}\n\n" +
		"event: message_delta\ndata: {\"usage\":{\"output_tokens\":25,\"cache_read_input_tokens\":500}}\n\n"
	var chunks [][]byte
	for i := 0; i < len(sse); i += 7 {
		chunks = append(chunks, []byte(sse[i:min(len(sse), i+7)]))
	}
	tap := newTokenMetricsReader(&chunkedTestReader{chunks: chunks}, "")
	if _, err := io.ReadAll(tap); err != nil {
		t.Fatal(err)
	}
	if err := tap.Close(); err != nil {
		t.Fatal(err)
	}
	got := tap.Metrics()
	if got.Model != "claude-opus" || got.Input != 100 || got.Output != 25 || got.CacheRead != 500 || got.Total != 625 {
		t.Errorf("SSE metrics = %+v", got)
	}

	// Binary responses must switch to skip mode with zero buffered bytes.
	bin := newTokenMetricsReader(io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{0x00, 0xff}, 1024))), "application/x-git-upload-pack-result")
	if _, err := io.ReadAll(bin); err != nil {
		t.Fatal(err)
	}
	if bin.mode != tapSkip || len(bin.buf) != 0 {
		t.Errorf("binary tap mode=%v bufLen=%d, want skip/0", bin.mode, len(bin.buf))
	}
}
