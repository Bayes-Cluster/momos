package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/engine/k3s"
	"github.com/Bayes-Cluster/momos/internal/mirror"
	"github.com/Bayes-Cluster/momos/internal/osdriver"
	"github.com/Bayes-Cluster/momos/internal/provider/proxmox"
	"github.com/Bayes-Cluster/momos/internal/transport"
	"github.com/Bayes-Cluster/momos/internal/workflow"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type OpenSession func(context.Context, *config.Cluster) (*workflow.Session, error)

func openSSH(ctx context.Context, c *config.Cluster) (*workflow.Session, error) {
	profile, err := mirror.Resolve(c.Mirror)
	if err != nil {
		return nil, err
	}
	e, err := k3s.New(c.Kubernetes.Engine)
	if err != nil {
		return nil, err
	}
	driver, err := osdriver.New(c.Provider.Proxmox.Template.OSFamily)
	if err != nil {
		return nil, err
	}
	guestKeys, err := transport.NewGuestHostKeyVerifier()
	if err != nil {
		return nil, err
	}
	ssh := c.Provider.Proxmox.SSH
	pve, err := transport.Dial(ctx, transport.SSHConfig{Host: ssh.Host, Port: ssh.Port, User: ssh.User, KeyPath: ssh.KeyPath})
	if err != nil {
		return nil, fmt.Errorf("PVE SSH: %w", err)
	}
	return &workflow.Session{Infra: proxmox.New(pve, proxmox.Options{Profile: profile, GuestHostKey: guestKeys}), Engine: e, OS: driver, PVE: pve, Profile: profile}, nil
}

func New(version string, open OpenSession) *cobra.Command {
	if open == nil {
		open = openSSH
	}
	root := &cobra.Command{Use: "momos", Short: "Manage K3s clusters on Proxmox VE over SSH", Version: version, SilenceUsage: true, SilenceErrors: true, Args: cobra.NoArgs}
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(initCommand(open))
	root.AddCommand(&cobra.Command{Use: "version", Short: "Print version information", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "momos "+version)
		return err
	}})
	root.AddCommand(configured("doctor", "Run read-only deployment checks", open, func(cmd *cobra.Command, c *config.Cluster, s *workflow.Session, _ string) error {
		return s.Doctor(cmd.Context(), c, cmd.OutOrStdout())
	}))
	var dryRun, applyYes bool
	apply := configured("apply", "Plan and reconcile the cluster", open, func(cmd *cobra.Command, c *config.Cluster, s *workflow.Session, _ string) error {
		return s.Apply(cmd.Context(), c, options(cmd), dryRun, applyYes)
	})
	apply.Flags().BoolVar(&dryRun, "dry-run", false, "Show checks and changes without writing")
	apply.Flags().BoolVarP(&applyYes, "yes", "y", false, "Confirm removal of nodes")
	root.AddCommand(apply)
	var format string
	status := configured("status", "Show VM and Kubernetes node status", open, func(cmd *cobra.Command, c *config.Cluster, s *workflow.Session, _ string) error {
		rows, err := s.Status(cmd.Context(), c)
		if err != nil {
			return err
		}
		return workflow.PrintStatus(cmd.OutOrStdout(), rows, format)
	})
	status.PreRunE = func(_ *cobra.Command, _ []string) error {
		if format != "table" && format != "json" {
			return fmt.Errorf("status output must be table or json, got %q", format)
		}
		return nil
	}
	status.Flags().StringVarP(&format, "output", "o", "table", "Output format (table or json)")
	root.AddCommand(status)
	var path, server string
	kubeconfig := configured("kubeconfig", "Export cluster credentials", open, func(cmd *cobra.Command, c *config.Cluster, s *workflow.Session, _ string) error {
		data, err := s.Kubeconfig(cmd.Context(), c, server)
		if err != nil {
			return err
		}
		return output(cmd.OutOrStdout(), path, data, false)
	})
	kubeconfig.Flags().StringVarP(&path, "output", "o", "-", "Output path (0600), or - for stdout")
	kubeconfig.Flags().StringVar(&server, "server", "", "Override API URL")
	root.AddCommand(kubeconfig)
	var listen string
	proxy := configured("proxy", "Forward the Kubernetes API through PVE SSH", open, func(cmd *cobra.Command, c *config.Cluster, s *workflow.Session, file string) error {
		err := s.Proxy(cmd.Context(), c, listen, cmd.OutOrStdout(), file)
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	})
	proxy.Flags().StringVar(&listen, "listen", "127.0.0.1:16443", "Local TCP listen address")
	root.AddCommand(proxy)
	var destroyYes, purge bool
	destroy := configured("destroy", "Drain and destroy managed VMs", open, func(cmd *cobra.Command, c *config.Cluster, s *workflow.Session, _ string) error {
		return s.Destroy(cmd.Context(), c, options(cmd), destroyYes, purge)
	})
	destroy.Flags().BoolVarP(&destroyYes, "yes", "y", false, "Confirm cluster destruction")
	destroy.Flags().BoolVar(&purge, "purge-template", false, "Also destroy the managed template and its replicas")
	root.AddCommand(destroy)
	return root
}

