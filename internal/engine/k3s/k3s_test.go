package k3s

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/transport"
	"github.com/Bayes-Cluster/momos/internal/transport/transporttest"
	"gopkg.in/yaml.v3"
)

func TestCanInitializeRequiresFreshGuest(t *testing.T) {
	for _, tt := range []struct {
		name          string
		exit          int
		want, wantErr bool
	}{
		{"fresh", 0, true, false},
		{"previous state", 10, false, false},
		{"inspection failed", 11, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
				for _, want := range []string{"/var/lib/rancher/k3s/server/db/etcd/member", "node-token", "systemctl show --property LoadState"} {
					if !strings.Contains(cmd, want) {
						t.Errorf("freshness check missed %q", want)
					}
				}
				return transport.ExecResult{ExitCode: tt.exit}, nil
			}}
			impl, _ := New("k3s")
			got, err := impl.CanInitialize(t.Context(), host)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestInitFirstServer(t *testing.T) {
	var commands []string
	var uploads []string
	host := &transporttest.MockRunner{
		RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
			commands = append(commands, cmd)
			switch {
			case strings.Contains(cmd, "systemctl is-active"):
				return transport.ExecResult{ExitCode: 3}, nil
			case strings.Contains(cmd, "node-token"):
				return transport.ExecResult{Stdout: "K10::server:token\n"}, nil
			case cmd == "mktemp -d":
				return transport.ExecResult{Stdout: "/tmp/k3s-test\n"}, nil
			default:
				return transport.ExecResult{}, nil
			}
		},
		UploadFunc: func(_ context.Context, content []byte, _ string, _ fs.FileMode) error {
			uploads = append(uploads, string(content))
			return nil
		},
	}
	impl, _ := New("k3s")
	info, err := impl.InitFirstServer(t.Context(), host, engine.InitSpec{
		NodeSpec:        engine.NodeSpec{Name: "server-1", IP: "192.0.2.11", Labels: map[string]string{"env": "prod"}, Taints: []string{"dedicated=infra:NoSchedule"}},
		InstallSpec:     engine.InstallSpec{Profile: "cn", TransferMode: "pve-direct", Version: "v1.32.3+k3s1", Disable: []string{"traefik"}, Registries: []byte("mirrors: {}\n")},
		ControlPlaneVIP: "192.0.2.100", ServerCount: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if info.Token != "K10::server:token" || info.ServerURL != "https://192.0.2.11:6443" {
		t.Fatalf("join info = %+v", info)
	}
	for _, want := range []string{"--cluster-init", "--tls-san", "192.0.2.100", "--node-ip", "192.0.2.11", "--node-label", "env=prod", "--node-taint", "dedicated=infra:NoSchedule", "--disable", "traefik", "INSTALL_K3S_MIRROR=cn", "rancher-mirror.rancher.cn", "registries.yaml", "kube-vip-rbac.yaml", "kube-vip.yaml"} {
		if !strings.Contains(strings.Join(commands, "\n"), want) {
			t.Errorf("missing command fragment %q", want)
		}
	}
	if contents := strings.Join(uploads, "\n"); !strings.Contains(contents, "kind: DaemonSet") || !strings.Contains(contents, `value: "192.0.2.100"`) {
		t.Fatalf("missing kube-vip deployment: %s", contents)
	}
}

func TestRunningAgentIsSkipped(t *testing.T) {
	host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
		if cmd != "sudo -n systemctl is-active --quiet k3s-agent" {
			t.Fatalf("running agent was modified: %s", cmd)
		}
		return transport.ExecResult{}, nil
	}}
	impl, _ := New("k3s")
	err := impl.JoinAgent(t.Context(), host, engine.JoinSpec{NodeSpec: engine.NodeSpec{Name: "worker", IP: "192.0.2.12"}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDrainServerRequiresSurvivingMember(t *testing.T) {
	host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
		if !strings.Contains(cmd, "get nodes -o json") {
			t.Fatalf("attempted to remove the last server: %s", cmd)
		}
		return transport.ExecResult{Stdout: `{"items":[{"metadata":{"name":"server","labels":{"node-role.kubernetes.io/control-plane":"true","node-role.kubernetes.io/etcd":"true"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`}, nil
	}}
	impl, _ := New("k3s")
	if err := impl.DrainAndRemoveNode(t.Context(), host, "server", true); err == nil {
		t.Fatal("last server removal succeeded")
	}
}

func TestKubeconfigRewritesReferences(t *testing.T) {
	const original = `apiVersion: v1
kind: Config
current-context: default
clusters:
  - name: default
    cluster:
      server: https://127.0.0.1:6443
      certificate-authority-data: dGVzdA==
contexts:
  - name: default
    context:
      cluster: default
      user: default
users:
  - name: default
    user:
      token: test
`
	host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
		if !strings.Contains(cmd, "/etc/rancher/k3s/k3s.yaml") {
			t.Fatalf("unexpected kubeconfig command %s", cmd)
		}
		return transport.ExecResult{Stdout: original}, nil
	}}
	impl, _ := New("k3s")
	contents, err := impl.FetchKubeconfig(t.Context(), host, "192.0.2.100", "prod")
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := yaml.Unmarshal(contents, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest["current-context"] != "prod" || !strings.Contains(string(contents), "server: https://192.0.2.100:6443") || !strings.Contains(string(contents), "certificate-authority-data: dGVzdA==") || !strings.Contains(string(contents), "cluster: prod") {
		t.Fatalf("incorrect kubeconfig:\n%s", contents)
	}
}

func TestNodeStatusesUseReadinessAndInternalIP(t *testing.T) {
	host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
		if cmd != "sudo -n k3s kubectl get nodes -o json" {
			t.Fatalf("unexpected command: %s", cmd)
		}
		return transport.ExecResult{Stdout: `{"items":[
  {"metadata":{"name":"worker"},"status":{"addresses":[{"type":"ExternalIP","address":"198.51.100.12"},{"type":"InternalIP","address":"192.0.2.12"}],"conditions":[{"type":"Ready","status":"Unknown"}],"nodeInfo":{"kubeletVersion":"v1.32.3+k3s1"}}},
  {"metadata":{"name":"server","labels":{"node-role.kubernetes.io/control-plane":""}},"status":{"addresses":[{"type":"InternalIP","address":"192.0.2.11"}],"conditions":[{"type":"Ready","status":"True"}],"nodeInfo":{"kubeletVersion":"v1.32.3+k3s1"}}}
]}`}, nil
	}}
	impl, _ := New("k3s")
	statuses, err := impl.GetNodeStatuses(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	want := []engine.NodeStatus{
		{Name: "server", Role: "server", IP: "192.0.2.11", Version: "v1.32.3+k3s1", Ready: true},
		{Name: "worker", Role: "agent", IP: "192.0.2.12", Version: "v1.32.3+k3s1", Ready: false},
	}
	if len(statuses) != len(want) || statuses[0] != want[0] || statuses[1] != want[1] {
		t.Fatalf("statuses=%+v, want=%+v", statuses, want)
	}
}

func TestEngineFactoryReservesKubeadm(t *testing.T) {
	if impl, err := New("kubeadm"); impl != nil || err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("kubeadm: %v, %v", impl, err)
	}
}
