package app

import (
	"context"
	"errors"
	"io"
	"net"
	"time"
)

// The service is available only on the API container's read-only socket
// mount. It has no command for mutating a database or running a batch.
type admissionSocket string

func (s admissionSocket) confirm(ctx context.Context, message string) error {
	if s == "" || len(message) > 128 {
		return errors.New("admission service unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", string(s))
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = c.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err = io.WriteString(c, message+"\n"); err != nil {
		return err
	}
	if err = c.(*net.UnixConn).CloseWrite(); err != nil {
		return err
	}
	reply, err := io.ReadAll(io.LimitReader(c, 4))
	if err != nil || string(reply) != "OK\n" || ctx.Err() != nil {
		return errors.New("unconfirmed deletion record")
	}
	return nil
}
