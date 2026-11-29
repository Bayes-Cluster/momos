package transport

import (
	"context"
	"io/fs"
	"net"
)

type Runner interface {
	Run(ctx context.Context, cmd string) (ExecResult, error)
	Upload(ctx context.Context, content []byte, remotePath string, mode fs.FileMode) error
	UploadFile(ctx context.Context, localPath, remotePath string, mode fs.FileMode) error
	Download(ctx context.Context, remotePath string) ([]byte, error)
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Close() error
}

// ExecResult reports the remote command's status. A nonzero exit code is
// distinct from a transport error, which means the status could not be read.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}
