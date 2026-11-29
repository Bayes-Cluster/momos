# momos 架构设计与分阶段实施计划

> **项目定位**：`momos` 是一款用 Go 编写的**单二进制、零外部依赖**声明式 CLI 工具。用户只需提供 Proxmox VE（PVE）的 SSH 权限与一份 `cluster.yaml`，即可通过一条命令完成 K3s/K8s 集群的探测初始化、部署、扩缩容、状态查看、kubeconfig 导出、API 代理与销毁。

---

## 1. 核心目标与设计原则

1. **单二进制、零外部依赖**：用户本机无需安装 Terraform、Ansible、Python 或 `kubectl`；PVE 宿主机无需安装 `jq`、`virt-customize`、`cloud-localds`、`xorriso`，也无需提前开启 `snippets` 或手动创建 PVE API Token。
2. **纯 SSH 驱动 + 无状态声明式调谐（Stateless Reconciliation）**：
   - 仅依赖用户提供的 PVE SSH 权限，通过 `pvesh --output-format json`、`qm`、`pvesm` 等 PVE 原生命令完成基础设施编排。
   - 不维护本地 `.tfstate` 状态文件，以 **PVE VM Tags/Description 元数据 + K3s 集群实时状态** 作为唯一事实来源，对比 `cluster.yaml` 计算增量 Diff 并幂等执行。
3. **PVE 优先、K3s 优先，三层接口解耦**：
   - 首版（MVP）聚焦 **Proxmox VE + Debian 系 Cloud Image（Debian 12/13 & Ubuntu 24.04）+ K3s**。
   - 内部按 `InfraProvider` / `OSDriver` / `ClusterEngine` 三层抽象，为后续扩展标准 K8s（`kubeadm`）、裸金属 SSH 或其他虚拟化平台预留稳定接口。
4. **国内网络与复杂拓扑一等公民**：
   - 内置 `mirror: cn` Profile，自动联动国内 Cloud Image 源、APT 源、K3s 安装源（`rancher-mirror.rancher.cn`）与 `registries.yaml`；并支持 `local-upload` 中转模式（解决 PVE 宿主机直连 GitHub 超时问题）。
   - 内置纯 Go **SSH ProxyJump**（自动经 PVE 宿主机跳板连接来宾网桥上的 VM）与 `momos proxy` 本地 API 隧道（解决管理网段如 WireGuard 与来宾网桥不直通的问题）。
5. **静态 IP + 基于 PVE 网段辅助构建**：
   - `cluster.yaml` 显式定义每台机器的名称（`name`）、角色（`role`）与静态 IP（`ip`），网段/网关/DNS 可留空自动从 PVE 网桥继承。
   - 提供 `momos init` 从 PVE 实测网段、存储、已有镜像和局域网空闲 IP 自动生成 `cluster.yaml`；部署前强制执行静态 IP 冲突检测（PVE VM 配置 + ARP/ping 探测）。

---

## 2. 目标环境基线（实测 PVE 9.2 参考）

本设计已结合真实 PVE 9.2 环境调研结论进行约束校准：

- **PVE 版本与形态**：兼容单节点与多节点 PVE 集群（实测单节点 PVE 9.2 / `pve-manager 9.2.2` / `x86_64`，单节点直接调度，多节点支持反亲和分发 `server`）。
- **存储同池去重**：`local`（`dir`，含 `iso, vztmpl, backup, import`）与 `local-zfs`（`zfspool`，含 `images, rootdir`）可能共享同一底层 ZFS 池（如 `rpool`），容量预检时必须识别底层池/避免重复累加可用空间。
- **零 `snippets` 与 `local:import` 复用**：默认不使用 `cicustom`（snippets），只使用 PVE 原生 Cloud-Init 字段（`ciuser`、`sshkeys`、`ipconfig0`、`nameserver`、`searchdomain`）；支持直接引用 PVE 已有 `local:import/*.qcow2` 镜像，使用 `qm set --scsi0 <storage>:0,import-from=<image>`（并兼容回退 `qm importdisk`）。
- **管理网与来宾网分离**：PVE SSH 入口可能位于 WireGuard/VPN 网段（如 `10.39.43.2/24`），而 VM 位于 `vmbr0`（如 `192.168.1.0/24`，网关 `192.168.1.1`），因此客户端到 VM 的连接必须默认支持自动经 PVE 跳板。
- **安全避让已有资源**：自动避开 PVE 已占用的 VMID（如 `100–107`）与已有业务 VM；仅操作带 `momos` 归属标记的 VM。
- **宿主机外网差异**：实测清华源 `mirrors.tuna.tsinghua.edu.cn` 0.13s 可达、`rancher-mirror.rancher.cn` 0.23s TLS 可达，而 `github.com` 超时；因此严禁默认硬依赖 GitHub 直连。

