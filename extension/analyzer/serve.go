package analyzer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

const (
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 2 * time.Second
)

// Serve serves h on addr until ctx is done, then shuts the server down,
// waiting up to two seconds for requests in progress. h is usually a
// Recorder's Handler, or an app's handler that serves several.
//
// The analysis shows whole conversations, so Serve fails unless the
// listener is bound to a loopback address: "localhost:9000" and
// "127.0.0.1:0" serve, ":9000" does not, since it listens on every
// interface.
//
// url is the server's base URL without a trailing slash, with the port
// chosen when addr's is 0. wait blocks until the server has shut down, or
// failed, and returns why it failed; cancel ctx before calling it.
func Serve(ctx context.Context, addr string, h http.Handler) (url string, wait func() error, err error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return "", nil, fmt.Errorf("analyzer: %w", err)
	}
	if tcp, ok := ln.Addr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
		return "", nil, errors.Join(
			fmt.Errorf("analyzer: %s listens on %s, not on a loopback address", addr, ln.Addr()),
			ln.Close(),
		)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: readHeaderTimeout}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	done := make(chan struct{})
	var serveErr error
	go func() {
		defer close(done)
		select {
		case err := <-served:
			serveErr = fmt.Errorf("analyzer: serve: %w", err)
		case <-ctx.Done():
			serveErr = shutdown(context.WithoutCancel(ctx), srv)
			if err := <-served; !errors.Is(err, http.ErrServerClosed) {
				serveErr = errors.Join(serveErr, fmt.Errorf("analyzer: serve: %w", err))
			}
		}
	}()
	wait = func() error {
		<-done
		return serveErr
	}
	return "http://" + ln.Addr().String(), wait, nil
}

// shutdown closes the connections Shutdown could not close in time, so no
// request outlives the server.
func shutdown(ctx context.Context, srv *http.Server) error {
	ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return errors.Join(fmt.Errorf("analyzer: shutdown: %w", err), srv.Close())
	}
	return nil
}
