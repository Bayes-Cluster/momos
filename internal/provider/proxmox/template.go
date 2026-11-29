package proxmox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/mirror"
	"github.com/Bayes-Cluster/momos/internal/provider"
)

const templateMarker = "# momos-template:v1\n"

type templateMetadata struct {
	BaseID  int
	Image   string
	Storage string
}

func templateOwned(cfg map[string]json.RawMessage) bool {
	return configFlag(cfg, "template") && tagsHave(field(cfg, "tags"), "momos", "momos-template")
}

func templateMetadataFrom(cfg map[string]json.RawMessage) (templateMetadata, bool) {
	var m templateMetadata
	desc, ok := strings.CutPrefix(field(cfg, "description"), templateMarker)
	owned := ok && json.Unmarshal([]byte(desc), &m) == nil && m.BaseID >= 100
	return m, owned
}

func (p *ProxmoxSSHProvider) templateInfo(ctx context.Context, spec provider.TemplateSpec, row resource, cfg map[string]json.RawMessage) (*provider.TemplateInfo, error) {
	if !templateOwned(cfg) {
		return nil, fmt.Errorf("template VMID %d is occupied by a non-template or unmanaged guest", row.VMID)
	}
	if meta, ok := templateMetadataFrom(cfg); ok && (meta.BaseID != spec.VMID || meta.Image != spec.Image || meta.Storage != spec.Storage) {
		return nil, fmt.Errorf("managed template %d is configured for a different image or storage", row.VMID)
	}
	conf, err := checked(ctx, p.runner, "cat /etc/pve/storage.cfg")
	if err != nil {
		return nil, err
	}
	scsi := field(cfg, "scsi0")
	disk := diskBytes(scsi)
	if disk == 0 {
		disk = row.MaxDisk
	}
	if disk == 0 {
		return nil, fmt.Errorf("template %d has no usable scsi0 capacity", row.VMID)
	}
	storage, _, _ := strings.Cut(scsi, ":")
	if storage != spec.Storage {
		return nil, fmt.Errorf("template %d uses storage %q, expected %q", row.VMID, storage, spec.Storage)
	}
	defs := storageConfig(conf)
	shared := defs[storage].Shared
	// Some backends are intrinsically shared and need no explicit shared flag.
	storages, err := p.resources(ctx, "storage")
	if err != nil {
		return nil, err
	}
	for _, st := range storages {
		if st.Storage == storage && st.Node == row.Node && st.Shared {
			shared = true
		}
	}
	return &provider.TemplateInfo{VMID: row.VMID, Node: row.Node, DiskBytes: disk, Shared: shared, Spec: spec}, nil
}

func diskBytes(scsi string) uint64 {
	for _, option := range strings.Split(scsi, ",") {
		s, ok := strings.CutPrefix(option, "size=")
		if !ok || len(s) == 0 {
			continue
		}
		var shift uint
		switch s[len(s)-1] {
		case 'K':
			shift = 10
		case 'M':
			shift = 20
		case 'G':
			shift = 30
		case 'T':
			shift = 40
		}
		if shift > 0 {
			s = s[:len(s)-1]
		}
		n, err := strconv.ParseFloat(s, 64)
		if err == nil && n > 0 {
			return uint64(n * float64(uint64(1)<<shift))
		}
	}
	return 0
}

// ProbeTemplate performs the read-only template, image and transfer checks used by doctor.
func (p *ProxmoxSSHProvider) ProbeTemplate(ctx context.Context, spec provider.TemplateSpec) (string, error) {
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.VMID != spec.VMID {
			continue
		}
		if row.Type != "qemu" {
			return "", fmt.Errorf("template VMID %d is occupied by %s", spec.VMID, row.Type)
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return "", err
		}
		if _, err := p.templateInfo(ctx, spec, row, cfg); err != nil {
			return "", err
		}
		return fmt.Sprintf("reuse template %d", row.VMID), nil
	}
	image, err := p.opts.Profile.ResolveImage(spec.Image)
	if err != nil {
		return "", err
	}
	if image.Volume != "" {
		_, err := p.imagePath(ctx, "", image.Volume)
		return image.Volume, err
	}
	if _, err := p.imageImportDir(ctx, spec.ImportStorage); err != nil {
		return "", err
	}
	mode, err := p.source(ctx, "", image.URL)
	if err != nil {
		return "", err
	}
	if mode == "local-upload" {
		if err := p.checkLocalURL(ctx, image.URL); err != nil {
			return "", err
		}
	}
	return mode + " " + image.URL, nil
}

