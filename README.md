# momos

[![CI](https://github.com/Bayes-Cluster/momos/actions/workflows/ci.yml/badge.svg)](https://github.com/Bayes-Cluster/momos/actions/workflows/ci.yml)
[![Release](https://github.com/Bayes-Cluster/momos/actions/workflows/release.yml/badge.svg)](https://github.com/Bayes-Cluster/momos/actions/workflows/release.yml)
[![GitHub Release](https://img.shields.io/github/v/release/Bayes-Cluster/momos?include_prereleases)](https://github.com/Bayes-Cluster/momos/releases)
[![Go Version](https://img.shields.io/github/go-mod/go-version/Bayes-Cluster/momos)](go.mod)
[![Platforms](https://img.shields.io/badge/platform-linux%20%7C%20macos%20%7C%20windows-blue)](https://github.com/Bayes-Cluster/momos/releases)
[![Proxmox VE + K3s](https://img.shields.io/badge/Proxmox%20VE-K3s-orange)](docs/design.md)

**Declarative, single-binary K3s cluster provisioning and lifecycle management on Proxmox VE — powered purely by SSH.**

Declare your nodes, static IPs, disks, and K3s settings in `cluster.yaml`. `momos` handles PVE discovery, preflight validation, Cloud-Init template creation, VM provisioning, OS bootstrap, K3s installation, scaling, API tunneling, and safe teardown — with **zero** Terraform, Ansible, Python, or PVE API tokens.

---

## Table of Contents

- [Why momos?](#why-momos)
- [How It Works](#how-it-works)
- [Installation](#installation)
- [Prerequisites](#prerequisites)
- [Quick Start](#quick-start)
- [Accessing Your Cluster](#accessing-your-cluster)
- [Configuration Reference](#configuration-reference)
- [CLI Reference](#cli-reference)
- [Day-2 Operations](#day-2-operations)
- [Architecture & Extensibility](#architecture--extensibility)
- [Development & Testing](#development--testing)

---

## Why momos?

- **Single Binary, Zero External Dependencies**: No Terraform state, Ansible playbooks, Python runtime, or `kubectl` required on your workstation. On PVE, no `jq`, `virt-customize`, `cloud-localds`, `snippets`, or API tokens are needed.
- **Stateless Reconciliation**: No `.tfstate` drift. `momos` tags managed VMs (`momos;momos-cluster-<name>;momos-role-<role>`) and stores `# momos-meta:v1` metadata in VM descriptions, comparing live PVE + K3s state against `cluster.yaml` on every run. Unrelated VMs are never touched.
- **Built-in SSH ProxyJump & API Tunneling**: When your workstation reaches PVE over a VPN/WireGuard subnet that cannot route directly to the VM bridge (`vmbr0`), `momos` automatically tunnels guest SSH through PVE and provides `momos proxy` for `kubectl`.
- **Static IPs Made Effortless**: Inherit `cidr`, `gateway`, `nameservers`, and `searchDomain` directly from your PVE bridge, auto-generate `cluster.yaml` with `momos init`, and block IP collisions before creating VMs (checked against both PVE VM configs and live LAN ARP/ping).
- **Dedicated Data Disks Out of the Box**: Optionally attach a secondary `scsi1` disk (`dataDiskGB`) to each VM — automatically located via `/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1`, formatted as `ext4`, persisted in `/etc/fstab` by UUID, and mounted (default `/mnt/data`).
- **First-Class China Mirror Acceleration**: `mirror.profile: cn` configures NJU Debian cloud images, TUNA Ubuntu cloud images & APT mirrors (including Debian 12 `/etc/apt/mirrors/*.list`), Rancher CN K3s mirrors, and custom `registries.yaml`, with automatic `local-upload` SFTP fallback when PVE hosts cannot reach upstream directly.

---

## How It Works

```text
Workstation (momos)
   │
   ├─► SSH ──► Proxmox VE Host (pvesh / qm / pvesm)
   │              ├── Inspect nodes, bridges, pool-deduplicated storage, VMIDs
   │              ├── Reuse or build Cloud-Init VM template (zero snippets)
   │              └── Clone VMs, inject SSH public keys via Cloud-Init, attach disks
   │
   └─► SSH (direct or auto ProxyJump via PVE) ──► Guest VMs (Debian / Ubuntu)
                  ├── Rewrite APT mirrors, sysctl, install deps & qemu-guest-agent
                  ├── Format & mount optional data disk (/mnt/data)
                  └── Bootstrap / join K3s (embedded etcd + optional kube-vip HA)
```

Every `momos apply` runs a 7-phase idempotent pipeline:
1. **Inspect & Validate** — Schema checks, bridge inheritance, capacity & ZFS pool deduplication, IP conflict checks.
2. **Diff Plan** — Shows `+ create`, `- delete`, `= keep` (`--dry-run` stops here).
3. **Ensure Template** — Reuses an existing managed template or builds one from `local:import/*.qcow2` / preset / URL.
4. **Provision VMs** — Serialized per PVE node to prevent storage lock contention; clones, configures Cloud-Init, resizes disks, starts VMs.
5. **OS Bootstrap** — Parallel guest OS setup across new/unready nodes.
6. **K3s Reconcile** — Initializes first server (`--cluster-init`), deploys `kube-vip` if HA VIP is configured, joins servers & agents, and drains/removes scaled-down nodes.
7. **Verify & Summary** — Waits until all nodes report `Ready` and prints the cluster table.

---

## Installation

### Download Prebuilt Binary (Recommended)

Grab the latest archive for your platform (`linux`, `darwin`, `windows` × `amd64`, `arm64`) from [GitHub Releases](https://github.com/Bayes-Cluster/momos/releases):

```sh
# Example: macOS Apple Silicon (replace VERSION with the desired release tag, e.g. 0.1.0)
VERSION=0.1.0
curl -fSLO "https://github.com/Bayes-Cluster/momos/releases/download/v${VERSION}/momos_${VERSION}_darwin_arm64.tar.gz"
tar -xzf "momos_${VERSION}_darwin_arm64.tar.gz"
chmod +x momos
./momos version
```

### Build from Source

Requires **Go 1.27.4+**:

```sh
git clone https://github.com/Bayes-Cluster/momos.git
cd momos
make build
./bin/momos version
```

---

## Prerequisites

- **PVE SSH access**: An SSH user (e.g. `root`) able to run `pvesh`, `qm`, and `pvesm` and read `/etc/pve/storage.cfg`, `/etc/network/interfaces`, and `/etc/resolv.conf`. Multi-node PVE clusters require inter-node SSH/SCP.
- **Verified host key**: Add your PVE host key to `~/.ssh/known_hosts` (e.g. `ssh-keyscan <pve-host> >> ~/.ssh/known_hosts` or connect once via `ssh`).
- **SSH authentication**: Supports `ssh-agent` (including GPG SSH agent via `SSH_AUTH_SOCK`), explicit `provider.proxmox.ssh.keyPath`, or default OpenSSH keys (`~/.ssh/id_ed25519`, `~/.ssh/id_rsa`).
- **PVE storage**: Target `storage` must support `images` (e.g. `local-zfs`). If downloading cloud images automatically, `importStorage` must be a directory storage with `import` enabled (e.g. `local`).
- **Guest OS**: Debian 12, Debian 13, or Ubuntu 24.04 cloud images.

---

## Quick Start

### 1. Discover PVE and generate `cluster.yaml` (read-only)

```sh
momos init --pve-ssh root@10.0.0.10 --name lab --servers 1 --agents 2
```

`init` inspects your PVE host (read-only), detects the default bridge, image storage, any existing `local:import` cloud image, and unused static IPs, then writes `cluster.yaml`.

### 2. Review `cluster.yaml`

Open `cluster.yaml` and verify:
- `kubernetes.nodeDefaults.sshAuthorizedKeys` points to your local **public** key file(s) (e.g. `~/.ssh/id_ed25519.pub` or `~/.ssh/gpg-auth.pub`).
- Per-node `cpu`, `memoryMB`, `diskGB`, and optional `dataDiskGB` / `dataDiskMountPath`.

### 3. Run preflight checks (read-only)

```sh
momos doctor -f cluster.yaml
```

### 4. Preview changes and deploy

```sh
momos apply -f cluster.yaml --dry-run
momos apply -f cluster.yaml
```

### 5. Check status and export kubeconfig

```sh
momos status -f cluster.yaml
momos kubeconfig -f cluster.yaml -o lab.kubeconfig
```

---

## Accessing Your Cluster

### Kubernetes API (`kubectl`)

- **Direct LAN access** (your workstation can reach the VM subnet directly):
  ```sh
  export KUBECONFIG=$PWD/lab.kubeconfig
  kubectl get nodes -o wide
  ```
- **Via PVE SSH tunnel** (your workstation only reaches PVE, e.g. over WireGuard/VPN):
  ```sh
  # Terminal 1: keep the tunnel running (Ctrl+C to stop)
  momos proxy -f cluster.yaml --listen 127.0.0.1:16443

  # Terminal 2: export a kubeconfig targeting the local tunnel (mode 0600)
  momos kubeconfig -f cluster.yaml --server https://127.0.0.1:16443 -o lab.kubeconfig
  export KUBECONFIG=$PWD/lab.kubeconfig
  kubectl get nodes -o wide
  ```

### SSH into Cluster Nodes

During VM creation, `momos` reads all **public** keys listed in `kubernetes.nodeDefaults.sshAuthorizedKeys` and injects them into each VM via native PVE Cloud-Init (`qm set --ciuser <user> --sshkeys ...`). **Private keys are never uploaded.**

- **Via PVE ProxyJump** (when VM subnet is not directly routable):
  ```sh
  ssh -J root@10.0.0.10 momos@192.168.1.201
  ```
- **Direct SSH** (when on the same LAN):
  ```sh
  ssh momos@192.168.1.201
  ```
- **Optional `~/.ssh/config` shortcut**:
  ```sshconfig
  Host lab-server-1
      HostName 192.168.1.201
      User momos
      ProxyJump root@10.0.0.10
  ```

The default guest user (`momos`) has passwordless `sudo`.

---

## Configuration Reference

See [cluster.yaml.example](cluster.yaml.example) for a complete template.

```yaml
apiVersion: momos.io/v1alpha1
kind: Cluster
metadata:
  name: k3s-cluster

provider:
  type: proxmox
  proxmox:
    ssh:
      host: 10.0.0.10
      port: 22
      user: root
      keyPath: ""                    # Optional; uses ssh-agent / default keys when empty
    proxyJump: auto                  # auto | true | false
    storage: local-zfs               # Storage supporting 'images'
    importStorage: local             # Dir storage supporting 'import'
    vmidStart: 200                   # First VMID to try; skips occupied IDs
    template:
      image: local:import/debian-12-genericcloud-amd64.qcow2
      # Accepts presets ("debian-12", "debian-13", "ubuntu-24.04"), HTTPS URL, or PVE import volume
      vmid: 9000
      osFamily: debian

network:
  bridge: vmbr0
  vlanTag: 0                         # Optional VLAN tag (0 = untagged)
  cidr: 192.168.1.0/24               # Optional: inherited from PVE bridge if omitted
  gateway: 192.168.1.1               # Optional: inherited from PVE if omitted
  nameservers: [192.168.1.1]         # Optional: inherited from PVE if omitted
  searchDomain: ""                   # Optional: inherited from PVE if omitted
  controlPlaneVIP: ""                # Optional static VIP for multi-server HA (kube-vip ARP)
  ipRange: ""                        # Optional range (e.g. "192.168.1.201-192.168.1.220")

mirror:
  profile: cn                        # cn | default
  transferMode: auto                 # auto | pve-direct | local-upload
  registries:                        # Optional /etc/rancher/k3s/registries.yaml (cn profile defaults to LinkOS Mirrors)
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
  engine: k3s                        # k3s (kubeadm interface reserved)
  version: v1.32.3+k3s1
  disable: []                        # e.g. ["traefik", "servicelb"]
  extraServerArgs: []
  extraAgentArgs: []
  nodeDefaults:
    user: momos
    sshAuthorizedKeys:
      - ~/.ssh/id_ed25519.pub
    cpu: 4
    memoryMB: 8192
    diskGB: 10
    dataDiskGB: 10                   # Optional secondary scsi1 disk (0 = disabled)
    dataDiskMountPath: /mnt/data     # Mount point (defaults to /mnt/data when dataDiskGB > 0)

nodes:
  - name: server-1
    role: server
    ip: 192.168.1.201
    cpu: 2
    memoryMB: 4096
    diskGB: 10
    dataDiskGB: 10
    dataDiskMountPath: /mnt/data
  - name: agent-1
    role: agent
    ip: 192.168.1.202
  - name: agent-2
    role: agent
    ip: 192.168.1.203
```

---

## CLI Reference

| Command | Description | Key Flags |
| :--- | :--- | :--- |
| `momos init` | Read-only PVE discovery; generates `cluster.yaml` | `--pve-ssh`, `--key`, `--name`, `--servers`, `--agents`, `--bridge`, `--storage`, `--start-ip`, `--mirror`, `-o` |
| `momos doctor` | Read-only preflight validation table (`PASS`/`WARN`/`FAIL`) | `-f` |
| `momos apply` | Idempotently create, scale, or reconcile the cluster | `-f`, `--dry-run`, `--yes` |
| `momos status` | Show combined PVE VM + live K3s node status | `-f`, `-o table\|json` |
| `momos kubeconfig` | Fetch and rewrite cluster kubeconfig (`0600`) | `-f`, `-o`, `--server` |
| `momos proxy` | Forward Kubernetes API locally over PVE SSH | `-f`, `--listen` |
| `momos destroy` | Drain and destroy managed cluster VMs | `-f`, `--yes`, `--purge-template` |
| `momos version` | Print `momos` version | — |

---

## Day-2 Operations

- **Scale Up / Scale Down**: Add or remove entries in `nodes` and run `momos apply -f cluster.yaml`. Scale-down drains and deletes Kubernetes nodes before removing VMs, removes etcd members when deleting a server, and refuses to remove the last remaining server.
- **High Availability**: Servers always bootstrap with embedded etcd (`--cluster-init`), so a single-server cluster can be scaled up to 3 or 5 servers later without rebuilding. Set `network.controlPlaneVIP` to an unused static IP in the same subnet to deploy ARP-mode `kube-vip` automatically.
- **In-Place Sizing**: Kept nodes support updating `cpu`, `memoryMB`, and growing `diskGB`. To change a node's IP, role, or target PVE host, replace it with a new node name.
- **Safe Teardown**:
  ```sh
  momos destroy -f cluster.yaml
  momos destroy -f cluster.yaml --yes --purge-template
  ```
  Destroys `agent` nodes before `server` nodes after re-verifying ownership tags and metadata. `--purge-template` also removes the managed template VM while leaving downloaded cloud images intact.

---

## Architecture & Extensibility

`momos` separates infrastructure, guest OS preparation, and Kubernetes lifecycle into three clean Go interfaces:

- `internal/provider.InfraProvider` — currently implemented by `ProxmoxSSHProvider` (`internal/provider/proxmox`).
- `internal/osdriver.OSDriver` — currently implemented by `DebianFamily` (`internal/osdriver`, supporting Debian 12/13 and Ubuntu 24.04).
- `internal/engine.ClusterEngine` — currently implemented by `K3sEngine` (`internal/engine/k3s`), with `kubeadm` explicitly reserved for future support.

For full architectural details, see [docs/design.md](docs/design.md).

---

## Development & Testing

```sh
make vet         # Static analysis
make test        # Race-detected unit + in-memory SSH/SFTP + full mock lifecycle tests
make build       # Build ./bin/momos for current platform
make build-all   # Cross-compile linux/darwin/windows × amd64/arm64 binaries
```

All automated tests run completely offline using mocks and in-memory SSH/SFTP servers — no live Proxmox VE host is required.
