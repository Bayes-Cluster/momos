package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	dialTimeout = 15 * time.Second
	directProbe = 3 * time.Second
)

type SSHConfig struct {
	Host            string
	User            string
	KeyPath         string
	Port            int
	HostKeyCallback ssh.HostKeyCallback
}

type SSHClient struct {
	client *ssh.Client
}

var _ Runner = (*SSHClient)(nil)

type dialFunc func(context.Context, string, string) (net.Conn, error)

func Dial(ctx context.Context, cfg SSHConfig) (*SSHClient, error) {
	return dialSSH(ctx, cfg, (&net.Dialer{}).DialContext)
}

// DialProxyJump makes an end-to-end SSH connection. The jump SSH server
// opens the TCP connection to the guest, and the guest authenticates locally.
func DialProxyJump(ctx context.Context, cfg SSHConfig, jump Runner, mode string) (*SSHClient, error) {
	switch mode {
	case "false":
		return Dial(ctx, cfg)
	case "", "auto":
		probeBudget := directProbe
		if deadline, ok := ctx.Deadline(); ok && jump != nil {
			probeBudget = min(probeBudget, time.Until(deadline)/2)
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeBudget)
		client, directErr := Dial(probeCtx, cfg)
		cancel()
		if directErr == nil {
			return client, nil
		}
		if jump == nil {
			return nil, directErr
		}
		client, err := dialSSH(ctx, cfg, jump.DialContext)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("direct SSH: %w", directErr), fmt.Errorf("proxy jump: %w", err))
		}
		return client, nil
	case "true":
		if jump == nil {
			return nil, errors.New("proxy jump requires a connected jump host")
		}
		return dialSSH(ctx, cfg, jump.DialContext)
	default:
		return nil, fmt.Errorf("invalid proxyJump mode %q", mode)
	}
}

func dialSSH(ctx context.Context, cfg SSHConfig, connect dialFunc) (*SSHClient, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.Host == "" || cfg.User == "" || cfg.Port < 1 || cfg.Port > 65535 {
		return nil, errors.New("SSH requires a host, user, and valid port")
	}
	address := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	verify := cfg.HostKeyCallback
	if verify == nil {
		var err error
		verify, err = knownHostVerifier()
		if err != nil {
			return nil, err
		}
	}
	paths, err := identityPaths(cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	keys, keyErr := loadKeys(paths, cfg.KeyPath != "")
	var encrypted *ssh.PassphraseMissingError
	if cfg.KeyPath != "" && keyErr != nil && !errors.As(keyErr, &encrypted) {
		return nil, keyErr
	}
	var agentClient agent.Agent
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
		if err == nil {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			agentClient = agent.NewClient(conn)
		} else {
			keyErr = errors.Join(keyErr, fmt.Errorf("connect to SSH agent: %w", err))
		}
	}
	if len(keys) == 0 && agentClient == nil {
		return nil, errors.Join(errors.New("no SSH identities available"), keyErr)
	}
	auth := ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
		var agentKeys []ssh.Signer
		var agentErr error
		if agentClient != nil {
			agentKeys, agentErr = agentClient.Signers()
		}
		if len(keys)+len(agentKeys) == 0 {
			return nil, errors.Join(errors.New("no usable SSH identities"), keyErr, agentErr)
		}
		if cfg.KeyPath != "" {
			return append(keys, agentKeys...), nil
		}
		return append(agentKeys, keys...), nil
	})
	conn, err := connect(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", address, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	clientConn, channels, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            []ssh.AuthMethod{auth},
		HostKeyCallback: verify,
	})
	stop()
	if ctx.Err() != nil {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SSH handshake with %s: %w", address, err)
	}
	return &SSHClient{client: ssh.NewClient(clientConn, channels, requests)}, nil
}

func knownHostVerifier() (ssh.HostKeyCallback, error) {
	paths := []string{"/etc/ssh/ssh_known_hosts", "/etc/ssh/ssh_known_hosts2"}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".ssh", "known_hosts"), filepath.Join(home, ".ssh", "known_hosts2"))
	}
	var existing []string
	for _, path := range paths {
		_, err := os.Stat(path)
		switch {
		case err == nil:
			existing = append(existing, path)
		case !errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("read SSH host key database %s: %w", path, err)
		}
	}
	return knownhosts.New(existing...)
}

// NewGuestHostKeyVerifier respects known_hosts and pins newly cloned guests'
// keys in memory for the lifetime of the caller.
func NewGuestHostKeyVerifier() (ssh.HostKeyCallback, error) {
	verify, err := knownHostVerifier()
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	pinned := make(map[string]ssh.PublicKey)
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		if err := verify(host, remote, key); err != nil {
			var unknown *knownhosts.KeyError
			if !errors.As(err, &unknown) || len(unknown.Want) != 0 {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			if expected, ok := pinned[host]; ok {
				return ssh.FixedHostKey(expected)(host, remote, key)
			}
			pinned[host] = key
		}
		return nil
	}, nil
}

func identityPaths(explicit string) ([]string, error) {
	if explicit != "" && !strings.HasPrefix(explicit, "~/") {
		return []string{explicit}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		if explicit != "" {
			return nil, err
		}
		return nil, nil
	}
	if explicit != "" {
		return []string{filepath.Join(home, explicit[2:])}, nil
	}
	dir := filepath.Join(home, ".ssh")
	return []string{filepath.Join(dir, "id_ed25519"), filepath.Join(dir, "id_rsa")}, nil
}

func loadKeys(paths []string, explicit bool) ([]ssh.Signer, error) {
	var keys []ssh.Signer
	var keyErr error
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err == nil {
			var key ssh.Signer
			key, err = ssh.ParsePrivateKey(data)
			if err == nil {
				keys = append(keys, key)
			}
		}
		if err != nil && (explicit || !errors.Is(err, os.ErrNotExist)) {
			keyErr = errors.Join(keyErr, fmt.Errorf("load SSH identity %s: %w", path, err))
		}
	}
	return keys, keyErr
}

func (s *SSHClient) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return s.client.DialContext(ctx, network, addr)
}

func (s *SSHClient) Close() error {
	return s.client.Close()
}

func (s *SSHClient) Run(ctx context.Context, cmd string) (ExecResult, error) {
	result, err := withSession(ctx, s, func(session *ssh.Session) (ExecResult, error) {
		var stdout, stderr bytes.Buffer
		session.Stdout, session.Stderr = &stdout, &stderr
		err := session.Run(cmd)
		result := ExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
		if err != nil {
			var exit *ssh.ExitError
			if errors.As(err, &exit) {
				result.ExitCode = exit.ExitStatus()
				return result, nil
			}
		}
		return result, err
	})
	if err != nil {
		result.ExitCode = -1
		return result, fmt.Errorf("SSH exec: %w", err)
	}
	return result, nil
}

// SSH session creation and requests do not take a context. A canceled call
// returns promptly, and the worker closes any channel that opens afterward.
func withSession[T any](ctx context.Context, client *SSHClient, use func(*ssh.Session) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		session, err := client.client.NewSession()
		if err != nil {
			done <- outcome{err: err}
			return
		}
		defer session.Close()
		if err := ctx.Err(); err != nil {
			done <- outcome{err: err}
			return
		}
		stop := context.AfterFunc(ctx, func() { _ = session.Close() })
		defer stop()
		value, err := use(session)
		done <- outcome{value: value, err: err}
	}()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case result := <-done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return result.value, result.err
	}
}
