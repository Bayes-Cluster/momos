# momos Architecture Design & Phased Implementation Plan

> **Overview**: `momos` is a **single-binary, zero-dependency** declarative CLI written in Go. Given only SSH access to Proxmox VE (PVE) and a `cluster.yaml` manifest, users can discover infrastructure, run preflight checks, deploy, scale, inspect, export kubeconfigs, tunnel the Kubernetes API, and safely destroy K3s/K8s clusters.

---

## 1. Core Goals & Design Principles

1. **Single Binary, Zero External Dependencies**:
   - No Terraform, Ansible, Python, or `kubectl` required on the user's workstation.
   - No `jq`, `virt-customize`, `cloud-localds`, or `xorriso` required on PVE hosts; no need to enable `snippets` or manually create PVE API tokens.
2. **SSH-Driven & Stateless Reconciliation**:
   - Interacts with PVE strictly over SSH using native commands (`pvesh --output-format json`, `qm`, `pvesm`).
   - Maintains no local `.tfstate` file. **PVE VM tags/descriptions + live K3s cluster state** serve as the single source of truth; `apply` computes a diff against `cluster.yaml` and reconciles idempotently.
3. **PVE-First, K3s-First, Three-Layer Abstraction**:
   - MVP targets **Proxmox VE + Debian-family Cloud Images (Debian 12/13 & Ubuntu 24.04) + K3s**.
   - Clean internal boundaries (`InfraProvider`, `OSDriver`, `ClusterEngine`) allow adding upstream `kubeadm` Kubernetes, bare-metal SSH, or other hypervisors without rewriting orchestration workflows.
4. **First-Class Mirror Acceleration & Network Topology Support**:
   - Built-in `mirror.profile: cn` wires domestic cloud image mirrors, APT mirrors (including Debian 12 `mirror+file:///etc/apt/mirrors/*.list`), K3s mirrors (`rancher-mirror.rancher.cn`), and `registries.yaml`, with `local-upload` SFTP fallback when PVE hosts cannot reach upstream directly.
   - Native Go **SSH ProxyJump** (workstation → PVE host → guest VM) and `momos proxy` local TCP forwarding handle separated management networks (e.g., WireGuard/VPN) and guest bridges seamlessly.
5. **Static IPs Assisted by PVE Bridge Discovery**:
   - `cluster.yaml` explicitly declares each node's `name`, `role`, and static `ip`, while `cidr`, `gateway`, `nameservers`, and `searchDomain` can be inherited automatically from the PVE bridge.
   - `momos init` discovers PVE bridges, image-capable storages, existing import images, and free LAN IPs to generate `cluster.yaml`. Preflight checks enforce static IP conflict detection (PVE VM `ipconfig*` + host `ping` / `ip neigh`).

---

## 2. Target Environment Baseline (PVE 9.2 Reference)

Validated against a real Proxmox VE 9.2 environment:

- **Cluster Topology**: Supports both single-node PVE and multi-node PVE clusters (multi-node automatically spreads `server` nodes with anti-affinity).
- **Same-Pool Storage Deduplication**: `local` (`dir`: `iso, vztmpl, backup, import`) and `local-zfs` (`zfspool`: `images, rootdir`) often back onto the same ZFS pool (e.g., `rpool`). Capacity preflight deduplicates free space by underlying pool to avoid double-counting.
- **Per-Node Storage Serialization**: VM clone and disk mutations are serialized per PVE node (`nodeLock`) to prevent PVE storage lock timeouts (`/var/lock/pve-manager/pve-storage-*`) while preserving parallelism across distinct PVE nodes.
- **Zero `snippets` & `local:import` Reuse**: Uses native PVE Cloud-Init fields (`ciuser`, `sshkeys`, `ipconfig0`, `nameserver`, `searchdomain`) and supports existing `local:import/*.qcow2` images via `qm set --scsi0 <storage>:0,import-from=<image>` (with automatic fallback to `qm importdisk`).
- **Separated Management & Guest Networks**: PVE SSH may be reachable over a VPN/WireGuard subnet while VMs reside on `vmbr0`; `proxyJump: auto` probes direct connectivity first and falls back to tunneling through PVE.
- **Strict Non-Interference**: Automatically avoids existing VMIDs and only touches VMs carrying both `momos` tags and `# momos-meta:v1` ownership metadata.

