package main

import (
	"context"
	"errors"
	"net"
	"time"
)

// rpc sends one JSON document to a device and returns its JSON answer. It is
// the seam between the protocols (what to ask) and the transports (how to
// carry it): legacy Kasa over obfuscated TCP, or either protocol over KLAP.
type rpc interface {
	Do(ctx context.Context, req []byte) ([]byte, error)
	Close()
}

// ioTimeout bounds one network operation when the context has no earlier
// deadline.
const ioTimeout = 8 * time.Second

// deadlineFor returns the earlier of the context's deadline and now+d.
func deadlineFor(ctx context.Context, d time.Duration) time.Time {
	dl := time.Now().Add(d)
	if cd, ok := ctx.Deadline(); ok && cd.Before(dl) {
		return cd
	}
	return dl
}

// tcpRPC speaks the legacy Kasa protocol: one short TCP connection per
// request (the devices close it after the answer).
type tcpRPC struct{ addr string }

func (t *tcpRPC) Close() {}

func (t *tcpRPC) Do(ctx context.Context, req []byte) ([]byte, error) {
	d := net.Dialer{Timeout: ioTimeout}
	conn, err := d.DialContext(ctx, "tcp", t.addr)
	if err != nil {
		return nil, unreachable(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadlineFor(ctx, ioTimeout))
	// The context cancels a blocked read by closing the connection.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write(xorFrame(req)); err != nil {
		return nil, unreachable(err)
	}
	out, err := readXORFrame(conn)
	if err != nil {
		return nil, unreachable(err)
	}
	return out, nil
}

// unreachableError wraps a transport failure: the device did not answer (as
// opposed to answering with an error).
type unreachableError struct{ err error }

func (e *unreachableError) Error() string { return "device not reachable: " + e.err.Error() }
func (e *unreachableError) Unwrap() error { return e.err }

func unreachable(err error) error {
	var u *unreachableError
	if errors.As(err, &u) {
		return err
	}
	return &unreachableError{err: err}
}

func isUnreachable(err error) bool {
	var u *unreachableError
	return errors.As(err, &u)
}
