package acpworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// rpcMessage is one JSON-RPC 2.0 message in either direction.
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("agent error %d: %s", e.Code, e.Message) }

// rpcHandler answers what the agent sends. A notification has no id and
// gets no answer; a request's return value is its result.
type rpcHandler interface {
	notify(method string, params json.RawMessage)
	request(method string, params json.RawMessage) (any, error)
	logf(format string, args ...any)
}

// rpcConn is a JSON-RPC connection over a pair of pipes, as ACP runs on stdio.
type rpcConn struct {
	out     io.Writer
	handler rpcHandler

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcMessage
	closed  error
	done    chan struct{}
}

func newRPCConn(out io.Writer, in io.Reader, h rpcHandler) *rpcConn {
	c := &rpcConn{out: out, handler: h, pending: map[int64]chan rpcMessage{}, done: make(chan struct{})}
	go c.read(in)
	return c
}

// maxMessage bounds one line the agent writes.
const maxMessage = 64 << 20

func (c *rpcConn) read(in io.Reader) {
	r := bufio.NewReaderSize(in, 1<<20)
	var failure error
	for {
		line, err := readLine(r)
		if len(line) > 0 {
			var m rpcMessage
			if json.Unmarshal(line, &m) == nil {
				c.dispatch(m)
			}
		}
		if err != nil {
			failure = err
			break
		}
	}
	c.mu.Lock()
	if errors.Is(failure, io.EOF) {
		failure = errors.New("the agent closed its output")
	}
	c.closed = failure
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	close(c.done)
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > maxMessage {
			return nil, errors.New("the agent wrote a message that is too long")
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return line, fmt.Errorf("read the agent's output: %w", err)
		}
		return line, nil
	}
}

func (c *rpcConn) dispatch(m rpcMessage) {
	switch {
	case m.Method != "" && len(m.ID) > 0:
		go c.answer(m)
	case m.Method != "":
		c.handler.notify(m.Method, m.Params)
	default:
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

// answer replies to a request the agent made of the client.
func (c *rpcConn) answer(m rpcMessage) {
	result, err := c.handler.request(m.Method, m.Params)
	reply := rpcMessage{JSONRPC: jsonrpcVersion, ID: m.ID}
	if err != nil {
		reply.Error = &rpcError{Code: -32601, Message: err.Error()}
	} else if raw, mErr := json.Marshal(result); mErr == nil {
		reply.Result = raw
	} else {
		reply.Error = &rpcError{Code: -32603, Message: mErr.Error()}
	}
	if err := c.send(reply); err != nil {
		c.handler.logf("could not answer %s: %v", m.Method, err)
	}
}

func (c *rpcConn) send(m rpcMessage) error {
	m.JSONRPC = jsonrpcVersion
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode a message: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed != nil {
		return c.closed
	}
	if _, err := c.out.Write(append(raw, '\n')); err != nil {
		return fmt.Errorf("write to the agent: %w", err)
	}
	return nil
}

// call makes a request of the agent and waits for its answer.
func (c *rpcConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}
	ch := make(chan rpcMessage, 1)
	c.mu.Lock()
	if c.closed != nil {
		c.mu.Unlock()
		return nil, c.closed
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	idRaw, err := json.Marshal(id)
	if err != nil {
		c.forget(id)
		return nil, fmt.Errorf("encode the request id: %w", err)
	}
	if err := c.send(rpcMessage{ID: idRaw, Method: method, Params: raw}); err != nil {
		c.forget(id)
		return nil, err
	}
	select {
	case m, ok := <-ch:
		if !ok {
			return nil, c.failure()
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %w", method, m.Error)
		}
		return m.Result, nil
	case <-ctx.Done():
		c.forget(id)
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// tell sends a notification.
func (c *rpcConn) tell(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("encode %s: %w", method, err)
	}
	return c.send(rpcMessage{Method: method, Params: raw})
}

func (c *rpcConn) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *rpcConn) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed != nil {
		return c.closed
	}
	return errors.New("the agent connection closed")
}
