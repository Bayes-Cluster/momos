package proxmox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Bayes-Cluster/momos/internal/mirror"
	"github.com/Bayes-Cluster/momos/internal/provider"
	"github.com/Bayes-Cluster/momos/internal/transport"
	"golang.org/x/crypto/ssh"
)

type Options struct {
	Profile      mirror.Profile
	HTTPClient   *http.Client
	GuestHostKey ssh.HostKeyCallback
}

type ProxmoxSSHProvider struct {
	runner     transport.Runner
	opts       Options
	mu         sync.Mutex
	templateMu sync.Mutex
	nodeMu     map[string]*sync.Mutex
	entry      string
	ids        map[int]bool
}

func New(runner transport.Runner, opts Options) *ProxmoxSSHProvider {
	return &ProxmoxSSHProvider{
		runner: runner,
		opts:   opts,
		nodeMu: make(map[string]*sync.Mutex),
		ids:    make(map[int]bool),
	}
}

func (p *ProxmoxSSHProvider) nodeLock(node string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.nodeMu == nil {
		p.nodeMu = make(map[string]*sync.Mutex)
	}
	m, ok := p.nodeMu[node]
	if !ok {
		m = &sync.Mutex{}
		p.nodeMu[node] = m
	}
	return m
}

var _ provider.InfraProvider = (*ProxmoxSSHProvider)(nil)

func (p *ProxmoxSSHProvider) Name() string { return "proxmox" }

var shellWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@+-]+$`)
var nodeWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)

func command(args ...string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = arg
		if !shellWord.MatchString(arg) {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
		}
	}
	return strings.Join(quoted, " ")
}

func checked(ctx context.Context, r transport.Runner, cmd string) (string, error) {
	result, err := r.Run(ctx, cmd)
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		// The command may contain user-supplied credentials or configuration.
		return "", fmt.Errorf("%s exited %d: %s", strings.Fields(cmd)[0], result.ExitCode, strings.TrimSpace(result.Stderr+" "+result.Stdout))
	}
	return result.Stdout, nil
}

func (p *ProxmoxSSHProvider) entryNode(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entry != "" {
		return p.entry, nil
	}
	out, err := checked(ctx, p.runner, "hostname -s")
	if err != nil {
		return "", err
	}
	p.entry = strings.TrimSpace(out)
	if !nodeWord.MatchString(p.entry) {
		p.entry = ""
		return "", errors.New("invalid PVE hostname")
	}
	return p.entry, nil
}

func (p *ProxmoxSSHProvider) onNode(ctx context.Context, node, cmd string) (string, error) {
	if node != "" {
		entry, err := p.entryNode(ctx)
		if err != nil {
			return "", err
		}
		if node != entry {
			if !nodeWord.MatchString(node) {
				return "", fmt.Errorf("invalid PVE node %q", node)
			}
			cmd = command("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", node, cmd)
		}
	}
	return checked(ctx, p.runner, cmd)
}

func (p *ProxmoxSSHProvider) api(ctx context.Context, dest any, args ...string) error {
	out, err := checked(ctx, p.runner, command(append(append([]string{"pvesh", "get"}, args...), "--output-format", "json")...))
	if err != nil {
		return fmt.Errorf("PVE API %s: %w", args[0], err)
	}
	if err := json.Unmarshal([]byte(out), dest); err != nil {
		return fmt.Errorf("decode PVE API %s: %w", args[0], err)
	}
	return nil
}

type resource struct {
	VMID     int     `json:"vmid"`
	Node     string  `json:"node"`
	Type     string  `json:"type"`
	Status   string  `json:"status"`
	Tags     string  `json:"tags"`
	Storage  string  `json:"storage"`
	Shared   pveFlag `json:"shared"`
	Template pveFlag `json:"template"`
	MaxCPU   int     `json:"maxcpu"`
	CPU      float64 `json:"cpu"`
	MaxMem   uint64  `json:"maxmem"`
	Mem      uint64  `json:"mem"`
	MaxDisk  uint64  `json:"maxdisk"`
	Disk     uint64  `json:"disk"`
	Content  string  `json:"content"`
}

type pveFlag bool

func (f *pveFlag) UnmarshalJSON(value []byte) error {
	switch string(value) {
	case "1", `"1"`, "true", `"true"`:
		*f = true
	case "0", `"0"`, "false", `"false"`, "null":
		*f = false
	default:
		return fmt.Errorf("invalid PVE boolean %s", value)
	}
	return nil
}

func configFlag(cfg map[string]json.RawMessage, key string) bool {
	value := field(cfg, key)
	return value == "1" || value == "true"
}

func (p *ProxmoxSSHProvider) resources(ctx context.Context, kind string) ([]resource, error) {
	var rows []resource
	err := p.api(ctx, &rows, "/cluster/resources", "--type", kind)
	return rows, err
}

func (p *ProxmoxSSHProvider) vmConfig(ctx context.Context, r resource) (map[string]json.RawMessage, error) {
	var cfg map[string]json.RawMessage
	err := p.api(ctx, &cfg, fmt.Sprintf("/nodes/%s/qemu/%d/config", r.Node, r.VMID))
	return cfg, err
}

func field(cfg map[string]json.RawMessage, key string) string {
	var parsed string
	if json.Unmarshal(cfg[key], &parsed) == nil {
		return parsed
	}
	return string(cfg[key])
}

func tagsHave(value string, want ...string) bool {
	tags := strings.Split(value, ";")
	for _, tag := range want {
		if !slices.Contains(tags, tag) {
			return false
		}
	}
	return true
}

func (p *ProxmoxSSHProvider) DialMachine(ctx context.Context, m provider.Machine, cfg provider.MachineSSHConfig) (transport.Runner, error) {
	return transport.DialProxyJump(ctx, transport.SSHConfig{Host: m.IP, Port: 22, User: cfg.User, KeyPath: cfg.KeyPath, HostKeyCallback: p.opts.GuestHostKey}, p.runner, cfg.ProxyJump)
}

func difference(total, used uint64) uint64 {
	if total > used {
		return total - used
	}
	return 0
}

func (p *ProxmoxSSHProvider) cleanup(ctx context.Context, node string, args ...string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, err := p.onNode(cleanupCtx, node, command(args...))
	return err
}

func number(value int) string { return strconv.Itoa(value) }
