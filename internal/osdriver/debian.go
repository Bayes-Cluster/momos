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
	Profile   string
	APTMirror string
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
	cmd := "sudo -n sh -c " + quote(bootstrapScript) + " sh " + quote(id) + " " + quote(archive) + " " + quote(security)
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
  cloud-init status --wait || status=$?
  [ "$status" -eq 0 ] || [ "$status" -eq 2 ]
fi

# Derive each update from the original sources so mirror changes can be replayed.
mkdir -p /var/lib/momos/apt
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
for source in /etc/apt/sources.list /etc/apt/sources.list.d/*.list /etc/apt/sources.list.d/*.sources; do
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
apt-get -o DPkg::Lock::Timeout=120 -o Acquire::Retries=3 update
apt-get -o DPkg::Lock::Timeout=120 -o Acquire::Retries=3 install -y ca-certificates curl iptables iproute2 qemu-guest-agent
systemctl enable --now qemu-guest-agent
`
