package proxmox

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/mirror"
	"github.com/Bayes-Cluster/momos/internal/provider"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

type commandRunner struct {
	transport.Runner
	run        func(string) (string, int)
	upload     func([]byte, string, fs.FileMode) error
	uploadFile func(string, string, fs.FileMode) error
}

func (r commandRunner) Upload(_ context.Context, b []byte, name string, mode fs.FileMode) error {
	return r.upload(b, name, mode)
}

func (r commandRunner) UploadFile(_ context.Context, file, name string, mode fs.FileMode) error {
	return r.uploadFile(file, name, mode)
}

func TestTemplateAutoFallsBackToLocalUpload(t *testing.T) {
	image := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/base.qcow2" || req.Method != http.MethodGet {
			http.NotFound(w, req)
			return
		}
		fmt.Fprint(w, "cloud image fixture")
	}))
	defer image.Close()
	const stage = "/var/lib/vz/import/.momos-12345678"
	var uploaded, published bool
	r := commandRunner{
		uploadFile: func(file, name string, mode fs.FileMode) error {
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			if string(data) != "cloud image fixture" || name != stage || mode != 0600 {
				t.Fatalf("incorrect upload %q to %s, mode %v", data, name, mode)
			}
			uploaded = true
			return nil
		},
		run: func(cmd string) (string, int) {
			switch {
			case cmd == "hostname -s":
				return "pve", 0
			case strings.HasPrefix(cmd, "curl -fsSIL "):
				return "", 1
			case cmd == "cat /etc/pve/storage.cfg":
				return "dir: local\n  content images,import\n  path /var/lib/vz\n", 0
			case cmd == "mkdir -p -- /var/lib/vz/import":
				return "", 0
			case cmd == "mktemp /var/lib/vz/import/.momos-XXXXXXXX":
				return stage, 0
			case strings.HasPrefix(cmd, "mv -n -- "+stage+" "):
				if !uploaded {
					t.Fatal("image published before upload")
				}
				published = true
				return "", 0
			case cmd == "rm -f -- "+stage:
				return "", 0
			}
			t.Errorf("unexpected command %s", cmd)
			return "", 1
		},
	}
	profile, err := mirror.Resolve(config.Mirror{Profile: "cn", TransferMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	p := New(r, Options{Profile: profile, HTTPClient: image.Client()})
	volume, file, cleanup, err := p.prepareImage(t.Context(), "pve", "", provider.TemplateSpec{
		Image: image.URL + "/base.qcow2", ImportStorage: "local",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !uploaded || !published || !strings.HasPrefix(volume, "local:import/momos-") ||
		!strings.HasSuffix(volume, "-base.qcow2") || file != "/var/lib/vz/import/"+strings.TrimPrefix(volume, "local:import/") {
		t.Fatalf("volume=%q file=%q uploaded=%v published=%v", volume, file, uploaded, published)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
}

func TestProbeTemplateFailsWhenExplicitDirectSourceIsUnreachable(t *testing.T) {
	r := commandRunner{run: func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, "--type vm"):
			return `[]`, 0
		case cmd == "cat /etc/pve/storage.cfg":
			return "dir: local\n  content import\n  path /var/lib/vz\n", 0
		case strings.HasPrefix(cmd, "curl -fsSIL "):
			return "source unreachable", 1
		}
		t.Errorf("unexpected command %s", cmd)
		return "", 1
	}}
	profile, err := mirror.Resolve(config.Mirror{Profile: "cn", TransferMode: "pve-direct"})
	if err != nil {
		t.Fatal(err)
	}
	p := New(r, Options{Profile: profile})
	_, err = p.ProbeTemplate(t.Context(), provider.TemplateSpec{Image: "debian-12", VMID: 9000, ImportStorage: "local"})
	if err == nil || !strings.Contains(err.Error(), "source unreachable") {
		t.Fatalf("unreachable PVE direct source accepted: %v", err)
	}
}

func TestTemplateImportDiskFallbackAndReuse(t *testing.T) {
	var created, imported, templated bool
	var commands []string
	r := commandRunner{run: func(cmd string) (string, int) {
		commands = append(commands, cmd)
		switch {
		case strings.Contains(cmd, "--type vm"):
			if templated {
				return `[{"vmid":9000,"node":"pve","type":"qemu","template":1}]`, 0
			}
			return `[]`, 0
		case cmd == "hostname -s":
			return "pve", 0
		case cmd == "pvesm path local:import/test.qcow2":
			return "/var/lib/vz/import/test.qcow2", 0
		case cmd == "test -f /var/lib/vz/import/test.qcow2":
			return "", 0
		case strings.HasPrefix(cmd, "qm create 9000 "):
			created = true
			return "", 0
		case strings.Contains(cmd, "import-from"):
			if !created {
				t.Fatal("import attempted without creating VM")
			}
			return "unknown option import-from", 1
		case cmd == "qm importdisk 9000 /var/lib/vz/import/test.qcow2 local":
			imported = true
			return "", 0
		case strings.Contains(cmd, "/9000/config"):
			if templated {
				return `{"tags":"momos;momos-template","template":1,"scsi0":"local:9000/base-9000-disk-4.qcow2,size=3.5G"}`, 0
			}
			if !imported {
				t.Fatal("read unused disk before import")
			}
			return `{"unused0":"local:9000/vm-9000-disk-4.qcow2"}`, 0
		case strings.HasPrefix(cmd, "qm set 9000 --scsi0 'local:9000/vm-9000-disk-4.qcow2") ||
			strings.HasPrefix(cmd, "qm set 9000 --ide2 local:cloudinit"):
			return "", 0
		case cmd == "qm template 9000":
			templated = true
			return "", 0
		case cmd == "cat /etc/pve/storage.cfg":
			return "dir: local\n  content images,import\n  path /var/lib/vz\n", 0
		case strings.Contains(cmd, "--type storage"):
			return `[{"storage":"local","node":"pve"}]`, 0
		}
		t.Errorf("unexpected command %s", cmd)
		return "", 1
	}}
	profile, err := mirror.Resolve(config.Mirror{Profile: "cn", TransferMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	p := New(r, Options{Profile: profile})
	spec := provider.TemplateSpec{VMID: 9000, Image: "local:import/test.qcow2", Storage: "local", ImportStorage: "local", Bridge: "vmbr0", OSFamily: "debian"}
	for range 2 {
		info, err := p.EnsureTemplate(t.Context(), spec)
		if err != nil || info.DiskBytes != 7<<29 || info.VMID != 9000 {
			t.Fatalf("info=%+v error=%v", info, err)
		}
	}
	createCount := 0
	for _, cmd := range commands {
		if strings.HasPrefix(cmd, "qm create") {
			createCount++
		}
		if strings.Contains(cmd, "snippets") || strings.Contains(cmd, "virt-customize") {
			t.Fatal(cmd)
		}
	}
	if createCount != 1 {
		t.Fatalf("template created %d times", createCount)
	}
}

func TestCloneSkipsVMIDsAndCleansKeysBeforeStarting(t *testing.T) {
	const temp = "/tmp/momos-keys-12345678.pub"
	var commands []string
	var configured bool
	r := commandRunner{
		upload: func(b []byte, name string, mode fs.FileMode) error {
			if string(b) != "key" || name != temp || mode != 0600 {
				t.Fatalf("unexpected key upload %q %s %v", b, name, mode)
			}
			return nil
		},
		run: func(cmd string) (string, int) {
			commands = append(commands, cmd)
			switch {
			case cmd == "hostname -s":
				return "pve", 0
			case strings.Contains(cmd, "--type vm"):
				if configured {
					return `[{"type":"qemu","vmid":202,"node":"pve","status":"stopped"}]`, 0
				}
				return `[{"type":"qemu","vmid":200,"node":"pve"},{"type":"lxc","vmid":201,"node":"pve"}]`, 0
			case strings.HasPrefix(cmd, "mktemp "):
				return temp, 0
			case strings.HasPrefix(cmd, "qm clone 9000 202 --name node --full 1 --storage local --description "):
				return "", 0
			case strings.HasPrefix(cmd, "qm set 202"):
				for _, flag := range []string{"--ciuser momos", "--sshkeys " + temp, "ip=192.0.2.7/24,gw=192.0.2.1", "virtio,bridge=vmbr0,tag=42", "momos;momos-cluster-demo;momos-role-server"} {
					if !strings.Contains(cmd, flag) {
						t.Errorf("missing %s in %s", flag, cmd)
					}
				}
				configured = true
				return "", 0
			case cmd == "rm -f -- "+temp, cmd == "qm resize 202 scsi0 50G", cmd == "qm start 202":
				return "", 0
			case strings.Contains(cmd, "/202/config"):
				return `{"tags":"momos;momos-cluster-demo;momos-role-server","name":"node","description":"# momos-meta:v1\n{\"cluster\":\"demo\",\"nodeName\":\"node\",\"role\":\"server\",\"ip\":\"192.0.2.7\",\"managedBy\":\"momos\"}"}`, 0
			}
			t.Errorf("unexpected command %s", cmd)
			return "", 1
		}}
	m, err := New(r, Options{}).CreateMachine(t.Context(), provider.MachineSpec{
		Machine:   provider.Machine{Name: "node", Cluster: "demo", Role: "server", IP: "192.0.2.7", PVENode: "pve", CPU: 4, MemoryMB: 8192, DiskGB: 50},
		Template:  provider.TemplateInfo{VMID: 9000, Node: "pve", DiskBytes: 2 << 30, Spec: provider.TemplateSpec{Storage: "local"}},
		VMIDStart: 200, VLANTag: 42, Prefix: 24, Bridge: "vmbr0", Gateway: "192.0.2.1", User: "momos", PublicKeys: []byte("key"),
	})
	if err != nil || m.VMID != 202 || m.Status != "running" {
		t.Fatalf("machine=%+v error=%v", m, err)
	}
	if cleanup, start := slices.Index(commands, "rm -f -- "+temp), slices.Index(commands, "qm start 202"); cleanup < 0 || start <= cleanup {
		t.Fatal(commands)
	}
}

func TestDeleteRechecksOwnershipAfterShutdown(t *testing.T) {
	shut := false
	r := commandRunner{run: func(cmd string) (string, int) {
		switch {
		case cmd == "hostname -s":
			return "pve", 0
		case strings.Contains(cmd, "--type vm"):
			return `[{"type":"qemu","vmid":202,"node":"pve","status":"running"}]`, 0
		case strings.Contains(cmd, "/202/config"):
			if shut {
				return `{"name":"new-owner","tags":"production"}`, 0
			}
			return `{"tags":"momos;momos-cluster-demo;momos-role-server","name":"node","description":"# momos-meta:v1\n{\"cluster\":\"demo\",\"nodeName\":\"node\",\"role\":\"server\",\"ip\":\"192.0.2.7\",\"managedBy\":\"momos\"}"}`, 0
		case strings.HasPrefix(cmd, "qm shutdown 202"):
			shut = true
			return "", 0
		}
		t.Errorf("unexpected command %s", cmd)
		return "", 1
	}}
	err := New(r, Options{}).DeleteMachine(t.Context(), provider.Machine{VMID: 202, Name: "node", Cluster: "demo", Role: "server", IP: "192.0.2.7"})
	if !shut || err == nil || !strings.Contains(err.Error(), "ownership mismatch") {
		t.Fatalf("shutdown=%v error=%v", shut, err)
	}
}

func (r commandRunner) Run(_ context.Context, cmd string) (transport.ExecResult, error) {
	out, code := r.run(cmd)
	return transport.ExecResult{Stdout: out, ExitCode: code}, nil
}

func TestInspectPVE92(t *testing.T) {
	r := commandRunner{run: func(cmd string) (string, int) {
		switch {
		case strings.HasPrefix(cmd, "hostname"):
			return "pve-a\n", 0
		case strings.Contains(cmd, "/nodes/pve-a/status"):
			return `{"cpuinfo":{"cpus":16,"arch":"x86_64"},"memory":{"total":68719476736,"used":4294967296}}`, 0
		case strings.Contains(cmd, "--type storage"):
			return `[{"node":"pve-a","storage":"local","type":"storage","status":"available","shared":false,"maxdisk":1000,"disk":200},{"node":"pve-a","storage":"local-zfs","type":"storage","status":"available","shared":"0","maxdisk":900,"disk":300}]`, 0
		case strings.Contains(cmd, "--type node"):
			return `[{"node":"pve-a","type":"node","status":"online","maxcpu":16,"maxmem":68719476736,"mem":4294967296}]`, 0
		case strings.Contains(cmd, "--type vm"):
			return `[]`, 0
		case strings.Contains(cmd, "storage.cfg"):
			return "dir: local\n\tpath /var/lib/vz\n\tcontent iso,backup,import\nzfspool: local-zfs\n\tpool rpool/data\n\tcontent images,rootdir\n", 0
		case strings.Contains(cmd, "findmnt"):
			return "zfs rpool/ROOT/pve-1\n", 0
		case strings.Contains(cmd, "network/interfaces"):
			return "auto vmbr0\niface vmbr0 inet static\n\taddress 192.0.2.8/24\n\tgateway 192.0.2.1\n", 0
		case strings.Contains(cmd, "resolv.conf"):
			return "search example.test\nnameserver 192.0.2.53\n", 0
		case strings.Contains(cmd, "--content import"):
			return `[{"volid":"local:import/debian-12-genericcloud-amd64.qcow2","content":"import","format":"qcow2"}]`, 0
		}
		t.Errorf("unexpected command %s", cmd)
		return "", 1
	}}
	p := New(r, Options{})
	s, err := p.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.DiskAvailable != 600 || s.Bridges["vmbr0"].CIDR != "192.0.2.0/24" ||
		s.Bridges["vmbr0"].SearchDomain != "example.test" || len(s.Images) != 1 ||
		s.Nodes[0].MemoryAvailable != 64424509440 {
		t.Fatalf("unexpected snapshot %+v", s)
	}
}

func TestIPConflictsAndOwnership(t *testing.T) {
	r := commandRunner{run: func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, "/cluster/resources"):
			return `[{"node":"pve","type":"qemu","vmid":100,"tags":"momos;momos-cluster-demo;momos-role-server"},{"node":"pve","type":"qemu","vmid":200,"tags":"momos;momos-cluster-demo;momos-role-server"}]`, 0
		case strings.Contains(cmd, "/100/config"):
			return `{"ipconfig1":"ip=192.0.2.5/24","description":"unverified"}`, 0
		case strings.Contains(cmd, "/200/config"):
			return `{"ipconfig0":"ip=192.0.2.7/24","name":"server","tags":"momos;momos-cluster-demo;momos-role-server","description":"# momos-meta:v1\n{\"cluster\":\"demo\",\"nodeName\":\"server\",\"role\":\"server\",\"ip\":\"192.0.2.7\",\"managedBy\":\"momos\"}"}`, 0
		case strings.Contains(cmd, "ping"):
			return "", 1
		case strings.Contains(cmd, "ip neigh"):
			return fmt.Sprintf("%s dev vmbr0 lladdr 01:02:03:04:05:06 REACHABLE", strings.Fields(cmd)[3]), 0
		}
		t.Errorf("unexpected command %s", cmd)
		return "", 1
	}}
	p := New(r, Options{})
	conflicts, err := p.CheckIPConflicts(t.Context(), []string{"192.0.2.5", "192.0.2.6"}, "demo")
	if err != nil || len(conflicts) != 2 || conflicts[0].VMID != 100 || conflicts[1].VMID != 0 {
		t.Fatalf("conflicts %+v, error %v", conflicts, err)
	}
	machines, err := p.ListClusterMachines(t.Context(), "demo")
	if err != nil || len(machines) != 1 || machines[0].VMID != 200 {
		t.Fatalf("machines %+v, error %v", machines, err)
	}
	if err := p.DeleteMachine(t.Context(), provider.Machine{VMID: 100, Cluster: "demo", Name: "server", Role: "server", IP: "192.0.2.5"}); err == nil {
		t.Fatal("deletion succeeded with missing ownership metadata")
	}
}
