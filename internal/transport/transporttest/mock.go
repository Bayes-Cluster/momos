// Package transporttest provides a callback-based Runner for tests.
package transporttest

import (
	"context"
	"fmt"
	"io/fs"
	"net"

	"github.com/Bayes-Cluster/momos/internal/transport"
)

// MockRunner reports unexpected calls unless the operation has a callback.
// Set callbacks before use and synchronize shared state within callbacks.
type MockRunner struct {
	RunFunc         func(context.Context, string) (transport.ExecResult, error)
	UploadFunc      func(context.Context, []byte, string, fs.FileMode) error
	UploadFileFunc  func(context.Context, string, string, fs.FileMode) error
	DownloadFunc    func(context.Context, string) ([]byte, error)
	DialContextFunc func(context.Context, string, string) (net.Conn, error)
	CloseFunc       func() error
}

var _ transport.Runner = (*MockRunner)(nil)

func (m *MockRunner) Run(ctx context.Context, cmd string) (transport.ExecResult, error) {
	if m.RunFunc == nil {
		return transport.ExecResult{}, fmt.Errorf("unexpected mock exec %q", cmd)
	}
	return m.RunFunc(ctx, cmd)
}

func (m *MockRunner) Upload(ctx context.Context, content []byte, remotePath string, mode fs.FileMode) error {
	if m.UploadFunc == nil {
		return fmt.Errorf("unexpected mock upload %q", remotePath)
	}
	return m.UploadFunc(ctx, content, remotePath, mode)
}

func (m *MockRunner) UploadFile(ctx context.Context, localPath, remotePath string, mode fs.FileMode) error {
	if m.UploadFileFunc == nil {
		return fmt.Errorf("unexpected mock file upload %q", remotePath)
	}
	return m.UploadFileFunc(ctx, localPath, remotePath, mode)
}

func (m *MockRunner) Download(ctx context.Context, remotePath string) ([]byte, error) {
	if m.DownloadFunc == nil {
		return nil, fmt.Errorf("unexpected mock download %q", remotePath)
	}
	return m.DownloadFunc(ctx, remotePath)
}

func (m *MockRunner) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if m.DialContextFunc == nil {
		return nil, fmt.Errorf("unexpected mock dial %s %q", network, addr)
	}
	return m.DialContextFunc(ctx, network, addr)
}

func (m *MockRunner) Close() error {
	if m.CloseFunc == nil {
		return nil
	}
	return m.CloseFunc()
}
