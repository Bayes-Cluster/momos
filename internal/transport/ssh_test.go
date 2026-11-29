package transport_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Bayes-Cluster/momos/internal/transport"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

func testKey(t *testing.T) (ssh.Signer, ed25519.PrivateKey) {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return signer, privateKey
}

func writeKey(t *testing.T, name string, privateKey ed25519.PrivateKey) string {
	t.Helper()
	key, err := ssh.MarshalPrivateKey(privateKey, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, pem.EncodeToMemory(key), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sshServer(t *testing.T, allowed ssh.PublicKey, targets map[string]string) (string, ssh.PublicKey) {
	t.Helper()
	hostKey, _ := testKey(t)
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) != string(allowed.Marshal()) {
				return nil, errors.New("test key not authorized")
			}
			return nil, nil
		},
	}
	config.AddHostKey(hostKey)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSSH(conn, config, targets)
		}
	}()
	return listener.Addr().String(), hostKey.PublicKey()
}

func serveSSH(conn net.Conn, config *ssh.ServerConfig, targets map[string]string) {
	defer conn.Close()
	server, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer server.Close()
	go ssh.DiscardRequests(requests)
	files := sftp.InMemHandler()
	for incoming := range channels {
		switch incoming.ChannelType() {
		case "session":
			channel, requests, err := incoming.Accept()
			if err == nil {
				go serveSession(channel, requests, files)
			}
		case "direct-tcpip":
			var request struct {
				Host     string
				Port     uint32
				From     string
				FromPort uint32
			}
			if err := ssh.Unmarshal(incoming.ExtraData(), &request); err != nil {
				_ = incoming.Reject(ssh.Prohibited, "invalid request")
				continue
			}
			address := net.JoinHostPort(request.Host, strconv.Itoa(int(request.Port)))
			target, ok := targets[address]
			if !ok {
				_ = incoming.Reject(ssh.Prohibited, "unmapped destination")
				continue
			}
			remote, err := net.Dial("tcp", target)
			if err != nil {
				_ = incoming.Reject(ssh.ConnectionFailed, "cannot reach destination")
				continue
			}
			channel, requests, err := incoming.Accept()
			if err != nil {
				_ = remote.Close()
				continue
			}
			go ssh.DiscardRequests(requests)
			go func() {
				defer remote.Close()
				defer channel.Close()
				done := make(chan struct{})
				go func() {
					_, _ = io.Copy(remote, channel)
					_ = remote.(*net.TCPConn).CloseWrite()
					close(done)
				}()
				_, _ = io.Copy(channel, remote)
				_ = channel.CloseWrite()
				<-done
			}()
		default:
			_ = incoming.Reject(ssh.UnknownChannelType, "unsupported channel")
		}
	}
}

func serveSession(channel ssh.Channel, requests <-chan *ssh.Request, files sftp.Handlers) {
	defer channel.Close()
	for request := range requests {
		var value struct{ Name string }
		if err := ssh.Unmarshal(request.Payload, &value); err != nil {
			_ = request.Reply(false, nil)
			continue
		}
		switch {
		case request.Type == "subsystem" && value.Name == "sftp":
			_ = request.Reply(true, nil)
			server := sftp.NewRequestServer(channel, files)
			_ = server.Serve()
			_ = server.Close()
			return
		case request.Type == "exec":
			_ = request.Reply(true, nil)
			switch value.Name {
			case "block":
				continue
			case "fail":
				_, _ = io.WriteString(channel.Stderr(), "remote error")
				_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{17}))
			default:
				_, _ = io.WriteString(channel, value.Name)
				_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
			}
			return
		default:
			_ = request.Reply(false, nil)
		}
	}
}

func configFor(t *testing.T, address, keyPath string, hostKey ssh.PublicKey) transport.SSHConfig {
	t.Helper()
	host, rawPort, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	return transport.SSHConfig{
		Host: host, Port: port, User: "momos", KeyPath: keyPath,
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	}
}