---

## 3. CLI 命令规范

```bash
momos init     --pve-ssh root@10.39.43.2 [flags]   # 只读探测 PVE，生成 cluster.yaml
momos doctor   -f cluster.yaml                     # 部署前只读体检
momos apply    -f cluster.yaml [--dry-run] [--yes] # 幂等创建 / 扩缩容 / 配置对齐
momos status   -f cluster.yaml [-o table|json]     # 聚合查看 PVE VM 与 K3s 节点状态
momos kubeconfig -f cluster.yaml [-o path]         # 拉取并修正 kubeconfig
momos proxy    -f cluster.yaml [--listen addr]     # 经 PVE SSH 隧道代理 K8s API 到本地
momos destroy  -f cluster.yaml [--yes] [--purge-template] # 优雅排空并销毁集群 VM
momos version                                      # 输出版本信息
```

### 各命令职责细则

- **`momos init`**：
  - 支持参数：`--pve-ssh`（如 `root@10.39.43.2` 或 `root@10.39.43.2:22`）、`--key`、`--name`（默认 `k3s-cluster`）、`--servers`（默认 `1`）、`--agents`（默认 `2`）、`--bridge`（默认自动选择首个带默认路由的 `vmbr*`）、`--storage`（默认自动选择支持 `images` 且剩余空间最大的存储）、`--start-ip`（可选，未填时从网段尾部如 `.201` 起扫描探测可用 IP）、`--mirror`（默认 `cn`）、`-o`（默认 `cluster.yaml`）。
  - 仅执行只读命令，绝不修改 PVE。
- **`momos doctor`**：
  - 检查项：配置语法与语义校验 → PVE SSH 连通性 → 节点 CPU/内存与同池去重磁盘余量 → 存储内容类型匹配（`images`）→ 模板/镜像存在性或源站可达性 → VMID 冲突 → 新增节点静态 IP 冲突（PVE 现有 VM `ipconfig0` + PVE 宿主机 `ip neigh`/ping 探测）→ SSH 公钥文件存在性 → Mirror 源站预检。
  - 以清晰的 PASS / WARN / FAIL 表格输出，存在 FAIL 时返回非零退出码。
- **`momos apply`**：
  - 计算 `Desired (cluster.yaml)` vs `Actual (PVE + K3s)` Diff，打印变更摘要（`+ create` / `- delete` / `= keep`）。
  - `--dry-run` 仅打印 Diff 与检查结果，不执行任何写入。
  - 执行幂等 7 阶段流水线（详见第 6 节）。
- **`momos status`**：
  - 聚合 PVE 侧状态（VMID、PVE Node、VM Status、IP、vCPU/Mem）与 K3s 侧状态（K8s Role、Node Ready、K3s Version），支持 `table`（默认）和 `json` 输出。
- **`momos kubeconfig`**：
  - 从健康 `server` 读取 `/etc/rancher/k3s/k3s.yaml`，将 `https://127.0.0.1:6443` 替换为 `controlPlaneVIP`（若配置）或首个 `server` IP（或 `--server` 指定地址），并设置 context/cluster 名称为 `metadata.name`。
  - 默认输出到 stdout 或通过 `-o` 写入文件（权限 `0600`）。
