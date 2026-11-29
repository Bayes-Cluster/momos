package mirror

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Bayes-Cluster/momos/internal/config"
	"gopkg.in/yaml.v3"
)

func TestImagePresets(t *testing.T) {
	cases := []struct{ profile, ref, file, source string }{
		{"cn", "debian-12", "debian-12-genericcloud-amd64.qcow2", "/cloud/bookworm/latest/"},
		{"cn", "debian-13", "debian-13-genericcloud-amd64.qcow2", "/cloud/trixie/latest/"},
		{"cn", "ubuntu-24.04", "noble-server-cloudimg-amd64.img", "mirrors.tuna.tsinghua.edu.cn/ubuntu-cloud-images/noble/current/"},
		{"default", "debian-12", "debian-12-genericcloud-amd64.qcow2", "cloud.debian.org/images/cloud/bookworm/latest/"},
		{"default", "debian-13", "debian-13-genericcloud-amd64.qcow2", "cloud.debian.org/images/cloud/trixie/latest/"},
		{"default", "ubuntu-24.04", "noble-server-cloudimg-amd64.img", "cloud-images.ubuntu.com/noble/current/"},
	}
	for _, tc := range cases {
		t.Run(tc.profile+"/"+tc.ref, func(t *testing.T) {
			profile, err := Resolve(config.Mirror{Profile: tc.profile})
			if err != nil {
				t.Fatal(err)
			}
			got, err := profile.ResolveImage(tc.ref)
			if err != nil || got.Preset != tc.ref || got.Filename != tc.file || !strings.Contains(got.URL, tc.source) || !strings.HasSuffix(got.URL, tc.file) {
				t.Fatalf("preset %q gave %+v, %v", tc.ref, got, err)
			}
		})
	}
}

