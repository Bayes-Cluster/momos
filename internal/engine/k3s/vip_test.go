package k3s

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/Bayes-Cluster/momos/internal/transport"
	"github.com/Bayes-Cluster/momos/internal/transport/transporttest"
)

func TestConfigureServerSANPreservesRunningArguments(t *testing.T) {
	for _, previous := range []string{"", "\x00--tls-san=192.0.2.220"} {
		t.Run(previous, func(t *testing.T) {
			var uploaded string
			var restarted bool
			host := &transporttest.MockRunner{
				RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
					switch {
					case strings.Contains(cmd, "--property MainPID"):
						return transport.ExecResult{Stdout: "42\n"}, nil
					case strings.Contains(cmd, "/proc/42/cmdline"):
						return transport.ExecResult{Stdout: "/usr/local/bin/k3s\x00server\x00--cluster-init\x00--tls-san\x00192.0.2.11" + previous + "\x00"}, nil
					case cmd == "mktemp -d":
						return transport.ExecResult{Stdout: "/tmp/k3s-test\n"}, nil
					case strings.Contains(cmd, "systemctl restart k3s"):
						restarted = true
					}
					return transport.ExecResult{}, nil
				},
				UploadFunc: func(_ context.Context, data []byte, file string, mode fs.FileMode) error {
					if !strings.HasSuffix(file, "90-momos-vip.conf") || mode != 0600 {
						t.Fatalf("unexpected drop-in upload %s mode=%v", file, mode)
					}
					uploaded = string(data)
					return nil
				},
			}
			impl, _ := New("k3s")
			if err := impl.ConfigureServerSAN(t.Context(), host, "192.0.2.220"); err != nil {
				t.Fatal(err)
			}
			if previous == "" {
				if !restarted || !strings.Contains(uploaded, `"--cluster-init" "--tls-san" "192.0.2.11" "--tls-san" "192.0.2.220"`) {
					t.Fatalf("restart=%v drop-in=%q", restarted, uploaded)
				}
			} else if restarted || uploaded != "" {
				t.Fatalf("existing SAN was modified, restart=%v drop-in=%q", restarted, uploaded)
			}
		})
	}
}

func TestHasVIPUsesConfiguredControlPlaneAddress(t *testing.T) {
	const daemonSet = `{"spec":{"template":{"spec":{"serviceAccountName":"kube-vip","containers":[{"name":"kube-vip","env":[{"name":"cp_enable","value":"true"},{"name":"vip_arp","value":"true"},{"name":"address","value":"192.0.2.220"}]}]}}}}`
	for _, tt := range []struct {
		name, json, vip string
		want            bool
	}{
		{"same", daemonSet, "192.0.2.220", true},
		{"different", daemonSet, "192.0.2.221", false},
		{"absent", "", "192.0.2.220", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
				if !strings.Contains(cmd, "get daemonset kube-vip") {
					t.Fatalf("unexpected query: %s", cmd)
				}
				return transport.ExecResult{Stdout: tt.json}, nil
			}}
			impl, _ := New("k3s")
			got, err := impl.HasVIP(t.Context(), host, tt.vip)
			if err != nil || got != tt.want {
				t.Fatalf("HasVIP: %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}