- **`momos proxy`**：
  - 通过已建立的 PVE SSH 连接在本地监听 `--listen`（默认 `127.0.0.1:16443`），转发 TCP 流量到 `<api-endpoint>:6443`；启动时自动提示或生成对应 `https://127.0.0.1:16443` 的临时 kubeconfig 使用方式，支持 `Ctrl+C` 优雅退出。
- **`momos destroy`**：
  - 严格只筛选同时具备 `momos` 与 `momos-cluster-<name>` 标签（且 description 归属匹配）的 VM，绝不触碰非托管 VM。
  - 非 `--yes` 时打印待销毁 VM 列表并要求用户输入集群名确认。
  - 销毁顺序：先销毁 `agent`（若集群仍可达则先 `drain` + `delete node`），再销毁 `server`；默认保留镜像模板，传 `--purge-template` 时连同当前配置引用的模板一起清理。

---

## 4. `cluster.yaml` 完整 Schema 与校验规则

```yaml
apiVersion: momos.io/v1alpha1
kind: Cluster
metadata:
  name: prod-k3s

provider:
  type: proxmox
  proxmox:
    ssh:
      host: 10.39.43.2
      port: 22
      user: root
      keyPath: ""                    # 留空自动尝试 ssh-agent 与 ~/.ssh/id_ed25519 / id_rsa
    proxyJump: auto                  # auto | true | false
    storage: local-zfs               # 必须支持 images 内容类型
    importStorage: local             # 存放/下载 cloud image 的 dir 存储（可选，默认 local）
    vmidStart: 200                   # 新建 VM 起始 VMID，自动跳过已占用 VMID
    template:
      image: local:import/debian-12-genericcloud-amd64.qcow2
      # 也支持预设名: "debian-12" | "debian-13" | "ubuntu-24.04" 或自定义 https://... URL
      vmid: 9000                     # 模板 VMID，若已存在且带 momos-template 标记则复用
      osFamily: debian               # debian（通吃 Debian 12/13 与 Ubuntu 24.04）

network:
  bridge: vmbr0
  vlanTag: 0                         # 可选，0 表示不打 VLAN tag
  cidr: ""                           # 可留空，自动从 PVE bridge 继承（如 192.168.1.0/24）
  gateway: ""                        # 可留空，自动从 PVE 默认路由继承（如 192.168.1.1）
  nameservers: []                    # 可留空，自动从 PVE /etc/resolv.conf 继承
  searchDomain: ""                   # 可留空，自动从 PVE /etc/resolv.conf 继承
  controlPlaneVIP: ""                # 多 server HA 时推荐配置静态 VIP（如 192.168.1.200）
  ipRange: ""                        # 可选，例如 "192.168.1.201-192.168.1.220"，供未显式写 ip 的节点分配

mirror:
  profile: cn                        # cn | default
  transferMode: auto                 # auto | pve-direct | local-upload
  aptMirror: ""                      # 可选覆盖 APT 源 URL
  k3sInstallURL: ""                  # 可选覆盖 K3s 安装脚本 URL
  k3sDownloadBase: ""                # 可选覆盖 K3s 二进制/镜像下载前缀
  registries:                        # 可选，写入 /etc/rancher/k3s/registries.yaml
    docker.io:
      endpoints:
        - "https://docker.m.daocloud.io"

kubernetes:
  engine: k3s                        # 首版支持 k3s，预留 kubeadm
  version: v1.32.3+k3s1
  token: ""                          # 可选，留空时由首节点自动生成并在扩缩容时从集群读取
  disable: []                        # 例如 ["traefik", "servicelb"]
  extraServerArgs: []
  extraAgentArgs: []
  nodeDefaults:
    user: momos
    sshAuthorizedKeys:
      - "~/.ssh/id_ed25519.pub"
    cpu: 4
    memoryMB: 8192
    diskGB: 50

nodes:
  - name: k3s-master-1
    role: server                     # server | agent
    ip: 192.168.1.201                # 静态 IP（推荐显式填写；留空需配合 network.ipRange）
    pveNode: ""                      # 可选，留空时单节点用唯一节点，多节点自动均衡/反亲和
    cpu: 4                           # 0 或省略时继承 nodeDefaults
    memoryMB: 8192
    diskGB: 50
    labels: {}
    taints: []

  - name: k3s-worker-1
    role: agent
    ip: 192.168.1.202
    cpu: 8
    memoryMB: 16384
    diskGB: 100
```

