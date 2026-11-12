// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrNonLoopbackListen is returned when a Studio MCP listener is given a
// non-loopback TCP bind address without explicit override.
var ErrNonLoopbackListen = errors.New("nebula/mcp: refusing to bind MCP listener to non-loopback network address")

// Listener manages a local loopback TCP or Unix domain socket endpoint serving
// MCP JSON-RPC 2.0 sessions (such as `nebula edit --mcp-listen` paired with
// `nebula mcp --connect`).
type Listener struct {
	network   string
	addr      string
	unixPath  string
	ln        net.Listener
	srv       *Server
	closeOnce sync.Once
	done      chan struct{}
}

// ListenLoopback binds a local Unix domain socket (for example
// "/tmp/nebula.sock" or "unix:///tmp/nebula.sock") or a loopback TCP address
// (for example "127.0.0.1:0" or "127.0.0.1:9777") and serves incoming MCP
// client connections concurrently until Close or ctx cancellation.
func ListenLoopback(ctx context.Context, bindAddr string, srv *Server) (*Listener, error) {
	if srv == nil {
		return nil, errors.New("nebula/mcp: nil Server")
	}
	network, target, err := parseEndpoint(bindAddr)
	if err != nil {
		return nil, err
	}

	var unixPath string
	if network == "unix" {
		unixPath = filepath.Clean(target)
		// Remove stale socket file if it exists as a socket.
		if info, statErr := os.Lstat(unixPath); statErr == nil {
			if info.Mode()&os.ModeSocket == 0 {
				return nil, fmt.Errorf("nebula/mcp: %q already exists and is not a unix socket", unixPath)
			}
			_ = os.Remove(unixPath)
		}
	} else {
		if err := verifyLoopbackTCP(target); err != nil {
			return nil, err
		}
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, network, target)
	if err != nil {
		return nil, fmt.Errorf("nebula/mcp: listen %s %q: %w", network, target, err)
	}
	if unixPath != "" {
		_ = os.Chmod(unixPath, 0o600)
	}

	l := &Listener{
		network:  network,
		addr:     ln.Addr().String(),
		unixPath: unixPath,
		ln:       ln,
		srv:      srv,
		done:     make(chan struct{}),
	}

	go l.acceptLoop(ctx)
	return l, nil
}

// Addr returns the bound endpoint string suitable for passing to ConnectStdio
// or `nebula mcp --connect`.
func (l *Listener) Addr() string {
	if l.unixPath != "" {
		return l.unixPath
	}
	return l.addr
}

// Close stops accepting connections, closes active client sockets, and removes
// any Unix domain socket file.
func (l *Listener) Close() error {
	var err error
	l.closeOnce.Do(func() {
		err = l.ln.Close()
		<-l.done
		if l.unixPath != "" {
			_ = os.Remove(l.unixPath)
		}
	})
	return err
}

func (l *Listener) acceptLoop(ctx context.Context) {
	defer close(l.done)
	var (
		mu    sync.Mutex
		conns = make(map[net.Conn]struct{})
		wg    sync.WaitGroup
	)

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = l.ln.Close()
		case <-stopWatch:
		}
	}()

	defer func() {
		close(stopWatch)
		mu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}()

	for {
		conn, err := l.ln.Accept()
		if err != nil {
			return
		}
		mu.Lock()
		conns[conn] = struct{}{}
		mu.Unlock()

		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer func() {
				_ = c.Close()
				mu.Lock()
				delete(conns, c)
				mu.Unlock()
			}()
			_ = l.srv.ServeStdio(ctx, c, c)
		}(conn)
	}
}

// ConnectStdio dials a running local Nebula MCP endpoint (Unix socket or
// loopback TCP) and bridges stdio bidirectional streams until EOF or ctx
// cancellation. This powers `nebula mcp --connect <addr>` for MCP hosts that
// spawn stdio subprocesses.
func ConnectStdio(ctx context.Context, endpoint string, stdin io.Reader, stdout io.Writer) error {
	network, target, err := parseEndpoint(endpoint)
	if err != nil {
		return err
	}
	if network == "tcp" {
		if err := verifyLoopbackTCP(target); err != nil {
			return err
		}
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, network, target)
	if err != nil {
		return fmt.Errorf("nebula/mcp: connect %s %q: %w", network, target, err)
	}
	defer func() { _ = conn.Close() }()

	doneCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		<-doneCtx.Done()
		_ = conn.Close()
	}()

	stdinErrCh := make(chan error, 1)
	remoteErrCh := make(chan error, 1)
	go func() {
		_, cpErr := io.Copy(conn, stdin)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		stdinErrCh <- cpErr
	}()
	go func() {
		_, cpErr := io.Copy(stdout, conn)
		remoteErrCh <- cpErr
	}()

	var remoteErr, stdinErr error
	select {
	case remoteErr = <-remoteErrCh:
		cancel()
		stdinErr = <-stdinErrCh
	case stdinErr = <-stdinErrCh:
		if stdinErr != nil && !errors.Is(stdinErr, io.EOF) {
			cancel()
		}
		// stdin half-closed cleanly; wait for server to flush remaining replies before closing conn!
		remoteErr = <-remoteErrCh
		cancel()
	}
	if remoteErr != nil && !errors.Is(remoteErr, net.ErrClosed) && !errors.Is(remoteErr, io.EOF) {
		return remoteErr
	}
	if stdinErr != nil && !errors.Is(stdinErr, net.ErrClosed) && !errors.Is(stdinErr, io.EOF) {
		return stdinErr
	}
	return nil
}

func parseEndpoint(raw string) (network, target string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("nebula/mcp: empty endpoint address")
	}
	if strings.HasPrefix(trimmed, "unix://") {
		return "unix", strings.TrimPrefix(trimmed, "unix://"), nil
	}
	if strings.HasPrefix(trimmed, "tcp://") {
		return "tcp", strings.TrimPrefix(trimmed, "tcp://"), nil
	}
	if strings.Contains(trimmed, "/") || strings.Contains(trimmed, "\\") || strings.HasSuffix(trimmed, ".sock") {
		return "unix", trimmed, nil
	}
	return "tcp", trimmed, nil
}

func verifyLoopbackTCP(hostPort string) error {
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		return fmt.Errorf("nebula/mcp: invalid TCP host:port %q: %w", hostPort, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%w: %q (use 127.0.0.1:<port>, [::1]:<port>, or a unix socket path)", ErrNonLoopbackListen, hostPort)
	}
	return nil
}
