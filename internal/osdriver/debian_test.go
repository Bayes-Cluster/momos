package osdriver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Bayes-Cluster/momos/internal/transport"
	"github.com/Bayes-Cluster/momos/internal/transport/transporttest"
)

func TestAPTSourceRewritePreservesFormatAndThirdPartyEntries(t *testing.T) {
	for _, tt := range []struct{ distro, input, want string }{
		{"debian", "URIs: http://deb.debian.org/debian\nSuites: bookworm bookworm-updates\nURIs: http://security.debian.org/debian-security\nURIs: https://packages.example.org/debian\n", "URIs: https://mirror.example/archive\nSuites: bookworm bookworm-updates\nURIs: https://mirror.example/security\nURIs: https://packages.example.org/debian\n"},
		{"ubuntu", "deb http://archive.ubuntu.com/ubuntu/ noble main\ndeb http://security.ubuntu.com/ubuntu noble-security main\n", "deb https://mirror.example/archive/ noble main\ndeb https://mirror.example/security noble-security main\n"},
	} {
		t.Run(tt.distro, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "source")
			if err := os.WriteFile(file, []byte(tt.input), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "sh", "-c", aptRewrite+`rewrite_apt "$1" "$2" "$3" "$4"`, "sh", tt.distro, "https://mirror.example/archive", "https://mirror.example/security", file)
			got, err := cmd.CombinedOutput()
			if err != nil || string(got) != tt.want {
				t.Fatalf("rewrite: %v\n%s\nwant:\n%s", err, got, tt.want)
			}
		})
	}
}

func TestBootstrapDebianFamily(t *testing.T) {
	for _, tt := range []struct{ id, archive, security string }{
		{"debian", "https://mirrors.tuna.tsinghua.edu.cn/debian", "https://mirrors.tuna.tsinghua.edu.cn/debian-security"},
		{"ubuntu", "https://mirrors.tuna.tsinghua.edu.cn/ubuntu", "https://mirrors.tuna.tsinghua.edu.cn/ubuntu"},
	} {
		t.Run(tt.id, func(t *testing.T) {
			var script string
			host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
				if cmd == "cat /etc/os-release" {
					return transport.ExecResult{Stdout: "NAME=\"Cloud Image\"\nID=" + tt.id + "\n"}, nil
				}
				script = cmd
				return transport.ExecResult{}, nil
			}}
			driver, err := New("debian")
			if err != nil {
				t.Fatal(err)
			}
			if err := driver.Bootstrap(t.Context(), host, BootstrapOptions{Profile: "cn"}); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{tt.archive, tt.security, "cloud-init status --wait", "Acquire::Retries=3 update", "qemu-guest-agent", "modprobe br_netfilter", "net.ipv4.ip_forward", "sysctl --system"} {
				if !strings.Contains(script, want) {
					t.Errorf("bootstrap did not include %q", want)
				}
			}
		})
	}
}

func TestBootstrapRejectsUnsupportedGuest(t *testing.T) {
	host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
		if cmd != "cat /etc/os-release" {
			t.Fatalf("unexpected write to guest: %s", cmd)
		}
		return transport.ExecResult{Stdout: "ID=fedora\n"}, nil
	}}
	driver, err := New("debian")
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.Bootstrap(t.Context(), host, BootstrapOptions{}); err == nil {
		t.Fatal("unsupported OS was accepted")
	}
}