### 配置静态校验规则
- `apiVersion` 必须为 `momos.io/v1alpha1`，`kind` 必须为 `Cluster`。
- `metadata.name` 必须符合 DNS-1123 标签规范（小写字母、数字、`-`，长度 1–40）。
- `provider.type` 首版仅接受 `proxmox`（未知类型给出清晰错误）。
- `kubernetes.engine` 首版仅接受 `k3s`（若填 `kubeadm` 返回明确的“尚未实现，接口已预留”提示）。
- `nodes` 至少包含 1 个 `role: server`；所有 `nodes[].name` 唯一且符合 DNS-1123 hostname；所有显式 `nodes[].ip` 为合法 IPv4 且互不重复。
- 继承网段 `cidr`/`gateway` 后，校验每个节点 IP 与 `controlPlaneVIP` 均属于 `cidr`、不是网络地址/广播地址、且不与 `gateway` 或互相冲突。
- 若存在 ≥ 2 个 `server` 且数量为偶数，`doctor` / `apply` 输出高可用 quorum 告警（建议奇数 1/3/5）。

---

## 5. 代码架构与核心接口设计

### 目录布局

```text
momos/
├── cmd/momos/
│   └── main.go
├── internal/
│   ├── config/               # Schema struct、加载、默认值/网桥继承、校验
│   ├── transport/            # SSH/SFTP Client 接口、Go 原生实现、ProxyJump、LocalForward
│   ├── provider/
│   │   ├── provider.go       # InfraProvider 接口与通用模型
│   │   └── proxmox/          # ProxmoxSSHProvider (pvesh/qm/存储去重/ARP冲突/模板/元数据)
│   ├── osdriver/
│   │   ├── osdriver.go       # OSDriver 接口
│   │   └── debian.go         # DebianFamily (Debian 12/13 & Ubuntu 24.04)
│   ├── engine/
│   │   ├── engine.go         # ClusterEngine 接口
│   │   └── k3s/              # K3sEngine (init/etcd HA/kube-vip/join/drain/status/kubeconfig)
│   ├── mirror/               # Mirror Profile (cn/default)、Cloud Image 预设、registries.yaml
│   └── workflow/             # PhaseRunner、Init/Doctor/Apply/Status/Kubeconfig/Proxy/Destroy
├── docs/
│   └── design.md             # 本文档
├── examples/
│   └── cluster.yaml          # 参考配置
├── Makefile
├── go.mod
└── README.md
```

### 核心三层接口定义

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

## 6. 关键技术细节与安全保障

### 6.1 PVE 无状态元数据标记
- **VM Tags**（遵循 PVE 分号分隔规范）：
  `momos;momos-cluster-<clusterName>;momos-role-<server|agent>`
- **VM Description (Notes)**：
  ```text
  # momos-meta:v1
  {"cluster":"prod-k3s","nodeName":"k3s-master-1","role":"server","ip":"192.168.1.201","managedBy":"momos"}
  ```
- 只有同时命中 `momos-cluster-<name>` Tag 与 `momos-meta:v1` 描述的 VM 才被纳入集群调谐与销毁集合，彻底避免误伤 PVE 上已有业务机（如 `100–107`）。

### 6.2 存储同池去重与资源预检
- 通过 `pvesh get /cluster/resources --type storage --output-format json` 获取各存储状态，再只读解析 `/etc/pve/storage.cfg` 获取底层 ZFS pool（如 `rpool`）或挂载路径。
- 当多个存储位于同一底层 ZFS 池时，可用容量按池去重统计，避免高估剩余磁盘空间。

