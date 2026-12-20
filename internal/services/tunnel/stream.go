package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	t3Stream byte = iota + 1
	pairStream
	egressStream
)

const streamTimeout = 5 * time.Second

func muxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.AcceptBacklog = 32
	cfg.StreamOpenTimeout = streamTimeout
	cfg.StreamCloseTimeout = streamTimeout
	cfg.ConnectionWriteTimeout = streamTimeout
	cfg.LogOutput = io.Discard
	return cfg
}

func openStream(ctx context.Context, session *yamux.Session, kind byte) (net.Conn, error) {
	stream, err := session.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("open tunnel stream: %w", err)
	}
	deadline := time.Now().Add(streamTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	err = stream.SetWriteDeadline(deadline)
	if err == nil {
		_, err = stream.Write([]byte{kind})
	}
	if err == nil {
		err = stream.SetWriteDeadline(time.Time{})
	}
	if err != nil || ctx.Err() != nil {
		closeConn(stream)
		return nil, fmt.Errorf("initialize tunnel stream: %w", errors.Join(err, ctx.Err()))
	}
	return stream, nil
}

func readStreamKind(stream net.Conn) (byte, error) {
	if err := stream.SetReadDeadline(time.Now().Add(streamTimeout)); err != nil {
		return 0, fmt.Errorf("bound tunnel type read: %w", err)
	}
	var kind [1]byte
	if _, err := io.ReadFull(stream, kind[:]); err != nil {
		return 0, fmt.Errorf("read tunnel type: %w", err)
	}
	if err := stream.SetReadDeadline(time.Time{}); err != nil {
		return 0, fmt.Errorf("clear tunnel type deadline: %w", err)
	}
	return kind[0], nil
}

func closeConn(c io.Closer) {
	if err := c.Close(); err != nil {
		return
	}
}

func relay(a, b net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyTunnel(a, b)
	}()
	copyTunnel(b, a)
	<-done
}

func copyTunnel(dst, src net.Conn) {
	_, err := io.Copy(dst, src)
	if err != nil {
		closeConn(src)
		closeConn(dst)
		return
	}
	if half, ok := dst.(interface{ CloseWrite() error }); ok {
		if err := half.CloseWrite(); err == nil {
			return
		}
	}
	// Yamux Close closes the write side; its reader remains open.
	closeConn(dst)
}
