package k3s

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

type Engine struct {
	HTTPClient *http.Client
}

var _ engine.ClusterEngine = (*Engine)(nil)

func New(name string) (*Engine, error) {
	switch name {
	case "", "k3s":
		return &Engine{}, nil
	case "kubeadm":
		return nil, fmt.Errorf("kubeadm is not implemented; the cluster engine interface is reserved for it")
	default:
		return nil, fmt.Errorf("unsupported Kubernetes engine %q", name)
	}
}

func (*Engine) Name() string { return "k3s" }

func (*Engine) CanInitialize(ctx context.Context, host transport.Runner) (bool, error) {
	const script = `set -eu
if [ -e /var/lib/rancher/k3s/server/db/etcd/member ] || [ -e /var/lib/rancher/k3s/server/node-token ]; then
  exit 10
fi
state=$(systemctl show --property LoadState --value k3s.service)
case "$state" in
  not-found) exit 0 ;;
  loaded|masked|error|bad-setting) exit 10 ;;
  *) printf '%s\n' "Unexpected K3s unit load state: $state" >&2; exit 11 ;;
esac
`
	result, err := host.Run(ctx, "sudo -n sh -c "+quote(script))
	if err != nil {
		return false, fmt.Errorf("inspect K3s initialization state: %w", err)
	}
	switch result.ExitCode {
	case 0:
		return true, nil
	case 10:
		return false, nil
	default:
		return false, remoteError("inspect K3s initialization state", result)
	}
}

func (e *Engine) InitFirstServer(ctx context.Context, host transport.Runner, spec engine.InitSpec) (*engine.JoinInfo, error) {
	if err := validateNode(spec.NodeSpec, spec.ControlPlaneVIP); err != nil {
		return nil, err
	}
	active, err := serviceActive(ctx, host, "k3s")
	if err != nil {
		return nil, err
	}
	if err := e.ConfigureVIP(ctx, host, spec.ControlPlaneVIP, spec.ServerCount); err != nil {
		return nil, err
	}
	if !active {
		args := append(serverArgs(spec.NodeSpec, spec.InstallSpec, spec.ControlPlaneVIP), "--cluster-init")
		if err := e.install(ctx, host, spec.InstallSpec, args, spec.Token); err != nil {
			return nil, err
		}
	}
	token, err := readToken(ctx, host)
	if err != nil {
		return nil, err
	}
	return &engine.JoinInfo{ServerURL: apiURL(spec.IP), Token: token}, nil
}

func (e *Engine) ReadJoinInfo(ctx context.Context, host transport.Runner) (*engine.JoinInfo, error) {
	token, err := readToken(ctx, host)
	if err != nil {
		return nil, err
	}
	const command = `sudo -n k3s kubectl get node "$(hostname)" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}'`
	result, err := checked(ctx, host, "read server address", command)
	if err != nil {
		return nil, err
	}
	for _, value := range strings.Fields(result.Stdout) {
		if ip, err := netip.ParseAddr(value); err == nil && ip.Is4() {
			return &engine.JoinInfo{Token: token, ServerURL: apiURL(ip.String())}, nil
		}
	}
	return nil, fmt.Errorf("running server has no Kubernetes InternalIP")
}

func (e *Engine) JoinServer(ctx context.Context, host transport.Runner, spec engine.JoinSpec) error {
	return e.join(ctx, host, spec, true)
}

func (e *Engine) JoinAgent(ctx context.Context, host transport.Runner, spec engine.JoinSpec) error {
	return e.join(ctx, host, spec, false)
}

func (e *Engine) join(ctx context.Context, host transport.Runner, spec engine.JoinSpec, server bool) error {
	service := "k3s-agent"
	args := append([]string{"agent"}, spec.ExtraAgentArgs...)
	args = append(args, nodeArgs(spec.NodeSpec)...)
	if server {
		service = "k3s"
		args = serverArgs(spec.NodeSpec, spec.InstallSpec, spec.ControlPlaneVIP)
	}
	active, err := serviceActive(ctx, host, service)
	if err != nil || active {
		return err
	}
	if err := validateNode(spec.NodeSpec, spec.ControlPlaneVIP); err != nil {
		return err
	}
	endpoint, err := normalizeEndpoint(spec.JoinInfo.ServerURL)
	if err != nil {
		return fmt.Errorf("join endpoint: %w", err)
	}
	if strings.TrimSpace(spec.JoinInfo.Token) == "" {
		return fmt.Errorf("join token is empty")
	}
	args = append(args, "--server", endpoint)
	return e.install(ctx, host, spec.InstallSpec, args, spec.JoinInfo.Token)
}

func serviceActive(ctx context.Context, host transport.Runner, service string) (bool, error) {
	result, err := host.Run(ctx, "sudo -n systemctl is-active --quiet "+service)
	if err != nil {
		return false, fmt.Errorf("check %s service: %w", service, err)
	}
	switch result.ExitCode {
	case 0:
		return true, nil
	case 3, 4:
		return false, nil
	default:
		return false, remoteError("check "+service+" service", result)
	}
}

