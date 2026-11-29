package k3s

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/transport"
)

func (*Engine) ConfigureServerSAN(ctx context.Context, host transport.Runner, vip string) error {
	if vip == "" {
		return nil
	}
	addr, err := netip.ParseAddr(vip)
	if err != nil || !addr.Is4() {
		return fmt.Errorf("invalid kube-vip IPv4 address %q", vip)
	}
	pidResult, err := checked(ctx, host, "read K3s server PID", "sudo -n systemctl show --property MainPID --value k3s")
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidResult.Stdout))
	if err != nil || pid <= 1 {
		return fmt.Errorf("no active K3s server process")
	}
	result, err := checked(ctx, host, "read K3s server arguments", fmt.Sprintf("sudo -n cat /proc/%d/cmdline", pid))
	if err != nil {
		return err
	}
	args := strings.Split(strings.TrimSuffix(result.Stdout, "\x00"), "\x00")
	if len(args) < 2 || args[0] != "/usr/local/bin/k3s" || args[1] != "server" {
		return fmt.Errorf("unexpected K3s server invocation")
	}
	for i, arg := range args {
		if arg == "--tls-san="+vip || (arg == "--tls-san" && i+1 < len(args) && args[i+1] == vip) {
			return nil
		}
	}
	// CLI SAN flags take precedence over config.yaml. Preserve the argv from
	// the installed service and use a drop-in so only this service is restarted.
	args = append(args, "--tls-san", vip)
	for i, arg := range args {
		args[i] = strconv.Quote(strings.ReplaceAll(arg, "%", "%%"))
	}
	dropIn := "[Service]\nExecStart=\nExecStart=:" + strings.Join(args, " ") + "\n"
	dir, cleanup, err := remoteTemp(ctx, host)
	if err != nil {
		return err
	}
	defer cleanup()
	const file = "/etc/systemd/system/k3s.service.d/90-momos-vip.conf"
	if err := uploadFile(ctx, host, dir, file, []byte(dropIn), 0600); err != nil {
		return err
	}
	_, err = checked(ctx, host, "restart K3s with the new VIP certificate SAN", "sudo -n systemctl daemon-reload && sudo -n systemctl restart k3s")
	return err
}

func (*Engine) HasVIP(ctx context.Context, host transport.Runner, vip string) (bool, error) {
	const query = kubectl + " -n kube-system get daemonset kube-vip --ignore-not-found -o json"
	result, err := checked(ctx, host, "inspect kube-vip DaemonSet", query)
	if err != nil || strings.TrimSpace(result.Stdout) == "" {
		return false, err
	}
	var ds struct {
		Spec struct {
			Template struct {
				Spec struct {
					ServiceAccountName string
					Containers         []struct {
						Name string
						Env  []struct{ Name, Value string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(result.Stdout), &ds); err != nil {
		return false, fmt.Errorf("decode kube-vip DaemonSet: %w", err)
	}
	pod := ds.Spec.Template.Spec
	if pod.ServiceAccountName != "kube-vip" {
		return false, nil
	}
	for _, container := range pod.Containers {
		if container.Name == "kube-vip" {
			env := make(map[string]string, len(container.Env))
			for _, item := range container.Env {
				env[item.Name] = item.Value
			}
			return env["address"] == vip && env["cp_enable"] == "true" && env["vip_arp"] == "true", nil
		}
	}
	return false, nil
}

func (*Engine) ConfigureVIP(ctx context.Context, host transport.Runner, vip string, serverCount int) error {
	if serverCount < 2 || vip == "" {
		return nil
	}
	addr, err := netip.ParseAddr(vip)
	if err != nil || !addr.Is4() {
		return fmt.Errorf("invalid kube-vip IPv4 address %q", vip)
	}
	dir, cleanup, err := remoteTemp(ctx, host)
	if err != nil {
		return err
	}
	defer cleanup()
	const manifests = "/var/lib/rancher/k3s/server/manifests/"
	if err := uploadFile(ctx, host, dir, manifests+"kube-vip-rbac.yaml", []byte(vipRBAC), 0644); err != nil {
		return err
	}
	return uploadFile(ctx, host, dir, manifests+"kube-vip.yaml", []byte(fmt.Sprintf(vipDaemonSet, addr.String())), 0644)
}

const vipRBAC = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: kube-vip
  namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: kube-vip
  namespace: kube-system
rules:
  - apiGroups: ["coordination.k8s.io"]
    resources: ["leases"]
    verbs: ["get", "list", "watch", "create", "update", "patch"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["create", "patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: kube-vip
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: kube-vip
subjects:
  - kind: ServiceAccount
    name: kube-vip
    namespace: kube-system
`

const vipDaemonSet = `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: kube-vip
  namespace: kube-system
spec:
  selector:
    matchLabels:
      app: kube-vip
  template:
    metadata:
      labels:
        app: kube-vip
    spec:
      serviceAccountName: kube-vip
      hostNetwork: true
      priorityClassName: system-node-critical
      tolerations:
        - operator: Exists
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
              - matchExpressions:
                  - key: node-role.kubernetes.io/control-plane
                    operator: Exists
              - matchExpressions:
                  - key: node-role.kubernetes.io/master
                    operator: Exists
      containers:
        - name: kube-vip
          image: ghcr.io/kube-vip/kube-vip:v0.9.2
          args: ["manager"]
          env:
            - name: vip_arp
              value: "true"
            - name: port
              value: "6443"
            - name: vip_subnet
              value: "32"
            - name: cp_enable
              value: "true"
            - name: cp_namespace
              value: kube-system
            - name: svc_enable
              value: "false"
            - name: vip_leaderelection
              value: "true"
            - name: vip_leaseduration
              value: "15"
            - name: vip_renewdeadline
              value: "10"
            - name: vip_retryperiod
              value: "2"
            - name: vip_nodename
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: address
              value: %q
          securityContext:
            capabilities:
              add: ["NET_ADMIN", "NET_RAW"]
`