### 6.3 零依赖 Cloud-Init 模板与 VM 创建
- **镜像准备**：
  - 若 `template.image` 形如 `local:import/<file>`，检查 `/var/lib/vz/import/<file>` 存在即可直接复用。
  - 若为预设名（`debian-12` / `debian-13` / `ubuntu-24.04`）或 URL：
    - `profile: cn` 默认使用清华云镜像站 URL。
    - `transferMode: pve-direct` 由 PVE `curl -fSL` 下载到 `/var/lib/vz/import/`；`local-upload` 由本机下载后经 SFTP 上传到 PVE；`auto` 优先 PVE 直下，探测失败自动切换本机下载并 SFTP 推送。
- **模板创建（零 `snippets`、零 `virt-customize`）**：
  - 检查 `template.vmid` 是否已存在且为 `template=1` + `momos-template` 标签；存在则直接复用。
  - 否则执行：
    1. `qm create <tplID> --name momos-tpl-<os> --memory 2048 --cores 2 --net0 virtio,bridge=<bridge> --scsihw virtio-scsi-single --ostype l26 --agent enabled=1`
    2. 优先使用 PVE 9 `qm set <tplID> --scsi0 <storage>:0,import-from=<image>,discard=on,ssd=1`；若命令报错不支持 `import-from`，自动回退 `qm importdisk <tplID> <localPath> <storage>` + `qm set <tplID> --scsi0 <storage>:vm-<tplID>-disk-0,discard=on,ssd=1`。
    3. `qm set <tplID> --ide2 <storage>:cloudinit --boot order=scsi0 --serial0 socket --vga serial0 --tags "momos;momos-template"`
    4. `qm template <tplID>`
- **克隆与启动**：
  - 自动选择未占用的 `vmid`（从 `vmidStart` 向上递增，避开 `/cluster/resources --type vm` 中所有已存在 VMID 与模板 VMID）。
  - `qm clone <tplID> <vmid> --name <nodeName> --full 1 --storage <storage>`
  - 将公钥写入宿主机临时文件（如 `/tmp/momos-keys-<vmid>.pub`），`qm set` 应用 `--ciuser`、`--sshkeys`、`--ipconfig0 ip=<ip>/<prefix>,gw=<gw>`、`--nameserver`、`--searchdomain`、`--cores`、`--memory`、`--tags`、`--description` 后立即删除临时公钥文件。
  - 若目标 `diskGB` 大于模板默认容量，执行 `qm resize <vmid> scsi0 <diskGB>G`。
  - `qm start <vmid>`，然后通过 `DialMachine`（支持自动 ProxyJump）轮询等待 VM SSH 就绪（默认超时 180s）。

### 6.4 静态 IP 冲突检测
- 针对待新建 VM 的静态 IP（及尚未使用的 `controlPlaneVIP`）：
  1. 读取 PVE 所有现有 VM 配置，解析 `ipconfig*` 字段检查是否已被其他非本集群 VM 配置占用。
  2. 在 PVE 宿主机执行只读网络探测（`ping -c 1 -W 1 <ip>` 与 `ip neigh show <ip>`），若目标 IP 在局域网活跃，立即判定冲突并中断创建。