---

## 3. CLI Commands

```bash
momos init       --pve-ssh root@10.0.0.10 [flags]           # Read-only PVE discovery; generate cluster.yaml
momos doctor     -f cluster.yaml                            # Read-only preflight checks
momos apply      -f cluster.yaml [--dry-run] [--yes]        # Idempotent create / scale / reconcile
momos status     -f cluster.yaml [-o table|json]            # Combined PVE VM + K3s node status
momos kubeconfig -f cluster.yaml [-o path] [--server url]   # Export and rewrite kubeconfig (0600)
momos proxy      -f cluster.yaml [--listen addr]            # Tunnel Kubernetes API over PVE SSH
momos destroy    -f cluster.yaml [--yes] [--purge-template] # Gracefully drain and destroy managed VMs
momos version                                               # Print version info
```

### Command Behavior

- **`momos init`**: Read-only discovery of PVE nodes, bridges, storages, existing import images, and free IPs. Flags: `--pve-ssh`, `--key`, `--name`, `--servers`, `--agents`, `--bridge`, `--storage`, `--start-ip`, `--mirror`, `-o`.
- **`momos doctor`**: Runs static schema/network validation, PVE SSH inventory, capacity & pool-deduplicated storage checks, SSH public key readability, template/image probing, IP conflict checks, and mirror reachability checks. Outputs a `PASS / WARN / FAIL` table and exits non-zero on any `FAIL`.
- **`momos apply`**: Computes `Desired` vs `Actual` diff (`+ create`, `- delete`, `= keep`), supports `--dry-run`, requires cluster-name confirmation for destructive scale-down unless `--yes` is set, and executes the idempotent 7-phase pipeline.
- **`momos status`**: Aggregates PVE VM state (VMID, PVE node, VM status, IP, vCPU, RAM) with live K3s node state (role, Ready, K3s version) in `table` or `json` format.
- **`momos kubeconfig`**: Fetches `/etc/rancher/k3s/k3s.yaml` from a healthy server, rewrites the server endpoint (`--server`, `controlPlaneVIP`, or primary server IP) and cluster/context name to `metadata.name`, and writes with mode `0600`.
- **`momos proxy`**: Opens a local TCP listener (default `127.0.0.1:16443`) forwarding traffic through the PVE SSH connection to `<api-endpoint>:6443`, exiting cleanly on `SIGINT`/`SIGTERM`.
- **`momos destroy`**: Strictly filters VMs matching both `momos` cluster tags and `# momos-meta:v1` description metadata. Drains and removes agents before servers; optionally deletes the managed template with `--purge-template`.

---

## 4. `cluster.yaml` Schema & Validation

