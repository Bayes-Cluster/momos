package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func withSFTP[T any](ctx context.Context, sshClient *SSHClient, use func(*sftp.Client) (T, error)) (T, error) {
	return withSession(ctx, sshClient, func(session *ssh.Session) (T, error) {
		var zero T
		in, err := session.StdinPipe()
		if err != nil {
			return zero, err
		}
		out, err := session.StdoutPipe()
		if err != nil {
			return zero, err
		}
		if err := session.RequestSubsystem("sftp"); err != nil {
			return zero, err
		}
		client, err := sftp.NewClientPipe(out, in)
		if err != nil {
			return zero, err
		}
		defer func() {
			// Tear down the SSH channel before waiting for the SFTP reader.
			_ = session.Close()
			_ = client.Close()
		}()
		return use(client)
	})
}

func (s *SSHClient) Upload(ctx context.Context, content []byte, remotePath string, mode fs.FileMode) error {
	return s.upload(ctx, bytes.NewReader(bytes.Clone(content)), remotePath, mode)
}

func (s *SSHClient) UploadFile(ctx context.Context, localPath, remotePath string, mode fs.FileMode) error {
	file, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer file.Close()
	return s.upload(ctx, file, remotePath, mode)
}

func (s *SSHClient) upload(ctx context.Context, content io.Reader, remotePath string, mode fs.FileMode) error {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tempPath := path.Join(path.Dir(remotePath), ".momos-upload-"+hex.EncodeToString(random[:]))
	_, err := withSFTP(ctx, s, func(client *sftp.Client) (struct{}, error) {
		var zero struct{}
		file, err := client.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return zero, err
		}
		renamed := false
		defer func() {
			if !renamed {
				_ = client.Remove(tempPath)
			}
		}()
		writeErr := file.Chmod(mode.Perm())
		if writeErr == nil {
			_, writeErr = io.Copy(file, content)
		}
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return zero, err
		}
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if _, ok := client.HasExtension("posix-rename@openssh.com"); ok {
			err = client.PosixRename(tempPath, remotePath)
		} else {
			err = client.Rename(tempPath, remotePath)
		}
		renamed = err == nil
		return zero, err
	})
	if err != nil {
		return fmt.Errorf("SFTP upload %s: %w", remotePath, err)
	}
	return nil
}

func (s *SSHClient) Download(ctx context.Context, remotePath string) ([]byte, error) {
	data, err := withSFTP(ctx, s, func(client *sftp.Client) ([]byte, error) {
		file, err := client.Open(remotePath)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(file)
		return data, errors.Join(readErr, file.Close())
	})
	if err != nil {
		return nil, fmt.Errorf("SFTP download %s: %w", remotePath, err)
	}
	return data, nil
}