func (p *ProxmoxSSHProvider) ProbeURL(ctx context.Context, url, mode string) error {
	if mode == "local-upload" {
		return p.checkLocalURL(ctx, url)
	}
	_, err := checked(ctx, p.runner, command("curl", "-fsSL", "--max-time", "10", "-o", "/dev/null", "--", url))
	return err
}

func (p *ProxmoxSSHProvider) checkLocalURL(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return err
	}
	client := p.opts.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	reply, err := client.Do(req)
	if err != nil {
		return err
	}
	defer reply.Body.Close()
	if reply.StatusCode < 200 || reply.StatusCode >= 300 {
		return fmt.Errorf("%s returned %s", url, reply.Status)
	}
	return nil
}

func (p *ProxmoxSSHProvider) source(ctx context.Context, node, url string) (string, error) {
	probe := func(ctx context.Context) error {
		_, err := p.onNode(ctx, node, command("curl", "-fsSIL", "--max-time", "10", "--", url))
		return err
	}
	if p.opts.Profile.TransferMode == mirror.PVEDirect {
		return mirror.PVEDirect, probe(ctx)
	}
	return p.opts.Profile.SelectSource(ctx, probe)
}

func (p *ProxmoxSSHProvider) imagePath(ctx context.Context, node, volume string) (string, error) {
	out, err := p.onNode(ctx, node, command("pvesm", "path", volume))
	if err != nil {
		return "", err
	}
	file := strings.TrimSpace(out)
	if !path.IsAbs(file) || strings.ContainsAny(file, "\r\n\x00") {
		return "", fmt.Errorf("invalid path for volume %s", volume)
	}
	_, err = p.onNode(ctx, node, command("test", "-f", file))
	return file, err
}

func (p *ProxmoxSSHProvider) prepareImage(ctx context.Context, node, base string, spec provider.TemplateSpec) (string, string, func() error, error) {
	noCleanup := func() error { return nil }
	image, err := p.opts.Profile.ResolveImage(spec.Image)
	if err != nil {
		return "", "", noCleanup, err
	}
	if image.Volume != "" {
		file, err := p.imagePath(ctx, node, image.Volume)
		if err != nil && base != "" && base != node {
			temp, tidy, copyErr := p.copyImportedImage(ctx, base, node, image.Volume)
			return temp, temp, tidy, copyErr
		}
		return image.Volume, file, noCleanup, err
	}
	mode, err := p.source(ctx, node, image.URL)
	if err != nil {
		return "", "", noCleanup, err
	}
	// Stage downloads under a unique name, then atomically publish the volume.
	dir, err := p.imageImportDir(ctx, spec.ImportStorage)
	if err != nil {
		return "", "", noCleanup, err
	}
	hash := sha256.Sum256([]byte(image.URL))
	filename := fmt.Sprintf("momos-%x-%s", hash[:8], image.Filename)
	dest := path.Join(dir, filename)
	volume := spec.ImportStorage + ":import/" + filename
	if _, err := p.onNode(ctx, node, command("mkdir", "-p", "--", dir)); err != nil {
		return "", "", noCleanup, err
	}
	staged, err := p.onNode(ctx, node, command("mktemp", path.Join(dir, ".momos-XXXXXXXX")))
	staged = strings.TrimSpace(staged)
	if err != nil || !strings.HasPrefix(staged, dir+"/.momos-") || strings.ContainsAny(staged, "\r\n\x00") {
		return "", "", noCleanup, errors.Join(errors.New("cannot stage cloud image"), err)
	}
	cleanup := func() error { return p.cleanup(ctx, node, "rm", "-f", "--", staged) }
	if mode == "pve-direct" {
		_, err = p.onNode(ctx, node, command("curl", "-fSL", "--retry", "2", "--connect-timeout", "10", "-o", staged, "--", image.URL))
		if err != nil && p.opts.Profile.TransferMode == "auto" && ctx.Err() == nil {
			mode = "local-upload"
		}
	}
	if mode == "local-upload" {
		err = p.localUpload(ctx, node, staged, image.URL)
	}
	if err == nil {
		_, err = p.onNode(ctx, node, command("mv", "-n", "--", staged, dest))
	}
	if err = errors.Join(err, cleanup()); err != nil {
		return "", "", noCleanup, err
	}
	return volume, dest, noCleanup, nil
}