func configured(name, desc string, open OpenSession, run func(*cobra.Command, *config.Cluster, *workflow.Session, string) error) *cobra.Command {
	var path string
	cmd := &cobra.Command{Use: name, Short: desc, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := config.Load(path)
		if err != nil {
			if name == "doctor" {
				fmt.Fprintln(cmd.OutOrStdout(), "FAIL Configuration", err)
			}
			return err
		}
		s, err := open(cmd.Context(), c)
		if err != nil {
			if name == "doctor" {
				fmt.Fprintln(cmd.OutOrStdout(), "FAIL PVE SSH", err)
			}
			return err
		}
		defer s.Close()
		return run(cmd, c, s, path)
	}}
	cmd.Flags().StringVarP(&path, "file", "f", "cluster.yaml", "Cluster configuration")
	return cmd
}

func initCommand(open OpenSession) *cobra.Command {
	var address, key, name, profile, path string
	var opts workflow.InitOptions
	cmd := &cobra.Command{Use: "init", Short: "Discover PVE and generate cluster.yaml", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ssh, err := workflow.ParseSSH(address, key)
		if err != nil {
			return err
		}
		c := &config.Cluster{APIVersion: config.APIVersion, Kind: config.Kind, Metadata: config.Metadata{Name: name},
			Provider: config.Provider{Proxmox: config.Proxmox{SSH: ssh}}, Mirror: config.Mirror{Profile: profile}}
		c.Defaults()
		c.Nodes = []config.Node{{Name: "server-1", Role: "server", IP: "192.0.2.1"}}
		c.Defaults()
		if err := c.ValidateStatic(); err != nil {
			return err
		}
		c.Nodes = nil
		s, err := open(cmd.Context(), c)
		if err != nil {
			return err
		}
		defer s.Close()
		if err := s.Init(cmd.Context(), c, opts); err != nil {
			return err
		}
		data, err := yaml.Marshal(c)
		if err != nil {
			return err
		}
		return output(cmd.OutOrStdout(), path, data, true)
	}}
	cmd.Flags().StringVar(&address, "pve-ssh", "", "PVE SSH address (user@host[:port])")
	cmd.Flags().StringVar(&key, "key", "", "SSH private key path")
	cmd.Flags().StringVar(&name, "name", "k3s-cluster", "Cluster name")
	cmd.Flags().IntVar(&opts.Servers, "servers", 1, "Number of K3s servers")
	cmd.Flags().IntVar(&opts.Agents, "agents", 2, "Number of K3s agents")
	cmd.Flags().StringVar(&opts.Bridge, "bridge", "", "PVE bridge (auto-detect if empty)")
	cmd.Flags().StringVar(&opts.Storage, "storage", "", "PVE images storage (auto-detect if empty)")
	cmd.Flags().StringVar(&opts.StartIP, "start-ip", "", "First IPv4 address to probe")
	cmd.Flags().StringVar(&profile, "mirror", "cn", "Mirror profile (cn or default)")
	cmd.Flags().StringVarP(&path, "output", "o", "cluster.yaml", "Output path, or - for stdout")
	_ = cmd.MarkFlagRequired("pve-ssh")
	return cmd
}

func options(cmd *cobra.Command) workflow.Options {
	return workflow.Options{Out: cmd.OutOrStdout(), Confirm: func(name string) error {
		fmt.Fprintf(cmd.ErrOrStderr(), "Type %q to confirm: ", name)
		value, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if strings.TrimSpace(value) != name {
			return errors.New("cluster name did not match; aborted")
		}
		return nil
	}}
}

func output(stdout io.Writer, path string, data []byte, exclusive bool) error {
	if path == "-" || path == "" {
		_, err := stdout.Write(data)
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".momos-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	if exclusive {
		return os.Link(tmp.Name(), path)
	}
	return os.Rename(tmp.Name(), path)
}