```yaml
apiVersion: momos.io/v1alpha1
kind: Cluster
metadata:
  name: prod-k3s

provider:
  type: proxmox
  proxmox:
    ssh:
      host: 10.0.0.10
      port: 22
      user: root
      keyPath: ""                    # Empty: try ssh-agent, then ~/.ssh/id_ed25519 / id_rsa
    proxyJump: auto                  # auto | true | false
    storage: local-zfs               # Must support images content
    importStorage: local             # Dir storage for cloud images (default: local)
    vmidStart: 200                   # Starting VMID, skipping occupied IDs
    template:
      image: local:import/debian-12-genericcloud-amd64.qcow2
      # Also supports presets ("debian-12" | "debian-13" | "ubuntu-24.04") or HTTPS URLs
      vmid: 9000
      osFamily: debian               # debian (supports Debian 12/13 & Ubuntu 24.04)

network:
  bridge: vmbr0
  vlanTag: 0                         # Optional VLAN tag (0 = untagged)
  cidr: ""                           # Optional: inherited from PVE bridge
  gateway: ""                        # Optional: inherited from PVE default route
  nameservers: []                    # Optional: inherited from PVE /etc/resolv.conf
  searchDomain: ""                   # Optional: inherited from PVE /etc/resolv.conf
  controlPlaneVIP: ""                # Optional static VIP for multi-server HA (kube-vip ARP)
  ipRange: ""                        # Optional range (e.g. "192.168.1.201-192.168.1.220")

mirror:
  profile: cn                        # cn | default
  transferMode: auto                 # auto | pve-direct | local-upload
  aptMirror: ""                      # Optional APT mirror override
  k3sInstallURL: ""                  # Optional K3s install script URL override
  k3sDownloadBase: ""                # Optional K3s binary/checksum download base URL
  registries:                        # Optional /etc/rancher/k3s/registries.yaml entries (cn profile defaults to LinkOS Mirrors)
    docker.io:
      endpoints:
        - "https://docker.linkos.org"
    gcr.io:
      endpoints:
        - "https://gcr.linkos.org"
    ghcr.io:
      endpoints:
        - "https://ghcr.linkos.org"
    quay.io:
      endpoints:
        - "https://quay.linkos.org"
    registry.k8s.io:
      endpoints:
        - "https://k8s.linkos.org"

kubernetes:
  engine: k3s                        # k3s (kubeadm reserved)
  version: v1.32.3+k3s1
  token: ""                          # Optional: auto-generated on first server if empty
  disable: []                        # e.g. ["traefik", "servicelb"]
  extraServerArgs: []
  extraAgentArgs: []
  nodeDefaults:
    user: momos
    sshAuthorizedKeys:
      - "~/.ssh/id_ed25519.pub"
    cpu: 4
    memoryMB: 8192
    diskGB: 10
    dataDiskGB: 10                   # Optional secondary scsi1 disk (0 = disabled)
    dataDiskMountPath: /mnt/data     # Optional mount path (defaults to /mnt/data when dataDiskGB > 0)

nodes:
  - name: server-1
    role: server                     # server | agent
    ip: 192.168.1.201
    pveNode: ""                      # Optional: auto-placed with server anti-affinity
    cpu: 2
    memoryMB: 4096
    diskGB: 10
    dataDiskGB: 10
    dataDiskMountPath: /mnt/data
    labels: {}
    taints: []

  - name: agent-1
    role: agent
    ip: 192.168.1.202
    cpu: 4
    memoryMB: 8192
    diskGB: 10
    dataDiskGB: 10
    dataDiskMountPath: /mnt/data
```

### Static & Network Validation Rules
- `apiVersion` must be `momos.io/v1alpha1`; `kind` must be `Cluster`; unknown YAML fields are rejected.
- `metadata.name` must be a valid DNS-1123 label (1–40 chars).
- `provider.type` accepts `proxmox`; `kubernetes.engine` accepts `k3s` (`kubeadm` returns a clear reserved/not-yet-implemented error).
- At least one `role: server` node is required; all node names and explicit IPv4 addresses must be unique.
- After resolving bridge inheritance, every node IP and `controlPlaneVIP` must lie within `cidr`, must not be network/broadcast addresses, and must not collide with `gateway` or each other.
- `dataDiskGB` must be `>= 0`; `dataDiskMountPath`, if set, must be a non-root absolute path without whitespace.
- Even server counts `>= 2` emit an etcd quorum warning in `doctor` / `apply`.

---

## 5. Package Architecture & Core Interfaces