func TestImageReferences(t *testing.T) {
	profile, err := Resolve(config.Mirror{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ref  string
		want Image
	}{
		{"local:import/cloud.qcow2", Image{Volume: "local:import/cloud.qcow2", Filename: "cloud.qcow2"}},
		{"https://images.example.test/os/image.img?signature=a", Image{URL: "https://images.example.test/os/image.img?signature=a", Filename: "image.img"}},
		{"https://images.example.test/image.img?source=data:import/cloud", Image{URL: "https://images.example.test/image.img?source=data:import/cloud", Filename: "image.img"}},
	} {
		if got, err := profile.ResolveImage(tc.ref); err != nil || got != tc.want {
			t.Fatalf("%q gave %+v, %v", tc.ref, got, err)
		}
	}
	for _, invalid := range []string{"", "debian-14", "file:///tmp/image.qcow2", "http://example.test/img", "local:import/../foo", "local:iso/cloud.qcow2", "https://example.test/", "https://example.test/%2e%2e"} {
		if _, err := profile.ResolveImage(invalid); err == nil {
			t.Errorf("accepted invalid image reference %q", invalid)
		}
	}
}

func TestResolveProfileAndRegistries(t *testing.T) {
	profile, err := Resolve(config.Mirror{Profile: "cn", AptMirror: "https://apt.example.test/debian/",
		K3sInstallURL: "https://custom.example.test/install.sh", K3sDownloadBase: "https://custom.example.test/releases/",
		Registries: map[string]config.Registry{"docker.io": {Endpoints: []string{"https://registry.example.test", "http://other.example.test:5000"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	apt, err := profile.APTURL("debian")
	if apt != "https://apt.example.test/debian" || err != nil || profile.K3sInstallURL != "https://custom.example.test/install.sh" ||
		profile.K3sDownloadBase != "https://custom.example.test/releases" || profile.TransferMode != "auto" {
		t.Fatalf("wrong overrides: %+v, %q, %v", profile, apt, err)
	}
	rendered, err := profile.RenderRegistries()
	if err != nil {
		t.Fatal(err)
	}
	var registryYAML struct {
		Mirrors map[string]struct{ Endpoint []string }
	}
	if err := yaml.Unmarshal(rendered, &registryYAML); err != nil {
		t.Fatal(err)
	}
	docker := registryYAML.Mirrors["docker.io"]
	if !reflect.DeepEqual(docker.Endpoint, []string{"https://registry.example.test", "http://other.example.test:5000"}) {
		t.Fatalf("wrong registry YAML: %s", rendered)
	}
	cn, err := Resolve(config.Mirror{Profile: "cn"})
	if err != nil {
		t.Fatal(err)
	}
	wantCNRegistries := map[string]config.Registry{
		"docker.io":       {Endpoints: []string{"https://docker.linkos.org"}},
		"gcr.io":          {Endpoints: []string{"https://gcr.linkos.org"}},
		"ghcr.io":         {Endpoints: []string{"https://ghcr.linkos.org"}},
		"quay.io":         {Endpoints: []string{"https://quay.linkos.org"}},
		"registry.k8s.io": {Endpoints: []string{"https://k8s.linkos.org"}},
	}
	if cn.K3sInstallURL != "https://rancher-mirror.rancher.cn/k3s/k3s-install.sh" ||
		cn.K3sDownloadBase != "https://rancher-mirror.rancher.cn/k3s" ||
		!reflect.DeepEqual(cn.Registries, wantCNRegistries) {
		t.Fatalf("wrong cn profile: %+v", cn)
	}
	upstream, err := Resolve(config.Mirror{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if upstream.K3sInstallURL != "https://get.k3s.io" || len(upstream.Registries) != 0 {
		t.Fatalf("wrong default profile: %+v", upstream)
	}
	for _, tc := range []struct {
		profile Profile
		osID    string
		want    string
	}{
		{cn, "debian", "https://mirrors.tuna.tsinghua.edu.cn/debian"},
		{cn, "ubuntu", "https://mirrors.tuna.tsinghua.edu.cn/ubuntu"},
		{upstream, "debian", "https://deb.debian.org/debian"},
		{upstream, "ubuntu", "https://archive.ubuntu.com/ubuntu"},
	} {
		if got, err := tc.profile.APTURL(tc.osID); err != nil || got != tc.want {
			t.Errorf("%s %s APT => %q, %v", tc.profile.Name, tc.osID, got, err)
		}
	}
	if _, err := cn.APTURL("arch"); err == nil {
		t.Fatal("unsupported distro accepted")
	}
	for _, invalid := range []config.Mirror{
		{Profile: "other"}, {TransferMode: "other"}, {AptMirror: "/tmp/apt"},
		{K3sInstallURL: "file:///tmp/script"}, {K3sDownloadBase: "ftp://host"},
		{Registries: map[string]config.Registry{"docker.io": {}}},
		{Registries: map[string]config.Registry{"docker.io": {Endpoints: []string{"docker.example.test"}}}},
	} {
		if _, err := Resolve(invalid); err == nil {
			t.Errorf("accepted invalid mirror: %+v", invalid)
		}
	}
}

func TestSelectSource(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		fail  bool
		calls int
		want  string
	}{
		{"auto", false, 1, "pve-direct"},
		{"auto", true, 1, "local-upload"},
		{"pve-direct", false, 0, "pve-direct"},
		{"local-upload", false, 0, "local-upload"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			profile, err := Resolve(config.Mirror{TransferMode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			got, err := profile.SelectSource(context.Background(), func(context.Context) error {
				calls++
				if tc.fail {
					return errors.New("direct source unavailable")
				}
				return nil
			})
			if err != nil || got != tc.want || calls != tc.calls {
				t.Fatalf("source %q with %d probe(s), %v", got, calls, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	profile, err := Resolve(config.Mirror{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = profile.SelectSource(ctx, func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
	if _, err := profile.SelectSource(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled context to take priority, got %v", err)
	}
	if _, err := profile.SelectSource(context.Background(), nil); err == nil {
		t.Fatal("auto mode accepted a missing probe")
	}
	if _, err := (Profile{TransferMode: "out-of-schema"}).SelectSource(context.Background(), nil); err == nil {
		t.Fatal("source selection accepted an unsupported mode")
	}
}

func TestDownload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/asset":
			_, _ = w.Write([]byte("image data"))
		case "/empty":
		case "/partial":
			w.Header().Set("Content-Length", "20")
			_, _ = w.Write([]byte("partial"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	path, err := Download(context.Background(), server.Client(), server.URL+"/asset")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "image data" {
		t.Fatalf("download gave %q, %v", got, err)
	}
	for _, endpoint := range []string{"/unknown", "/empty", "/partial"} {
		if path, err := Download(context.Background(), server.Client(), server.URL+endpoint); err == nil || path != "" {
			t.Errorf("%s returned %q, %v", endpoint, path, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Download(ctx, server.Client(), server.URL+"/asset"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if _, err := Download(context.Background(), nil, "file:///tmp/image"); err == nil {
		t.Fatal("download accepted a file URL")
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if _, err := Download(context.Background(), nil, server.URL+"/asset"); !os.IsNotExist(err) {
		t.Fatalf("expected error from unavailable temporary directory, got %v", err)
	}
}
