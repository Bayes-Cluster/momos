package osdriver

import (
	"context"
	"fmt"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/mirror"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

type OSDriver interface {
	Family() string
	Bootstrap(context.Context, transport.Runner, BootstrapOptions) error
}

type BootstrapOptions struct {
	Profile           string
	APTMirror         string
	DataDiskMountPath string
}

type DebianFamily struct{}

func New(family string) (OSDriver, error) {
	if family == "debian" || family == "" {
		return DebianFamily{}, nil
	}
	return nil, fmt.Errorf("unsupported OS family %q", family)
}

func (DebianFamily) Family() string { return "debian" }

func (DebianFamily) Bootstrap(ctx context.Context, host transport.Runner, opts BootstrapOptions) error {
	result, err := run(ctx, host, "cat /etc/os-release")
	if err != nil {
		return fmt.Errorf("detect guest OS: %w", err)
	}
	var id string
	for _, line := range strings.Split(result.Stdout, "\n") {
		if value, ok := strings.CutPrefix(line, "ID="); ok {
			id = strings.Trim(strings.TrimSpace(value), `"'`)
			break
		}
	}
	if id != "debian" && id != "ubuntu" {
		return fmt.Errorf("unsupported guest OS %q", id)
	}
	profile, err := mirror.Resolve(config.Mirror{Profile: opts.Profile, AptMirror: opts.APTMirror})
	if err != nil {
		return err
	}
	archive, err := profile.APTURL(id)
	if err != nil {
		return err
	}
	security := archive
	if id == "debian" {
		security = "https://deb.debian.org/debian-security"
		if profile.Name == mirror.CN {
			security = "https://mirrors.tuna.tsinghua.edu.cn/debian-security"
		}
	} else if profile.Name == mirror.Default && opts.APTMirror == "" {
		security = "https://security.ubuntu.com/ubuntu"
	}
	cmd := "sudo -n sh -c " + quote(bootstrapScript) + " sh " + quote(id) + " " + quote(archive) + " " + quote(security) + " " + quote(opts.DataDiskMountPath)
	if _, err := run(ctx, host, cmd); err != nil {
		return fmt.Errorf("bootstrap %s guest: %w", id, err)
	}
	return nil
}

func run(ctx context.Context, host transport.Runner, cmd string) (transport.ExecResult, error) {
	result, err := host.Run(ctx, cmd)
	if err == nil && result.ExitCode != 0 {
		err = fmt.Errorf("remote exit %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return result, err
}

func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

const aptRewrite = `rewrite_apt() {
  archive=$(printf '%s' "$2" | sed 's/[\\&@]/\\&/g')
  security=$(printf '%s' "$3" | sed 's/[\\&@]/\\&/g')
  if [ "$1" = debian ]; then
    sed -E -e "s@https?://(deb|security)[.]debian[.]org/debian-security([[:space:]/]|$)@${security}\2@g" \
      -e "s@https?://(deb|ftp([.][[:alnum:]-]+)?)[.]debian[.]org/debian([[:space:]/]|$)@${archive}\3@g" "$4"
  else
    sed -E -e "s@https?://security[.]ubuntu[.]com/ubuntu([[:space:]/]|$)@${security}\1@g" \
      -e "s@https?://([[:alnum:]-]+[.])?archive[.]ubuntu[.]com/ubuntu([[:space:]/]|$)@${archive}\2@g" "$4"
  fi
}
`

const bootstrapScript = `set -eu
` + aptRewrite + `
if command -v cloud-init >/dev/null 2>&1; then
  status=0
  timeout 20 cloud-init status --wait || status=$?
  if [ "$status" -eq 124 ]; then
    # cloud-init final stage may stall on unreachable default upstream APT mirrors during update.
    pkill -x apt-get 2>/dev/null || true
    sleep 1
  fi
fi

# Derive each update from the original sources so mirror changes can be replayed.
mkdir -p /var/lib/momos/apt
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
for source in /etc/apt/sources.list /etc/apt/sources.list.d/*.list /etc/apt/sources.list.d/*.sources /etc/apt/mirrors/*.list; do
  [ -f "$source" ] || continue
  backup="/var/lib/momos/apt/${source#/etc/apt/}"
  input=$source
  if [ -f "$backup" ]; then input=$backup; fi
  rewrite_apt "$1" "$2" "$3" "$input" > "$tmp/sources"
  if ! cmp -s "$source" "$tmp/sources"; then
    if [ ! -f "$backup" ]; then
      mkdir -p "$(dirname "$backup")"
      cp -- "$source" "$backup"
    fi
    install -m 0644 "$tmp/sources" "$source"
  fi
done

printf '%s\n' overlay br_netfilter > /etc/modules-load.d/momos.conf
modprobe overlay
modprobe br_netfilter
printf '%s\n' 'net.ipv4.ip_forward = 1' 'net.bridge.bridge-nf-call-iptables = 1' 'net.bridge.bridge-nf-call-ip6tables = 1' > /etc/sysctl.d/90-momos.conf
sysctl --system
export DEBIAN_FRONTEND=noninteractive
apt-get -o DPkg::Lock::Timeout=120 -o Acquire::http::Timeout=15 -o Acquire::https::Timeout=15 -o Acquire::Retries=3 update
apt-get -o DPkg::Lock::Timeout=120 -o Acquire::http::Timeout=15 -o Acquire::https::Timeout=15 -o Acquire::Retries=3 install -y ca-certificates curl iptables iproute2 qemu-guest-agent e2fsprogs
systemctl enable --now qemu-guest-agent
if [ -n "${4:-}" ]; then
  data_dev=""
  i=0
  while [ -z "$data_dev" ] && [ "$i" -lt 15 ]; do
    if [ -b /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1 ]; then
      data_dev=$(readlink -f /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1)
    else
      root_src=$(findmnt -n -o SOURCE / 2>/dev/null || true)
      root_pk=$(lsblk -no PKNAME "$root_src" 2>/dev/null | head -n1 || true)
      for d in $(lsblk -dnpo NAME,TYPE | awk '$2=="disk"{print $1}'); do
        [ "$(basename "$d")" = "$root_pk" ] && continue
        if [ -z "$(lsblk -npo NAME "$d" | tail -n +2)" ]; then
          data_dev="$d"
          break
        fi
      done
    fi
    [ -n "$data_dev" ] || { sleep 1; i=$((i + 1)); }
  done
  [ -n "$data_dev" ] && [ -b "$data_dev" ]
  if ! blkid "$data_dev" >/dev/null 2>&1; then
    mkfs.ext4 -F "$data_dev"
  fi
  uuid=$(blkid -s UUID -o value "$data_dev")
  [ -n "$uuid" ]
  mkdir -p "$4"
  if ! grep -Fq "UUID=${uuid} " /etc/fstab; then
    printf 'UUID=%s %s ext4 defaults,nofail 0 2\n' "$uuid" "$4" >> /etc/fstab
  fi
  mountpoint -q "$4" || mount "$4"
fi
`