```text
momos/
├── .github/workflows/
│   ├── ci.yml                # Vet, race tests, build on push/PR
│   └── release.yml           # Cross-compile & publish GitHub Releases on v* tags
├── cmd/momos/
│   └── main.go               # CLI entrypoint & signal handling
├── internal/
│   ├── cli/                  # Cobra subcommands, flag binding, lifecycle integration tests
│   ├── config/               # Schema, YAML decode, defaults, bridge inheritance, validation
│   ├── transport/            # Pure Go SSH/SFTP, auto ProxyJump, LocalForward, mock runner
│   ├── provider/
│   │   ├── provider.go       # InfraProvider interface & domain models
│   │   └── proxmox/          # ProxmoxSSHProvider (pvesh/qm, pool dedup, IP conflicts, templates)
│   ├── osdriver/
│   │   └── debian.go         # OSDriver interface & DebianFamily (Debian 12/13 & Ubuntu 24.04)
│   ├── engine/
│   │   ├── engine.go         # ClusterEngine interface
│   │   └── k3s/              # K3sEngine (etcd HA, kube-vip, join, drain, status, kubeconfig)
│   ├── mirror/               # Mirror profiles (cn/default), cloud image presets, registries.yaml
│   └── workflow/             # PhaseRunner & init/doctor/apply/status/kubeconfig/proxy/destroy
├── docs/
│   └── design.md
├── examples/
│   └── cluster.yaml
├── cluster.yaml.example
├── Makefile
├── go.mod
└── README.md
```

### Key Interfaces

```go
// internal/transport
type Runner interface {
    Run(ctx context.Context, cmd string) (ExecResult, error)
    Upload(ctx context.Context, content []byte, remotePath string, mode fs.FileMode) error
    UploadFile(ctx context.Context, localPath, remotePath string, mode fs.FileMode) error
    Download(ctx context.Context, remotePath string) ([]byte, error)
    DialContext(ctx context.Context, network, addr string) (net.Conn, error)
    Close() error
}

// internal/provider
type InfraProvider interface {
    Name() string
    Inspect(ctx context.Context) (*InfraSnapshot, error)
    CheckIPConflicts(ctx context.Context, ips []string, ignoreCluster string) ([]IPConflict, error)
    EnsureTemplate(ctx context.Context, spec TemplateSpec) (*TemplateInfo, error)
    ListClusterMachines(ctx context.Context, clusterName string) ([]Machine, error)
    CreateMachine(ctx context.Context, spec MachineSpec) (*Machine, error)
    DeleteMachine(ctx context.Context, machine Machine) error
    DeleteTemplate(ctx context.Context, templateID int) error
    DialMachine(ctx context.Context, machine Machine, sshCfg MachineSSHConfig) (transport.Runner, error)
}

// internal/osdriver
type OSDriver interface {
    Family() string
    Bootstrap(ctx context.Context, host transport.Runner, opts BootstrapOptions) error
}

// internal/engine
type ClusterEngine interface {
    Name() string
    InitFirstServer(ctx context.Context, host transport.Runner, spec InitSpec) (*JoinInfo, error)
    ReadJoinInfo(ctx context.Context, serverHost transport.Runner) (*JoinInfo, error)
    JoinServer(ctx context.Context, host transport.Runner, spec JoinSpec) error
    JoinAgent(ctx context.Context, host transport.Runner, spec JoinSpec) error
    DrainAndRemoveNode(ctx context.Context, serverHost transport.Runner, nodeName string, isServer bool) error
    GetNodeStatuses(ctx context.Context, serverHost transport.Runner) ([]NodeStatus, error)
    FetchKubeconfig(ctx context.Context, serverHost transport.Runner, serverEndpoint string, clusterName string) ([]byte, error)
}
```

---

## 6. Key Technical Mechanisms

### 6.1 Stateless Ownership Metadata
- **PVE Tags**: `momos;momos-cluster-<clusterName>;momos-role-<server|agent>`
- **PVE Description**:
  ```text
  # momos-meta:v1
  {"cluster":"prod-k3s","nodeName":"server-1","role":"server","ip":"192.168.1.201","managedBy":"momos"}
  ```
- Every list, reconcile, and delete operation re-verifies both tags and description metadata before acting.