### 6.5 幂等 7 阶段 `apply` 流水线与 K3s HA
1. **Inspect & Validate**：读取 PVE 快照、继承网桥 `cidr`/`gateway`/`nameservers`/`searchDomain`、静态与动态校验（资源、存储、IP 冲突）。
2. **Diff Plan**：对比期望节点与现有托管 VM，生成 `Create` / `Delete` / `Keep` 计划（支持 `--dry-run`）。
3. **Ensure Template**：仅当有待新建节点时确保基础模板就绪。
4. **Provision VMs**：并发克隆、配置 Cloud-Init、扩容磁盘、启动新 VM，并等待 SSH（含自动 ProxyJump）就绪。
5. **OS Bootstrap**：并发对新节点运行 `DebianFamily` 驱动（APT 换源、sysctl、基础包、`qemu-guest-agent`、`/etc/rancher/k3s/registries.yaml`）。
6. **K3s Reconcile**：
   - 首台 `server` 始终开启 `--cluster-init`（嵌入式 etcd），添加 `--tls-san`、`--node-ip`、`--node-name`、labels/taints/disable。
   - 多 server 且配置 `controlPlaneVIP` 时，写入 `kube-vip-rbac.yaml` 与 `kube-vip.yaml`（ARP 模式 DaemonSet）。
   - 扩容读取 `/var/lib/rancher/k3s/server/node-token` 并加入新 server/agent（已运行对应服务则幂等跳过）。
   - 缩容禁止将 `server` 缩容至 0；删除前在健康 `server` 执行 `kubectl drain` & `kubectl delete node`，再停机并 `qm destroy --purge`。
   - 国内安装使用 `INSTALL_K3S_MIRROR=cn` + `https://rancher-mirror.rancher.cn/k3s/k3s-install.sh`，并支持 `local-upload` 经 SFTP 推送后 `INSTALL_K3S_SKIP_DOWNLOAD=true`。
7. **Verify & Summary**：等待全部目标节点达到 `Ready`，输出集群状态表与 `momos kubeconfig` / `momos proxy` 使用指引。

---

## 7. 分阶段实施计划（Phases）

| Phase | 范围与主要包 | 核心交付物与验收标准 |
| :--- | :--- | :--- |
| **Phase 1** | 脚手架、配置与镜像层 (`go.mod`, `internal/config`, `internal/mirror`) | 完整 `Cluster` 配置结构体、YAML 加载、默认值与网桥继承、严格校验规则；`cn`/`default` Mirror Profile、Cloud Image URL 预设、`registries.yaml` 渲染；全覆盖单测通过 |
| **Phase 2** | 纯 Go SSH/SFTP 与 ProxyJump (`internal/transport`) | `Runner` 接口、Go 原生 SSH/SFTP 实现（agent + 私钥）、自动 `ProxyJump`（本机→PVE→VM）、`LocalForward` 本地端口转发；基于内存 SSH Server 的单测通过 |
| **Phase 3** | Proxmox SSH Provider (`internal/provider`, `internal/provider/proxmox`) | `InfraProvider` 接口与 `ProxmoxSSHProvider` 全实现（`pvesh` JSON 解析、ZFS 同池去重、网桥发现、ARP/ping+`ipconfig0` IP 冲突检测、零 `snippets` 模板创建与 `import-from`/回退、VM tags+description 元数据解析、多节点反亲和、安全删除）；基于 Mock Runner 的单测通过 |
| **Phase 4** | OS 驱动与 K3s 引擎 (`internal/osdriver`, `internal/engine`, `internal/engine/k3s`) | `DebianFamily` 驱动与 `K3sEngine` 全实现（幂等检查、国内源与 `local-upload`、embedded etcd `--cluster-init`、`kube-vip` ARP 清单、server/agent 并发加入、节点状态解析、优雅 drain/移除、kubeconfig 重写）；Mock 单测覆盖正常与边界路径 |
| **Phase 5** | 编排工作流与全部 CLI 命令 (`internal/workflow`, `internal/cli`, `cmd/momos`) | `PhaseRunner` 进度框架与全部命令：`init`、`doctor`、`apply`（含 `--dry-run`、创建、扩容、缩容）、`status`（table/json）、`kubeconfig`、`proxy`、`destroy`、`version`；Mock 端到端生命周期集成测试通过 |
| **Phase 6** | 文档、示例与构建验证 (`README.md`, `examples/cluster.yaml`, `Makefile`) | 完善使用文档、示例配置、`Makefile`（`build`/`test`/`vet`/`build-all`）；`go test -race ./...`、`go vet ./...`、`go build ./cmd/momos` 全部通过，CLI 实测命令帮助与校验行为正常 |

> **安全红线**：在整个实现与自动化测试阶段，**严禁对真实 PVE (`10.39.43.2`) 执行任何写入、创建模板/VM 或修改配置的操作**。所有测试通过 Mock / 内存 SSH Server 完成；真实环境仅在用户后续明确授权后进行联调。
