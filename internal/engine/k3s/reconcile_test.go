package k3s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/transport"
	"github.com/Bayes-Cluster/momos/internal/transport/transporttest"
)

func TestLocalInstallStagesVerifiedArtifacts(t *testing.T) {
	const binary = "verified binary"
	const images = "verified images"
	files := map[string]string{
		"/install.sh":       "installer",
		"/v1.32.3+k3s1/k3s": binary,
		"/v1.32.3+k3s1/k3s-airgap-images-amd64.tar.zst": images,
		"/v1.32.3+k3s1/sha256sum-amd64.txt":             fmt.Sprintf("%x  k3s\n%x  k3s-airgap-images-amd64.tar.zst\n", sha256.Sum256([]byte(binary)), sha256.Sum256([]byte(images))),
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contents, ok := files[r.URL.Path]; ok {
			fmt.Fprint(w, contents)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(origin.Close)
	for _, mode := range []string{"local-upload", "auto"} {
		t.Run(mode, func(t *testing.T) {
			var commands []string
			uploads := map[string]string{}
			host := &transporttest.MockRunner{
				RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
					commands = append(commands, cmd)
					switch {
					case cmd == "uname -m":
						return transport.ExecResult{Stdout: "x86_64\n"}, nil
					case cmd == "mktemp -d":
						return transport.ExecResult{Stdout: "/tmp/k3s-test\n"}, nil
					case strings.Contains(cmd, "systemctl is-active") || strings.Contains(cmd, "curl -fsSIL"):
						return transport.ExecResult{ExitCode: 3}, nil
					}
					return transport.ExecResult{}, nil
				},
				UploadFunc: func(_ context.Context, contents []byte, filename string, mode fs.FileMode) error {
					if mode != 0600 || !strings.HasSuffix(filename, "momos-token") || string(contents) != "K10::server:secret\n" {
						t.Fatalf("unexpected secret upload %s, mode %v", filename, mode)
					}
					return nil
				},
				UploadFileFunc: func(_ context.Context, local, remote string, _ fs.FileMode) error {
					contents, err := os.ReadFile(local)
					uploads[path.Base(remote)] = string(contents)
					return err
				},
			}
			impl, _ := New("k3s")
			impl.HTTPClient = origin.Client()
			err := impl.JoinServer(t.Context(), host, engine.JoinSpec{
				NodeSpec:    engine.NodeSpec{Name: "server-2", IP: "192.0.2.12"},
				InstallSpec: engine.InstallSpec{Version: "v1.32.3+k3s1", Profile: "default", TransferMode: mode, K3sInstallURL: origin.URL + "/install.sh", K3sDownloadBase: origin.URL},
				JoinInfo:    engine.JoinInfo{ServerURL: "192.0.2.11", Token: "K10::server:secret"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if uploads["k3s"] != binary || uploads["install.sh"] != "installer" || uploads["k3s-airgap-images-amd64.tar.zst"] != images {
				t.Fatalf("uploads = %v", uploads)
			}
			log := strings.Join(commands, "\n")
			if !strings.Contains(log, "INSTALL_K3S_SKIP_DOWNLOAD=true") || !strings.Contains(log, "https://192.0.2.11:6443") || strings.Contains(log, "secret") || strings.Contains(log, "--cluster-init") {
				t.Fatalf("unexpected join commands:\n%s", log)
			}
		})
	}
}

func TestDrainWaitsForEtcdAcknowledgment(t *testing.T) {
	const nodes = `{"items":[
  {"metadata":{"name":"server-1","labels":{"node-role.kubernetes.io/etcd":"true"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
  {"metadata":{"name":"server-2","labels":{"node-role.kubernetes.io/etcd":"true"},"annotations":{"etcd.k3s.cattle.io/node-name":"server-2-8ac64a"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}
]}`
	for _, waitExit := range []int{0, 1} {
		t.Run(fmt.Sprint(waitExit), func(t *testing.T) {
			var step int
			host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
				step++
				expected := []string{"get nodes -o json", "drain", "etcd.k3s.cattle.io/remove=true", "removed-node-name}=server-2-8ac64a", "delete node"}
				if step > len(expected) || !strings.Contains(cmd, expected[step-1]) {
					t.Fatalf("step %d: %s", step, cmd)
				}
				if step == 1 {
					return transport.ExecResult{Stdout: nodes}, nil
				}
				if step == 4 {
					return transport.ExecResult{ExitCode: waitExit}, nil
				}
				return transport.ExecResult{}, nil
			}}
			impl, _ := New("k3s")
			err := impl.DrainAndRemoveNode(t.Context(), host, "server-2", true)
			if waitExit == 0 && (err != nil || step != 5) || waitExit != 0 && (err == nil || step != 4) {
				t.Fatalf("exit=%d step=%d error=%v", waitExit, step, err)
			}
		})
	}
}

func TestLocalUploadRejectsCorruptedBinaryBeforeTransfer(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "corrupted binary")
	}))
	t.Cleanup(origin.Close)
	host := &transporttest.MockRunner{UploadFileFunc: func(_ context.Context, _, _ string, _ fs.FileMode) error {
		t.Fatal("corrupted binary was uploaded")
		return nil
	}}
	impl, _ := New("k3s")
	impl.HTTPClient = origin.Client()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("valid binary")))
	assets := releaseAssets{Base: origin.URL, Binary: "k3s"}
	err := impl.stageLocalAsset(t.Context(), host, "/tmp/k3s-test", "k3s", "/usr/local/bin/k3s", assets, digest)
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected integrity failure, got %v", err)
	}
}

func TestReconcileNodeMetadataPreservesUnownedFields(t *testing.T) {
	var patch string
	host := &transporttest.MockRunner{RunFunc: func(_ context.Context, cmd string) (transport.ExecResult, error) {
		if strings.Contains(cmd, " get node ") {
			return transport.ExecResult{Stdout: `{"metadata":{"name":"worker","resourceVersion":"100","labels":{"external":"keep","obsolete":"old"},"annotations":{"momos.io/node-metadata":"{\"labels\":{\"obsolete\":\"old\"},\"taints\":[{\"key\":\"old\",\"effect\":\"NoSchedule\"}]}"}},"spec":{"taints":[{"key":"external","effect":"NoSchedule"},{"key":"old","effect":"NoSchedule"}]}}`}, nil
		}
		patch = cmd
		return transport.ExecResult{}, nil
	}}
	impl, _ := New("k3s")
	err := impl.ReconcileNodeMetadata(t.Context(), host, engine.NodeSpec{Name: "worker", Labels: map[string]string{"tier": "compute"}, Taints: []string{"temporary=batch:NoSchedule"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{`"resourceVersion":"100"`, `"obsolete":null`, `"tier":"compute"`, `"key":"external"`, `"key":"temporary"`} {
		if !strings.Contains(patch, value) {
			t.Fatalf("patch missing %q: %s", value, patch)
		}
	}
	if strings.Contains(patch, `"key":"old"`) || strings.Contains(patch, `"external":"keep"`) {
		t.Fatalf("incorrect patch: %s", patch)
	}
}
