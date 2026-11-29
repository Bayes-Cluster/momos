# momos

momos 通过 SSH 在 Proxmox VE 上部署和管理 K3s。它以 `cluster.yaml` 声明期望的 VM 和节点，通过 PVE 标签及描述识别所属 VM，并查询 K3s 的实时节点状态。

## 准备

- 构建需要 Go 1.27.4 或更新的版本。生成的 CLI 是单个二进制。
- PVE SSH 账户需要能读取集群、存储和网络配置，并执行 `qm`、`pvesh` 和 `pvesm`。多节点 PVE 需要节点间 SSH 和 SCP 可用。
- 将已验证的 PVE 主机公钥加入 OpenSSH `known_hosts`。认证支持 SSH agent、指定私钥和默认私钥文件。来宾若无已知公钥，momos 在本次运行中记住首次见到的公钥。
- `storage` 需要支持 `images`。下载云镜像时，`importStorage` 需要是启用了 `import` 内容类型的目录存储。
- 支持 Debian 12、Debian 13、Ubuntu 24.04 云镜像和 K3s。参见 [设计文档](docs/design.md) 和 [示例配置](examples/cluster.yaml)。

## 部署

```sh
make build
./bin/momos init --pve-ssh root@pve.example.net --name lab --servers 1 --agents 2
./bin/momos doctor -f cluster.yaml
./bin/momos apply -f cluster.yaml --dry-run
./bin/momos apply -f cluster.yaml
./bin/momos status -f cluster.yaml -o table
./bin/momos kubeconfig -f cluster.yaml -o lab.kubeconfig
```

`init` 探测网桥、可用于镜像的存储和空闲静态 IPv4。如需指定起点、网桥或存储，可使用 `--start-ip`、`--bridge` 或 `--storage`。编辑配置中的 `sshAuthorizedKeys`，使其指向来宾登录所用的本机公钥。

扩缩容时，在 `nodes` 中增删节点，再运行 `apply`。缩容会先排空并删除 Kubernetes 节点，移除 server 时还会等待 etcd 成员移除。交互确认需要输入集群名，自动化可使用 `--yes`。保留节点支持调整 CPU 和内存以及增大磁盘。修改节点 IP、角色或所在 PVE 节点时，用新节点名替换原节点。server 使用嵌入式 etcd。高可用部署通常使用 3 台 server，可配置一个同网段空闲 IP 作为 `controlPlaneVIP`。

## 镜像和访问

`cn` Profile 使用国内源，Debian 云镜像来自南京大学，Ubuntu 云镜像和 APT 使用清华源，K3s 使用 Rancher 国内源。`default` 使用上游源。`template.image` 接受预设名、HTTPS URL 或已有导入卷，如 `local:import/debian-12-genericcloud-amd64.qcow2`。`transferMode: auto` 在 PVE 云镜像探测或下载失败后尝试从本机下载并经 SFTP 上传。也可指定 `pve-direct` 或 `local-upload`。

如果工作站无法直连 VM，可以保留下面第一条命令运行，再从另一终端导出代理所用的 kubeconfig。导出文件的权限为 `0600`，代理可按 Ctrl+C 退出。

```sh
./bin/momos proxy -f cluster.yaml --listen 127.0.0.1:16443
./bin/momos kubeconfig -f cluster.yaml --server https://127.0.0.1:16443 -o lab.kubeconfig
```

## 销毁

```sh
./bin/momos destroy -f cluster.yaml
./bin/momos destroy -f cluster.yaml --yes --purge-template
```

销毁按 agent、server 的顺序执行，逐台复核 VM 归属。`--purge-template` 同时删除配置指定的托管模板及其副本。保留的下载镜像仍可用于下一次部署。

## 构建与测试

```sh
make build
make vet
make test
make build-all
```

`make test` 运行竞态检测和 Mock 生命周期测试。传输测试通过本地 SSH 服务运行，SFTP 使用内存文件系统。`make build-all` 构建 Linux、macOS 和 Windows 的 amd64、arm64 二进制。
