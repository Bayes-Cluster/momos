package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

type LocalForward struct {
	listener net.Listener
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
}

func ListenForward(ctx context.Context, runner Runner, listenAddr, targetAddr string) (*LocalForward, error) {
	if _, _, err := net.SplitHostPort(targetAddr); err != nil {
		return nil, fmt.Errorf("invalid forwarding target: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	f := &LocalForward{listener: listener, cancel: cancel, done: make(chan struct{})}
	go f.serve(ctx, runner, targetAddr)
	return f, nil
}

func (f *LocalForward) Addr() net.Addr {
	return f.listener.Addr()
}

func (f *LocalForward) Wait() error {
	<-f.done
	return f.err
}

func (f *LocalForward) Close() error {
	f.cancel()
	return f.Wait()
}

func (f *LocalForward) serve(ctx context.Context, runner Runner, targetAddr string) {
	defer close(f.done)
	defer f.listener.Close()
	stop := context.AfterFunc(ctx, func() { _ = f.listener.Close() })
	defer stop()
	var active sync.WaitGroup
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				f.err = fmt.Errorf("accept forwarded connection: %w", err)
			}
			f.cancel()
			break
		}
		active.Go(func() {
			defer conn.Close()
			dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
			remote, err := runner.DialContext(dialCtx, "tcp", targetAddr)
			cancel()
			if err != nil {
				return
			}
			defer remote.Close()
			stop := context.AfterFunc(ctx, func() {
				_ = conn.Close()
				_ = remote.Close()
			})
			defer stop()
			relay(conn, remote)
		})
	}
	active.Wait()
}

func relay(a, b net.Conn) {
	copyStream := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err == nil {
			if half, ok := dst.(interface{ CloseWrite() error }); ok {
				_ = half.CloseWrite()
				return
			}
		}
		_ = dst.Close()
		_ = src.Close()
	}
	var copying sync.WaitGroup
	copying.Go(func() { copyStream(a, b) })
	copyStream(b, a)
	copying.Wait()
}