func (p *ProxmoxSSHProvider) imageImportDir(ctx context.Context, storage string) (string, error) {
	conf, err := checked(ctx, p.runner, "cat /etc/pve/storage.cfg")
	if err != nil {
		return "", err
	}
	st := storageConfig(conf)[storage]
	if st.Type != "dir" || !path.IsAbs(st.Path) || !slices.Contains(st.Content, "import") {
		return "", fmt.Errorf("storage %s must be a dir supporting import", storage)
	}
	directory := st.ImportPath
	if directory == "" {
		directory = "import"
	}
	return path.Join(st.Path, directory), nil
}

func (p *ProxmoxSSHProvider) localUpload(ctx context.Context, node, dest, url string) error {
	file, err := mirror.Download(ctx, p.opts.HTTPClient, url)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	entry, err := p.entryNode(ctx)
	if err != nil {
		return err
	}
	if node == entry {
		return p.runner.UploadFile(ctx, file, dest, 0600)
	}
	temp, err := p.tempImage(ctx, "")
	if err != nil {
		return err
	}
	err = p.runner.UploadFile(ctx, file, temp, 0600)
	if err == nil {
		_, err = checked(ctx, p.runner, command("scp", "-q", "-B", "--", temp, node+":"+dest))
	}
	return errors.Join(err, p.cleanup(ctx, "", "rm", "-f", "--", temp))
}

var imageTempName = regexp.MustCompile(`^/tmp/momos-image-[A-Za-z0-9]+\.qcow2$`)

func (p *ProxmoxSSHProvider) tempImage(ctx context.Context, node string) (string, error) {
	temp, err := p.onNode(ctx, node, "mktemp /tmp/momos-image-XXXXXXXX.qcow2")
	if err != nil {
		return "", err
	}
	temp = strings.TrimSpace(temp)
	if !imageTempName.MatchString(temp) {
		return "", errors.New("invalid staged image path")
	}
	return temp, nil
}

func (p *ProxmoxSSHProvider) copyImportedImage(ctx context.Context, from, to, volume string) (string, func() error, error) {
	file, err := p.imagePath(ctx, from, volume)
	if err != nil {
		return "", func() error { return nil }, err
	}
	temp, err := p.tempImage(ctx, to)
	if err != nil {
		return "", func() error { return nil }, err
	}
	tidy := func() error { return p.cleanup(ctx, to, "rm", "-f", "--", temp) }
	_, err = p.onNode(ctx, from, command("scp", "-q", "-B", "--", file, to+":"+temp))
	return temp, tidy, err
}

func (p *ProxmoxSSHProvider) EnsureTemplate(ctx context.Context, spec provider.TemplateSpec) (*provider.TemplateInfo, error) {
	p.templateMu.Lock()
	defer p.templateMu.Unlock()
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.VMID != spec.VMID {
			continue
		}
		if row.Type != "qemu" {
			return nil, fmt.Errorf("template VMID %d is occupied by %s", spec.VMID, row.Type)
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return nil, err
		}
		return p.templateInfo(ctx, spec, row, cfg)
	}
	entry, err := p.entryNode(ctx)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.ids[spec.VMID] = true
	p.mu.Unlock()
	return p.createTemplate(ctx, spec, spec.VMID, entry, "")
}

func (p *ProxmoxSSHProvider) ensureReplica(ctx context.Context, primary provider.TemplateInfo, node string) (*provider.TemplateInfo, error) {
	p.templateMu.Lock()
	defer p.templateMu.Unlock()
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Type != "qemu" || row.Node != node || !tagsHave(row.Tags, "momos", "momos-template") {
			continue
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return nil, err
		}
		if meta, ok := templateMetadataFrom(cfg); ok && meta.BaseID == primary.Spec.VMID {
			return p.templateInfo(ctx, primary.Spec, row, cfg)
		}
	}
	id, err := p.reserve(rows, 999999999, 99, -1)
	if err != nil {
		return nil, err
	}
	return p.createTemplate(ctx, primary.Spec, id, node, primary.Node)
}