func dial(t *testing.T, cfg transport.SSHConfig) transport.Runner {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := transport.Dial(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestSSHExecReportsExitAndCancelsSession(t *testing.T) {
	clientKey, privateKey := testKey(t)
	addr, hostKey := sshServer(t, clientKey.PublicKey(), nil)
	client := dial(t, configFor(t, addr, writeKey(t, "client", privateKey), hostKey))
	ctx := context.Background()
	res, err := client.Run(ctx, "fail")
	if err != nil || res.ExitCode != 17 || res.Stderr != "remote error" {
		t.Fatalf("Run(fail) = %+v, %v", res, err)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := client.Run(cancelCtx, "block"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run(block) = %v", err)
	}
	res, err = client.Run(ctx, "still usable")
	if err != nil || res.ExitCode != 0 || res.Stdout != "still usable" {
		t.Fatalf("Run after cancellation = %+v, %v", res, err)
	}
}

func TestSFTPRoundTripAndOverwrite(t *testing.T) {
	clientKey, privateKey := testKey(t)
	addr, hostKey := sshServer(t, clientKey.PublicKey(), nil)
	client := dial(t, configFor(t, addr, writeKey(t, "client", privateKey), hostKey))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Upload(ctx, []byte("first"), "/image", 0600); err != nil {
		t.Fatal(err)
	}
	got, err := client.Download(ctx, "/image")
	if err != nil || string(got) != "first" {
		t.Fatalf("Download = %q, %v", got, err)
	}
	path := filepath.Join(t.TempDir(), "local")
	if err := os.WriteFile(path, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := client.UploadFile(ctx, path, "/image", 0644); err != nil {
		t.Fatal(err)
	}
	got, err = client.Download(ctx, "/image")
	if err != nil || string(got) != "second" {
		t.Fatalf("Download after replacement = %q, %v", got, err)
	}
	if _, err := client.Download(ctx, "/missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing Download = %v", err)
	}
}

func TestProxyJumpFallsBackAfterDirectDialFailure(t *testing.T) {
	clientKey, privateKey := testKey(t)
	guest, guestKey := sshServer(t, clientKey.PublicKey(), nil)
	unreachable, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	guestAlias := unreachable.Addr().String()
	defer unreachable.Close()
	jumpAddr, jumpKey := sshServer(t, clientKey.PublicKey(), map[string]string{guestAlias: guest})
	keyPath := writeKey(t, "client", privateKey)
	jump := dial(t, configFor(t, jumpAddr, keyPath, jumpKey))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := configFor(t, guestAlias, keyPath, guestKey)
	directCtx, cancelDirect := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelDirect()
	if client, err := transport.DialProxyJump(directCtx, cfg, jump, "false"); err == nil {
		_ = client.Close()
		t.Fatal("direct-only unexpectedly reached guest")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("direct-only returned %v, expected a handshake timeout", err)
	}
	for _, mode := range []string{"auto", "true"} {
		t.Run(mode, func(t *testing.T) {
			dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			client, err := transport.DialProxyJump(dialCtx, cfg, jump, mode)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			res, err := client.Run(ctx, "guest")
			if err != nil || res.Stdout != "guest" {
				t.Fatalf("guest exec = %+v, %v", res, err)
			}
		})
	}
	direct, err := transport.DialProxyJump(ctx, configFor(t, guest, keyPath, guestKey), nil, "auto")
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
}

func TestLocalForwardSupportsHalfCloseAndShutdown(t *testing.T) {
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				data, _ := io.ReadAll(conn)
				_, _ = io.WriteString(conn, strings.ToUpper(string(data)))
			}()
		}
	}()
	key, privateKey := testKey(t)
	addr, hostKey := sshServer(t, key.PublicKey(), map[string]string{
		target.Addr().String(): target.Addr().String(),
	})
	client := dial(t, configFor(t, addr, writeKey(t, "client", privateKey), hostKey))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fwd, err := transport.ListenForward(ctx, client, "127.0.0.1:0", target.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer fwd.Close()
	conn, err := net.Dial("tcp", fwd.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := io.WriteString(conn, "request"); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	if err != nil || string(reply) != "REQUEST" {
		t.Fatalf("forwarded reply = %q, %v", reply, err)
	}
	idle, err := net.Dial("tcp", fwd.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	_ = idle.SetDeadline(time.Now().Add(time.Second))
	cancel()
	if err := fwd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := idle.Read(make([]byte, 1)); err == nil {
		t.Fatal("forwarded connection stayed open")
	} else if expired, ok := err.(net.Error); ok && expired.Timeout() {
		t.Fatalf("forwarded connection did not close: %v", err)
	}
}

func TestSSHAgentAndKnownHosts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	key, privateKey := testKey(t)
	addr, hostKey := sshServer(t, key.PublicKey(), nil)
	sshDir := filepath.Join(os.Getenv("HOME"), ".ssh")
	if err := os.Mkdir(sshDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), []byte(knownhosts.Line([]string{addr}, hostKey)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(sshDir, "agent")
	socket, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	t.Setenv("SSH_AUTH_SOCK", socketPath)
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: privateKey}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := socket.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = agent.ServeAgent(keyring, conn)
			}()
		}
	}()
	cfg := configFor(t, addr, "", hostKey)
	cfg.HostKeyCallback = nil
	client := dial(t, cfg)
	if got, err := client.Run(context.Background(), "authenticated"); err != nil || got.Stdout != "authenticated" {
		t.Fatalf("agent exec = %+v, %v", got, err)
	}
	badKey, _ := testKey(t)
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), []byte(knownhosts.Line([]string{addr}, badKey.PublicKey())+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	untrusted, err := transport.Dial(ctx, cfg)
	if err == nil {
		_ = untrusted.Close()
		t.Fatal("accepted changed server key")
	}
	var keyError *knownhosts.KeyError
	if !errors.As(err, &keyError) || len(keyError.Want) == 0 {
		t.Fatal(fmt.Errorf("expected host key mismatch, got %w", err))
	}
}

