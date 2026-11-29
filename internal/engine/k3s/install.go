package k3s

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/mirror"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

func (e *Engine) install(ctx context.Context, host transport.Runner, spec engine.InstallSpec, args []string, token string) error {
	profile, err := mirror.Resolve(config.Mirror{
		Profile: spec.Profile, TransferMode: spec.TransferMode,
		K3sInstallURL: spec.K3sInstallURL, K3sDownloadBase: spec.K3sDownloadBase,
	})
	if err != nil {
		return err
	}

	dir, cleanup, err := remoteTemp(ctx, host)
	if err != nil {
		return err
	}
	defer cleanup()
	const configDir = "/etc/rancher/k3s/"
	if len(spec.Registries) > 0 {
		if err := uploadFile(ctx, host, dir, configDir+"registries.yaml", spec.Registries, 0600); err != nil {
			return err
		}
	}
	if token != "" {
		const tokenFile = configDir + "momos-token"
		if err := uploadFile(ctx, host, dir, tokenFile, []byte(token+"\n"), 0600); err != nil {
			return err
		}
		args = append(args, "--token-file", tokenFile)
	}

	version := spec.Version
	if version == "" {
		return fmt.Errorf("K3s version is required")
	}
	// Probe the exact script and binary that the direct installer will need.
	var assets releaseAssets
	if profile.TransferMode == mirror.Auto || profile.TransferMode == mirror.LocalUpload || spec.K3sDownloadBase != "" {
		assets, err = discoverAssets(ctx, host, profile, version)
		if err != nil {
			return err
		}
	}
	mode, err := profile.SelectSource(ctx, func(ctx context.Context) error {
		_, err := checked(ctx, host, "probe K3s sources", "curl -fsSIL --connect-timeout 5 --max-time 12 -- "+quoteArgs([]string{profile.K3sInstallURL, assets.URL(assets.Binary)}))
		return err
	})
	if err != nil {
		return err
	}
	installer := path.Join(dir, "install.sh")
	if mode == mirror.LocalUpload {
		if err := e.stageLocalAssets(ctx, host, dir, profile.K3sInstallURL, assets); err != nil {
			return err
		}
	} else {
		if _, err := checked(ctx, host, "download K3s install script", curl(profile.K3sInstallURL, installer)); err != nil {
			return err
		}
		if spec.K3sDownloadBase != "" {
			if err := stageDirectBinary(ctx, host, dir, assets); err != nil {
				return err
			}
		}
	}

	env := []string{"INSTALL_K3S_VERSION=" + version}
	if profile.Name == mirror.CN {
		env = append(env, "INSTALL_K3S_MIRROR=cn")
	}
	if mode == mirror.LocalUpload || spec.K3sDownloadBase != "" {
		env = append(env, "INSTALL_K3S_SKIP_DOWNLOAD=true")
	}
	command := "sudo -n env " + quoteArgs(env) + " sh " + quote(installer) + " " + quoteArgs(args)
	_, err = checked(ctx, host, "install K3s", command)
	return err
}

type releaseAssets struct {
	Base     string
	Binary   string
	Checksum string
	Images   string
}

func (a releaseAssets) URL(asset string) string { return a.Base + "/" + asset }

func discoverAssets(ctx context.Context, host transport.Runner, profile mirror.Profile, version string) (releaseAssets, error) {
	result, err := checked(ctx, host, "detect K3s guest architecture", "uname -m")
	if err != nil {
		return releaseAssets{}, err
	}
	var arch, binary string
	switch strings.TrimSpace(result.Stdout) {
	case "x86_64":
		arch, binary = "amd64", "k3s"
	case "aarch64", "arm64":
		arch, binary = "arm64", "k3s-arm64"
	default:
		return releaseAssets{}, fmt.Errorf("unsupported K3s guest architecture %q", strings.TrimSpace(result.Stdout))
	}
	base := strings.TrimRight(profile.K3sDownloadBase, "/")
	if base == "https://rancher-mirror.rancher.cn/k3s" {
		version = strings.ReplaceAll(version, "+", "-")
	}
	return releaseAssets{
		Base: base + "/" + url.PathEscape(version), Binary: binary, Checksum: "sha256sum-" + arch + ".txt",
		Images: "k3s-airgap-images-" + arch + ".tar.zst",
	}, nil
}