func (p *ProxmoxSSHProvider) createTemplate(ctx context.Context, spec provider.TemplateSpec, id int, node, base string) (info *provider.TemplateInfo, err error) {
	image, file, tidy, err := p.prepareImage(ctx, node, base, spec)
	defer func() { err = errors.Join(err, tidy()) }()
	if err != nil {
		return nil, err
	}
	sid := number(id)
	meta, err := json.Marshal(templateMetadata{BaseID: spec.VMID, Image: spec.Image, Storage: spec.Storage})
	if err != nil {
		return nil, err
	}
	description := templateMarker + string(meta)
	run := func(args ...string) (string, error) { return p.onNode(ctx, node, command(args...)) }
	if _, err := run("qm", "create", sid, "--name", "momos-tpl-"+spec.OSFamily, "--memory", "2048", "--cores", "2", "--net0", "virtio,bridge="+spec.Bridge, "--scsihw", "virtio-scsi-single", "--ostype", "l26", "--agent", "enabled=1", "--tags", "momos;momos-template", "--description", description); err != nil {
		return nil, err
	}
	row := resource{VMID: id, Type: "qemu", Node: node}
	defer func() {
		if err == nil {
			return
		}
		cfg, ownershipErr := p.vmConfig(context.WithoutCancel(ctx), row)
		if ownershipErr == nil && field(cfg, "description") == description && tagsHave(field(cfg, "tags"), "momos", "momos-template") && !configFlag(cfg, "template") {
			ownershipErr = p.cleanup(ctx, node, "qm", "destroy", sid, "--purge", "1")
		}
		err = errors.Join(err, ownershipErr)
	}()
	if _, directErr := run("qm", "set", sid, "--scsi0", spec.Storage+":0,import-from="+image+",discard=on,ssd=1"); directErr != nil {
		if _, err := run("qm", "importdisk", sid, file, spec.Storage); err != nil {
			return nil, errors.Join(directErr, err)
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return nil, err
		}
		var keys []string
		for key := range cfg {
			if strings.HasPrefix(key, "unused") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		var disk string
		for _, key := range keys {
			value, _, _ := strings.Cut(field(cfg, key), ",")
			if strings.HasPrefix(value, spec.Storage+":") {
				disk = value
				break
			}
		}
		if disk == "" {
			return nil, errors.New("qm importdisk did not report an unused disk")
		}
		if _, err := run("qm", "set", sid, "--scsi0", disk+",discard=on,ssd=1"); err != nil {
			return nil, err
		}
	}
	if _, err := run("qm", "set", sid, "--ide2", spec.Storage+":cloudinit", "--boot", "order=scsi0", "--serial0", "socket", "--vga", "serial0"); err != nil {
		return nil, err
	}
	if _, err := run("qm", "template", sid); err != nil {
		return nil, err
	}
	cfg, err := p.vmConfig(ctx, row)
	if err != nil {
		return nil, err
	}
	return p.templateInfo(ctx, spec, row, cfg)
}

func (p *ProxmoxSSHProvider) DeleteTemplate(ctx context.Context, templateID int) error {
	p.templateMu.Lock()
	defer p.templateMu.Unlock()
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return err
	}
	var targets []resource
	for _, row := range rows {
		if row.VMID != templateID && (row.Type != "qemu" || !tagsHave(row.Tags, "momos", "momos-template")) {
			continue
		}
		if row.VMID == templateID && row.Type != "qemu" {
			return fmt.Errorf("refusing to delete non-QEMU guest %d", templateID)
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return err
		}
		meta, ok := templateMetadataFrom(cfg)
		if row.VMID == templateID && (!templateOwned(cfg) || ok && meta.BaseID != templateID) {
			return fmt.Errorf("refusing to delete unmanaged template %d", templateID)
		}
		if templateOwned(cfg) && (row.VMID == templateID || ok && meta.BaseID == templateID) {
			targets = append(targets, row)
		}
	}
	for _, row := range targets {
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return err
		}
		meta, ok := templateMetadataFrom(cfg)
		if !templateOwned(cfg) || row.VMID != templateID && !ok || ok && meta.BaseID != templateID {
			return fmt.Errorf("refusing to delete template %d with changed ownership", row.VMID)
		}
		if _, err := p.onNode(ctx, row.Node, command("qm", "destroy", number(row.VMID), "--purge", "1")); err != nil {
			return err
		}
	}
	return nil
}