### 6.2 Template & VM Provisioning
- **Image Resolution**: Supports existing `local:import/<file>`, presets (`debian-12`, `debian-13`, `ubuntu-24.04` — NJU for Debian and TUNA for Ubuntu under `cn` profile), or HTTPS URLs, with `pve-direct` / `local-upload` / `auto` transfer modes.
- **Template Creation**: Uses `qm create` + `qm set --scsi0 <storage>:0,import-from=<image>,discard=on,ssd=1` (falling back to `qm importdisk`) + `--ide2 <storage>:cloudinit` + `qm template`.
- **VM Creation**: Serialized per PVE node (`nodeLock`) to prevent ZFS storage lock contention; clones from template, configures Cloud-Init (`--sshkeys` via a temporary file removed immediately afterward), optionally attaches `--scsi1 <storage>:<dataDiskGB>,discard=on,ssd=1`, resizes `scsi0` when `diskGB` exceeds template size, and boots the VM.

### 6.3 OS Bootstrap (`DebianFamily`)
- Waits up to 20s for `cloud-init status --wait`; if `cloud-init` stalls on unreachable default upstream APT mirrors, cleanly terminates the hung `apt-get` update process before switching mirrors.
- Rewrites APT sources across `/etc/apt/sources.list`, `/etc/apt/sources.list.d/*.list`, `/etc/apt/sources.list.d/*.sources`, and `/etc/apt/mirrors/*.list` (backed up under `/var/lib/momos/apt` for idempotent replay).
- Loads `overlay` and `br_netfilter`, configures Kubernetes `sysctl` flags, installs prerequisites (`ca-certificates`, `curl`, `iptables`, `iproute2`, `qemu-guest-agent`, `e2fsprogs`), and enables `qemu-guest-agent`.
- When `dataDiskMountPath` is set, locates the secondary disk deterministically via `/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1` (with safe non-root unpartitioned disk fallback), formats as `ext4` if unformatted, persists the UUID entry in `/etc/fstab`, and mounts it.

### 6.4 7-Phase Idempotent `apply` Pipeline
1. **Inspect & Validate** — Static/network checks, PVE inventory, pool-deduplicated capacity, IP conflict checks, mirror probe.
2. **Diff Plan** — Prints `+ create`, `- delete`, `= keep` plan (`--dry-run` exits here).
3. **Ensure Template** — Reuses or builds the managed PVE template when creating nodes.
4. **Provision VMs** — Creates new VMs and resizes/starts existing ones as needed.
5. **OS Bootstrap** — Runs `OSDriver.Bootstrap` in parallel across unready/new nodes over auto ProxyJump SSH.
6. **K3s Reconcile** — Initializes the first server with `--cluster-init` (embedded etcd), configures `kube-vip` ARP manifests when `controlPlaneVIP` is set with multiple servers, joins additional servers and agents, and safely drains/removes scaled-down nodes before deleting their VMs.
7. **Verify & Summary** — Polls until all desired nodes are `Ready` and prints the combined status table.

---

## 7. Implementation Phases (Completed)

| Phase | Scope | Deliverables |
| :--- | :--- | :--- |
| **Phase 1** | Scaffolding, Config & Mirrors | `go.mod`, `internal/config`, `internal/mirror`, full unit tests |
| **Phase 2** | Pure Go SSH/SFTP & ProxyJump | `internal/transport` (`Runner`, SSH/SFTP, `DialProxyJump`, `LocalForward`, in-memory SSH tests) |
| **Phase 3** | Proxmox SSH Provider | `internal/provider`, `internal/provider/proxmox` (PVE inspection, ZFS pool dedup, IP conflicts, templates, per-node locking, ownership guards) |
| **Phase 4** | OS Driver & K3s Engine | `internal/osdriver`, `internal/engine/k3s` (Debian/Ubuntu bootstrap, data disk mount, embedded etcd, `kube-vip`, `cn` & `local-upload`, drain/remove, kubeconfig) |
| **Phase 5** | Workflow & CLI | `internal/workflow`, `internal/cli`, `cmd/momos` (all 8 subcommands & end-to-end mock lifecycle tests) |
| **Phase 6** | Docs, CI/CD & Releases | `README.md`, `docs/design.md`, `cluster.yaml.example`, `Makefile`, GitHub Actions CI & multi-platform Release workflows |
