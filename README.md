# momos

[![CI](https://github.com/Bayes-Cluster/momos/actions/workflows/ci.yml/badge.svg)](https://github.com/Bayes-Cluster/momos/actions/workflows/ci.yml)
[![Release](https://github.com/Bayes-Cluster/momos/actions/workflows/release.yml/badge.svg)](https://github.com/Bayes-Cluster/momos/actions/workflows/release.yml)
[![GitHub Release](https://img.shields.io/github/v/release/Bayes-Cluster/momos?include_prereleases)](https://github.com/Bayes-Cluster/momos/releases)
[![Go Version](https://img.shields.io/github/go-mod/go-version/Bayes-Cluster/momos)](go.mod)
[![Platforms](https://img.shields.io/badge/platform-linux%20%7C%20macos%20%7C%20windows-blue)](https://github.com/Bayes-Cluster/momos/releases)
[![Proxmox VE + K3s](https://img.shields.io/badge/Proxmox%20VE-K3s-orange)](docs/design.md)

`momos` is a single-binary, zero-dependency Go CLI for declaratively provisioning and managing **K3s** clusters on **Proxmox VE (PVE)** over **SSH**.

Declare your desired VMs, static IPs, disks, and K3s topology in `cluster.yaml`, and let `momos` handle discovery, preflight checks, template creation, VM provisioning, OS bootstrap, K3s reconciliation, scaling, API tunneling, and safe teardown — without Terraform, Ansible, Python, or PVE API tokens.

## Highlights

- **SSH-Only & Zero External Dependencies**: Connects to PVE over SSH (`pvesh`, `qm`, `pvesm`) and automatically uses PVE as an in-process SSH ProxyJump to reach guest VMs on isolated bridges.
- **Stateless Reconciliation**: No local `.tfstate` file. `momos` identifies managed VMs strictly via PVE tags (`momos;momos-cluster-<name>;momos-role-<role>`) and structured metadata in VM descriptions, leaving unrelated VMs untouched.
- **Zero `snippets` / `virt-customize`**: Uses native PVE Cloud-Init fields and PVE `import` volumes directly, with automatic fallback from `import-from` to `qm importdisk`.
- **Optional Dedicated Data Disk**: Attach a secondary `scsi1` disk (`dataDiskGB`) per node, automatically formatted as `ext4` and persistently mounted (default `/mnt/data`) via stable `/dev/disk/by-id` lookup.
- **Built-in China Mirror Acceleration**: `mirror.profile: cn` configures NJU Debian cloud images, TUNA Ubuntu cloud images & APT mirrors, Rancher CN K3s mirrors, custom `registries.yaml`, and `local-upload` SFTP fallback when PVE hosts cannot reach upstream directly.
- **Extensible Architecture**: Decoupled `InfraProvider`, `OSDriver`, and `ClusterEngine` interfaces (K3s + Proxmox VE first; `kubeadm` and additional providers planned).

See [docs/design.md](docs/design.md) for the full architecture and [cluster.yaml.example](cluster.yaml.example) for a ready-to-use configuration template.

## Prerequisites

- **Build from source**: Go 1.27.4+ (or download a prebuilt binary from [GitHub Releases](https://github.com/Bayes-Cluster/momos/releases)).
- **PVE SSH access**: An SSH account on PVE that can read cluster/storage/network state and run `qm`, `pvesh`, and `pvesm` (multi-node PVE clusters require inter-node SSH/SCP).
- **SSH keys**: Add the verified PVE host key to `~/.ssh/known_hosts`. Authentication supports `ssh-agent` (including GPG SSH agent), an explicit `keyPath`, or default OpenSSH keys.
- **Storage**: `storage` must support `images`. When downloading cloud images automatically, `importStorage` must be a directory storage with `import` content enabled.
- **Guest OS**: Supports Debian 12, Debian 13, and Ubuntu 24.04 cloud images.

## Quick Start

```sh
# 1. Build (or download from Releases)
make build

# 2. Read-only discovery on PVE to generate cluster.yaml
./bin/momos init --pve-ssh root@pve.example.net --name lab --servers 1 --agents 2

# 3. Review cluster.yaml (set sshAuthorizedKeys, node sizes, optional dataDiskGB)
# 4. Run read-only preflight checks
./bin/momos doctor -f cluster.yaml

# 5. Preview the reconciliation diff, then apply
./bin/momos apply -f cluster.yaml --dry-run
./bin/momos apply -f cluster.yaml

# 6. Inspect cluster status & export kubeconfig
./bin/momos status -f cluster.yaml -o table
./bin/momos kubeconfig -f cluster.yaml -o lab.kubeconfig
```

### Scaling & High Availability

- Add or remove entries under `nodes` in `cluster.yaml`, then run `momos apply -f cluster.yaml`.
- Scale-down gracefully drains and deletes Kubernetes nodes before destroying VMs (and removes etcd members when removing a server, refusing to delete the last server).
- Servers always initialize with embedded etcd (`--cluster-init`), enabling seamless scale-up from 1 server to 3+ servers HA. Configure an unused static IP in `network.controlPlaneVIP` to deploy ARP-mode `kube-vip` automatically.
- Optional per-node storage disks can be configured with `dataDiskGB` and `dataDiskMountPath` (default `/mnt/data`).

### Mirrors & Local API Tunneling

- `mirror.profile: cn` uses NJU for Debian cloud images, TUNA for Ubuntu cloud images & APT mirrors, and `rancher-mirror.rancher.cn` for K3s. Use `mirror.profile: default` for upstream sources.
- `template.image` accepts presets (`debian-12`, `debian-13`, `ubuntu-24.04`), an HTTPS URL, or an existing PVE import volume such as `local:import/debian-12-genericcloud-amd64.qcow2`.
- `transferMode: auto` falls back to downloading artifacts locally and uploading over SFTP (`local-upload`) if PVE cannot reach the upstream URL directly.

If your workstation cannot route directly to the guest VM subnet, tunnel the Kubernetes API through PVE SSH:

```sh
# Terminal 1: keep the SSH tunnel running (Ctrl+C to stop)
./bin/momos proxy -f cluster.yaml --listen 127.0.0.1:16443

# Terminal 2: export a kubeconfig pointing to the local tunnel (mode 0600)
./bin/momos kubeconfig -f cluster.yaml --server https://127.0.0.1:16443 -o lab.kubeconfig
```

### Destroy

```sh
./bin/momos destroy -f cluster.yaml
./bin/momos destroy -f cluster.yaml --yes --purge-template
```

Teardown destroys `agent` nodes first and `server` nodes last, re-verifying VM ownership metadata before every deletion. Pass `--purge-template` to also remove the managed template VM.

## Development & Testing

```sh
make vet
make test
make build
make build-all
```

- `make test` runs race-detected unit tests, in-memory SSH/SFTP transport tests, and full mock lifecycle integration tests without touching any live PVE host.
- `make build-all` cross-compiles static binaries for `linux`, `darwin`, and `windows` (`amd64` and `arm64`).