func curl(origin, destination string) string {
	return "curl -fsSL --retry 2 --connect-timeout 10 --max-time 600 -o " + quote(destination) + " -- " + quote(origin)
}

func stageDirectBinary(ctx context.Context, host transport.Runner, dir string, assets releaseAssets) error {
	for _, name := range []string{assets.Binary, assets.Checksum} {
		if _, err := checked(ctx, host, "download "+name, curl(assets.URL(name), path.Join(dir, name))); err != nil {
			return err
		}
	}
	const verify = `set -eu
cd "$1"
awk -v asset="$2" '$2 == asset || $2 == "*" asset {print; found=1} END {if (!found) exit 1}' "$3" > selected.sha256
sha256sum -c selected.sha256
`
	command := "sh -c " + quote(verify) + " sh " + quoteArgs([]string{dir, assets.Binary, assets.Checksum})
	if _, err := checked(ctx, host, "verify K3s binary", command); err != nil {
		return err
	}
	return installFile(ctx, host, path.Join(dir, assets.Binary), "/usr/local/bin/k3s", 0755)
}

func (e *Engine) stageLocalAssets(ctx context.Context, host transport.Runner, dir, installerURL string, assets releaseAssets) error {
	installer, err := mirror.Download(ctx, e.HTTPClient, installerURL)
	if err != nil {
		return fmt.Errorf("download K3s installer: %w", err)
	}
	defer os.Remove(installer)
	if err := host.UploadFile(ctx, installer, path.Join(dir, "install.sh"), 0700); err != nil {
		return fmt.Errorf("upload K3s installer: %w", err)
	}
	checksum, err := mirror.Download(ctx, e.HTTPClient, assets.URL(assets.Checksum))
	if err != nil {
		return fmt.Errorf("download K3s checksums: %w", err)
	}
	defer os.Remove(checksum)
	sums, err := readChecksums(checksum)
	if err != nil {
		return fmt.Errorf("read K3s checksums: %w", err)
	}
	for _, file := range []struct{ Name, Dst string }{
		{assets.Binary, "/usr/local/bin/k3s"},
		{assets.Images, "/var/lib/rancher/k3s/agent/images/" + assets.Images},
	} {
		if err := e.stageLocalAsset(ctx, host, dir, file.Name, file.Dst, assets, sums[file.Name]); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) stageLocalAsset(ctx context.Context, host transport.Runner, dir, name, dst string, assets releaseAssets, digest string) error {
	if digest == "" {
		return fmt.Errorf("K3s checksums are missing %s", name)
	}
	local, err := mirror.Download(ctx, e.HTTPClient, assets.URL(name))
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	defer os.Remove(local)
	if err := verifyChecksum(local, digest); err != nil {
		return fmt.Errorf("verify %s: %w", name, err)
	}
	remote := path.Join(dir, name)
	if err := host.UploadFile(ctx, local, remote, 0600); err != nil {
		return fmt.Errorf("upload %s: %w", name, err)
	}
	if name == assets.Binary {
		return installFile(ctx, host, remote, dst, 0755)
	}
	return installFile(ctx, host, remote, dst, 0644)
}

func readChecksums(filename string) (map[string]string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	sums := make(map[string]string)
	for scanner.Scan() {
		parts := strings.Fields(scanner.Text())
		if len(parts) != 2 || len(parts[0]) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(parts[0]); err != nil {
			return nil, fmt.Errorf("invalid SHA-256 for %q", parts[1])
		}
		sums[strings.TrimPrefix(parts[1], "*")] = strings.ToLower(parts[0])
	}
	return sums, scanner.Err()
}

func verifyChecksum(filename, expected string) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != expected {
		return fmt.Errorf("SHA-256 mismatch, expected %s, got %s", expected, actual)
	}
	return nil
}
