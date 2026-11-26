package apppackage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const configDirectory = "configs"

func configDigest(config ReleaseConfig) string {
	hash := sha256.Sum256([]byte(config.Content))
	return hex.EncodeToString(hash[:])
}

func prepareReleaseConfigs(deploymentDir string, configs map[string]ReleaseConfig, create bool) error {
	if len(configs) == 0 {
		return nil
	}
	root, err := os.OpenRoot(deploymentDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := ensureDirectory(root, configDirectory, 0o700, create); err != nil {
		return err
	}
	files, err := root.OpenRoot(configDirectory)
	if err != nil {
		return err
	}
	defer files.Close()
	for name, config := range configs {
		if err := ensureReleaseConfig(files, config, create); err != nil {
			return fmt.Errorf("release config %s: %w", name, err)
		}
	}
	return nil
}

func ensureReleaseConfig(files *os.Root, config ReleaseConfig, create bool) error {
	digest := configDigest(config)
	info, err := files.Lstat(digest)
	if errors.Is(err, os.ErrNotExist) && create {
		return writeReleaseConfig(files.Name(), digest, config.Content)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 {
		return fmt.Errorf("config source must be a read-only regular file")
	}
	file, err := files.Open(digest)
	if err != nil {
		return err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, int64(len(config.Content))+1))
	if err != nil {
		return err
	}
	if string(content) != config.Content {
		return fmt.Errorf("config source does not match the release")
	}
	return nil
}

// Each bind source is immutable and survives retries and concurrent release snapshots.
func writeReleaseConfig(dir, name, content string) error {
	file, err := os.CreateTemp(dir, ".config-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.WriteString(content); err != nil {
		return err
	}
	if err := file.Chmod(0o444); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
