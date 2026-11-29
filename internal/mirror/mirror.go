// Package mirror resolves image, package and K3s download sources.
package mirror

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	CN          = "cn"
	Default     = "default"
	Auto        = "auto"
	PVEDirect   = "pve-direct"
	LocalUpload = "local-upload"

	tuna = "https://mirrors.tuna.tsinghua.edu.cn"
)

type Profile struct {
	Name            string
	TransferMode    string
	AptMirror       string
	K3sInstallURL   string
	K3sDownloadBase string
	Registries      map[string]config.Registry
}

func Resolve(settings config.Mirror) (Profile, error) {
	if err := settings.Validate(); err != nil {
		return Profile{}, err
	}
	profile := Profile{
		Name:            settings.Profile,
		TransferMode:    settings.TransferMode,
		AptMirror:       strings.TrimRight(settings.AptMirror, "/"),
		K3sInstallURL:   settings.K3sInstallURL,
		K3sDownloadBase: strings.TrimRight(settings.K3sDownloadBase, "/"),
	}
	if profile.Name == "" {
		profile.Name = CN
	}
	if profile.TransferMode == "" {
		profile.TransferMode = Auto
	}
	installURL := "https://get.k3s.io"
	downloadBase := "https://github.com/k3s-io/k3s/releases/download"
	if profile.Name == CN {
		downloadBase = "https://rancher-mirror.rancher.cn/k3s"
		installURL = downloadBase + "/k3s-install.sh"
		if settings.Registries == nil {
			settings.Registries = map[string]config.Registry{
				"docker.io":       {Endpoints: []string{"https://docker.linkos.org"}},
				"gcr.io":          {Endpoints: []string{"https://gcr.linkos.org"}},
				"ghcr.io":         {Endpoints: []string{"https://ghcr.linkos.org"}},
				"quay.io":         {Endpoints: []string{"https://quay.linkos.org"}},
				"registry.k8s.io": {Endpoints: []string{"https://k8s.linkos.org"}},
			}
		}
	}
	if profile.K3sInstallURL == "" {
		profile.K3sInstallURL = installURL
	}
	if profile.K3sDownloadBase == "" {
		profile.K3sDownloadBase = downloadBase
	}
	profile.Registries = make(map[string]config.Registry, len(settings.Registries))
	for name, registry := range settings.Registries {
		profile.Registries[name] = config.Registry{Endpoints: slices.Clone(registry.Endpoints)}
	}
	return profile, nil
}

// APTURL returns the main package archive for the guest distribution.
func (p Profile) APTURL(osID string) (string, error) {
	var upstream string
	switch osID {
	case "debian":
		upstream = "https://deb.debian.org/debian"
	case "ubuntu":
		upstream = "https://archive.ubuntu.com/ubuntu"
	default:
		return "", fmt.Errorf("no APT archive for %q", osID)
	}
	if p.AptMirror != "" {
		return p.AptMirror, nil
	}
	if p.Name == CN {
		return tuna + "/" + osID, nil
	}
	return upstream, nil
}

type Image struct {
	Volume   string
	URL      string
	Filename string
	Preset   string
}

type imagePreset struct {
	filename string
	upstream string
	cn       string
}

var presets = map[string]imagePreset{
	"debian-12": {
		filename: "debian-12-genericcloud-amd64.qcow2",
		upstream: "https://cloud.debian.org/images/cloud/bookworm/latest/",
		cn:       "https://mirrors.nju.edu.cn/debian-cdimage/cloud/bookworm/latest/",
	},
	"debian-13": {
		filename: "debian-13-genericcloud-amd64.qcow2",
		upstream: "https://cloud.debian.org/images/cloud/trixie/latest/",
		cn:       "https://mirrors.nju.edu.cn/debian-cdimage/cloud/trixie/latest/",
	},
	"ubuntu-24.04": {
		filename: "noble-server-cloudimg-amd64.img",
		upstream: "https://cloud-images.ubuntu.com/noble/current/",
		cn:       tuna + "/ubuntu-cloud-images/noble/current/",
	},
}

func (p Profile) ResolveImage(ref string) (Image, error) {
	if err := config.ValidateImageRef(ref); err != nil {
		return Image{}, err
	}
	if preset, ok := presets[ref]; ok {
		base := preset.upstream
		if p.Name == CN {
			base = preset.cn
		}
		return Image{URL: base + preset.filename, Filename: preset.filename, Preset: ref}, nil
	}
	if u, err := config.ParseHTTPURL(ref); err == nil {
		return Image{URL: ref, Filename: path.Base(u.Path)}, nil
	}
	_, filename, _ := strings.Cut(ref, ":import/")
	return Image{Volume: ref, Filename: filename}, nil
}

func (p Profile) RenderRegistries() ([]byte, error) {
	type registry struct {
		Endpoint []string `yaml:"endpoint"`
	}
	mirrors := make(map[string]registry, len(p.Registries))
	for name, entry := range p.Registries {
		mirrors[name] = registry{Endpoint: entry.Endpoints}
	}
	return yaml.Marshal(struct {
		Mirrors map[string]registry `yaml:"mirrors"`
	}{Mirrors: mirrors})
}

// SelectSource probes the remote source only in auto mode.
func (p Profile) SelectSource(ctx context.Context, probe func(context.Context) error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	switch p.TransferMode {
	case PVEDirect, LocalUpload:
		return p.TransferMode, nil
	case Auto:
		if probe == nil {
			return "", errors.New("auto transfer mode requires a remote source probe")
		}
		err := probe(ctx)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return LocalUpload, nil
		}
		return PVEDirect, nil
	default:
		return "", fmt.Errorf("unknown transfer mode %q", p.TransferMode)
	}
}