func TestSSHDefaultKeyAndExplicitKeyPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	key, privateKey := testKey(t)
	address, hostKey := sshServer(t, key.PublicKey(), nil)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0700); err != nil {
		t.Fatal(err)
	}
	encoded, err := ssh.MarshalPrivateKey(privateKey, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(encoded), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "~/.ssh/id_ed25519"} {
		client := dial(t, configFor(t, address, path, hostKey))
		if got, err := client.Run(context.Background(), "default"); err != nil || got.Stdout != "default" {
			t.Fatalf("path %q authenticated as %+v, %v", path, got, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if client, err := transport.Dial(ctx, configFor(t, address, "~/.ssh/missing", hostKey)); !errors.Is(err, os.ErrNotExist) {
		if client != nil {
			_ = client.Close()
		}
		t.Fatalf("explicit missing identity returned %v", err)
	}
}

func TestGuestHostKeyVerifierPinsUnknownAndEnforcesKnown(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	hostKey, _ := testKey(t)
	otherKey, _ := testKey(t)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0700); err != nil {
		t.Fatal(err)
	}
	known, unknown := "192.0.2.10:22", "192.0.2.11:22"
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), []byte(knownhosts.Line([]string{known}, hostKey.PublicKey())+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	callback, err := transport.NewGuestHostKeyVerifier()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{known, unknown} {
		remote, err := net.ResolveTCPAddr("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		if err := callback(host, remote, hostKey.PublicKey()); err != nil {
			t.Fatalf("accept expected guest key for %s: %v", host, err)
		}
		if err := callback(host, remote, otherKey.PublicKey()); err == nil {
			t.Fatalf("accepted unexpected guest key for %s", host)
		}
	}
}
