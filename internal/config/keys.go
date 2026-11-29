package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

func ExpandHome(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return "", fmt.Errorf("unsupported home-relative path %q", path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(path, "~"), "/")), nil
}

func PublicKeys(paths []string) ([]byte, error) {
	if len(paths) == 0 {
		return nil, errors.New("kubernetes.nodeDefaults.sshAuthorizedKeys requires at least one public key file")
	}
	var keys bytes.Buffer
	for _, path := range paths {
		expanded, err := ExpandHome(path)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(expanded)
		if err != nil {
			return nil, fmt.Errorf("read SSH public key %q: %w", path, err)
		}
		found := false
		for i, line := range bytes.Split(data, []byte{'\n'}) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 || line[0] == '#' {
				continue
			}
			if _, _, _, _, err := ssh.ParseAuthorizedKey(line); err != nil {
				return nil, fmt.Errorf("invalid SSH public key in %q at line %d: %w", path, i+1, err)
			}
			keys.Write(line)
			keys.WriteByte('\n')
			found = true
		}
		if !found {
			return nil, fmt.Errorf("no SSH public keys in %q", path)
		}
	}
	return keys.Bytes(), nil
}