func readToken(ctx context.Context, host transport.Runner) (string, error) {
	result, err := checked(ctx, host, "read node-token", "sudo -n cat /var/lib/rancher/k3s/server/node-token")
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(result.Stdout)
	if token == "" {
		return "", fmt.Errorf("K3s node-token is empty")
	}
	return token, nil
}

func serverArgs(node engine.NodeSpec, spec engine.InstallSpec, vip string) []string {
	args := append([]string{"server"}, spec.ExtraServerArgs...)
	args = append(args, nodeArgs(node)...)
	args = append(args, "--tls-san", node.IP)
	if vip != "" {
		args = append(args, "--tls-san", vip)
	}
	for _, name := range spec.Disable {
		args = append(args, "--disable", name)
	}
	return args
}

func nodeArgs(node engine.NodeSpec) []string {
	args := []string{"--node-ip", node.IP, "--node-name", node.Name}
	labels := make([]string, 0, len(node.Labels))
	for name := range node.Labels {
		labels = append(labels, name)
	}
	sort.Strings(labels)
	for _, name := range labels {
		args = append(args, "--node-label", name+"="+node.Labels[name])
	}
	for _, taint := range node.Taints {
		args = append(args, "--node-taint", taint)
	}
	return args
}

func validateNode(node engine.NodeSpec, vip string) error {
	if node.Name == "" {
		return fmt.Errorf("K3s node name is required")
	}
	for _, value := range []string{node.IP, vip} {
		if value == "" && node.IP != "" {
			continue
		}
		if addr, err := netip.ParseAddr(value); err != nil || !addr.Is4() {
			return fmt.Errorf("invalid K3s IPv4 address %q", value)
		}
	}
	return nil
}

func apiURL(ip string) string {
	return "https://" + net.JoinHostPort(ip, "6443")
}

func normalizeEndpoint(value string) (string, error) {
	if !strings.Contains(value, "://") {
		if addr, err := netip.ParseAddr(value); err == nil {
			return apiURL(addr.String()), nil
		}
		value = "https://" + value
	}
	endpoint, err := url.Parse(value)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return "", fmt.Errorf("invalid HTTPS Kubernetes API endpoint %q", value)
	}
	if endpoint.Port() == "" {
		endpoint.Host = net.JoinHostPort(endpoint.Hostname(), "6443")
	}
	endpoint.Path = ""
	return endpoint.String(), nil
}

func checked(ctx context.Context, host transport.Runner, action, command string) (transport.ExecResult, error) {
	result, err := host.Run(ctx, command)
	if err != nil {
		return result, fmt.Errorf("%s: %w", action, err)
	}
	if result.ExitCode != 0 {
		return result, remoteError(action, result)
	}
	return result, nil
}

func remoteError(action string, result transport.ExecResult) error {
	return fmt.Errorf("%s: remote exit %d: %s", action, result.ExitCode, strings.TrimSpace(result.Stderr))
}

func quote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func quoteArgs(args []string) string {
	escaped := make([]string, len(args))
	for i, arg := range args {
		escaped[i] = quote(arg)
	}
	return strings.Join(escaped, " ")
}

func remoteTemp(ctx context.Context, host transport.Runner) (string, func(), error) {
	result, err := checked(ctx, host, "create temporary directory", "mktemp -d")
	if err != nil {
		return "", nil, err
	}
	dir := strings.TrimSpace(result.Stdout)
	if !path.IsAbs(dir) || dir == "/" || dir == "/tmp" {
		return "", nil, fmt.Errorf("invalid remote temporary directory %q", dir)
	}
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = host.Run(cleanupCtx, "rm -rf -- "+quote(dir))
	}
	return dir, cleanup, nil
}

func installFile(ctx context.Context, host transport.Runner, src, dst string, mode fs.FileMode) error {
	// Publish files atomically so K3s's manifest watcher only sees complete writes.
	const script = `set -eu
install -d -m 0755 "$(dirname "$3")"
tmp=$(mktemp "$3.XXXXXX")
trap 'rm -f -- "$tmp"' EXIT
install -m "$1" "$2" "$tmp"
mv -f -- "$tmp" "$3"
`
	command := "sudo -n sh -c " + quote(script) + " sh " + quoteArgs([]string{fmt.Sprintf("%04o", mode.Perm()), src, dst})
	_, err := checked(ctx, host, "install "+dst, command)
	return err
}

func uploadFile(ctx context.Context, host transport.Runner, dir, dst string, contents []byte, mode fs.FileMode) error {
	src := path.Join(dir, path.Base(dst))
	if err := host.Upload(ctx, contents, src, 0600); err != nil {
		return fmt.Errorf("stage %s: %w", dst, err)
	}
	return installFile(ctx, host, src, dst, mode)
}
