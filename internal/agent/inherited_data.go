package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func (a *agent) inheritData(dir string, sources []string) (string, error) {
	destination := filepath.Join(dir, "data")
	if exists, err := dataDirectoryExists(destination); err != nil {
		return "AGENT_STORAGE_ERROR", err
	} else if exists {
		return "", nil
	}
	for _, id := range sources {
		sourceDir := filepath.Join(a.projects, id)
		source := filepath.Join(sourceDir, "data")
		exists, err := dataDirectoryExists(source)
		if err != nil {
			return "AGENT_STORAGE_ERROR", err
		}
		if !exists {
			continue
		}
		if code, err := a.checkInheritanceMount(sourceDir, dir); err != nil {
			return code, err
		}
		// The target deployment directory may have just been created. Persist its
		// entry before moving the only copy of the data into it.
		if err := syncDirectory(a.projects); err != nil {
			return "AGENT_STORAGE_ERROR", err
		}
		if err := os.Rename(source, destination); err != nil {
			if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EBUSY) {
				return "INHERITED_DATA_UNMOVABLE", err
			}
			return "AGENT_STORAGE_ERROR", err
		}
		if err := errors.Join(syncDirectory(dir), syncDirectory(sourceDir)); err != nil {
			return "AGENT_STORAGE_ERROR", fmt.Errorf("persist inherited data move: %w", err)
		}
		return "", nil
	}
	return "INHERITED_DATA_MISSING", fmt.Errorf("no data directory in source deployments %v", sources)
}

func dataDirectoryExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%q must be a real data directory", path)
	}
	return true, nil
}

type inheritanceMount struct {
	id         string
	point      string
	fileSystem string
	device     string
	options    string
}

// checkDataMoves reports why deployments under the state directory cannot take
// over retained data. Each move checks its own source again.
func (a *agent) checkDataMoves() error {
	id, err := a.readMountID(a.projects)
	if err != nil {
		return err
	}
	info, err := a.readMountInfo()
	if err != nil {
		return fmt.Errorf("read mount information: %w", err)
	}
	mounts, err := parseMountInfo(info)
	if err != nil {
		return err
	}
	mount, err := findMount(mounts, id)
	if err != nil {
		return err
	}
	return a.requireDurableRename(mount)
}

func (a *agent) checkInheritanceMount(source, destination string) (string, error) {
	sourceID, err := a.readMountID(source)
	if err != nil {
		return "AGENT_STORAGE_ERROR", err
	}
	destinationID, err := a.readMountID(destination)
	if err != nil {
		return "AGENT_STORAGE_ERROR", err
	}
	info, err := a.readMountInfo()
	if err != nil {
		return "AGENT_STORAGE_ERROR", fmt.Errorf("read mount information: %w", err)
	}
	mount, nested, err := deploymentMount(source, sourceID, info)
	if err != nil {
		return "AGENT_STORAGE_ERROR", err
	}
	if nested != "" {
		return "INHERITED_DATA_UNMOVABLE", fmt.Errorf("source deployment contains mount point %q", nested)
	}
	if sourceID != destinationID {
		return "INHERITED_DATA_UNMOVABLE", errors.New("source and destination deployments are on different mounts")
	}
	if err := a.requireDurableRename(mount); err != nil {
		return "INHERITED_DATA_UNMOVABLE", err
	}
	return "", nil
}

// mountinfo encodes whitespace and backslashes in paths as octal escapes.
var mountInfoEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func parseMountInfo(mountInfo []byte) ([]inheritanceMount, error) {
	var mounts []inheritanceMount
	for line := range strings.SplitSeq(strings.TrimSuffix(string(mountInfo), "\n"), "\n") {
		mountFields, superFields, foundSeparator := strings.Cut(line, " - ")
		fields := strings.SplitN(mountFields, " ", 6)
		super := strings.SplitN(superFields, " ", 3)
		if !foundSeparator || len(fields) < 6 || len(super) < 3 {
			return nil, errors.New("invalid mount information record")
		}
		mounts = append(mounts, inheritanceMount{
			id: fields[0], point: mountInfoEscapes.Replace(fields[4]),
			fileSystem: super[0], device: fields[2], options: super[2],
		})
	}
	return mounts, nil
}

func findMount(mounts []inheritanceMount, id string) (inheritanceMount, error) {
	for _, mount := range mounts {
		if mount.id == id {
			return mount, nil
		}
	}
	return inheritanceMount{}, fmt.Errorf("cannot find mount ID %s in mount information", id)
}

// deploymentMount returns the first mount point at or under dir, or else the
// mount that holds dir.
func deploymentMount(dir, mountID string, mountInfo []byte) (inheritanceMount, string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return inheritanceMount{}, "", err
	}
	mounts, err := parseMountInfo(mountInfo)
	if err != nil {
		return inheritanceMount{}, "", err
	}
	prefix := resolved + string(filepath.Separator)
	for _, mount := range mounts {
		if mount.point == resolved || strings.HasPrefix(mount.point, prefix) {
			return inheritanceMount{}, mount.point, nil
		}
	}
	mount, err := findMount(mounts, mountID)
	return mount, "", err
}

func (a *agent) requireDurableRename(mount inheritanceMount) error {
	for option := range strings.SplitSeq(mount.options, ",") {
		if option == "nobarrier" || option == "barrier=0" {
			return fmt.Errorf("filesystem %s on %s has write barriers disabled", mount.fileSystem, mount.device)
		}
	}
	switch mount.fileSystem {
	case "xfs":
		return nil
	case "ext4":
		// mountinfo may omit options that match the ext4 defaults. The ext4
		// per-device options expose the active journal mode and barrier setting.
		options, err := a.readExt4Options(mount.device)
		if err != nil {
			return fmt.Errorf("read active ext4 options for %s: %w", mount.device, err)
		}
		var journaled, barriers bool
		for option := range strings.SplitSeq(string(options), "\n") {
			switch option {
			case "noload", "norecovery", "nobarrier", "barrier=0":
				return fmt.Errorf("ext4 on %s has unsafe mount option %s", mount.device, option)
			case "data=ordered", "data=journal", "data=writeback":
				journaled = true
			case "barrier", "barrier=1":
				barriers = true
			}
		}
		if journaled && barriers {
			return nil
		}
		return fmt.Errorf("cannot verify active ext4 journaling and write barriers for %s", mount.device)
	default:
		return fmt.Errorf("filesystem %s on %s does not support verified crash-atomic directory moves", mount.fileSystem, mount.device)
	}
}

func directoryMountID(path string) (string, error) {
	dir, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", dir.Fd()))
	if err != nil {
		return "", fmt.Errorf("read mount ID for %q: %w", path, err)
	}
	for line := range strings.SplitSeq(string(info), "\n") {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			id := strings.TrimSpace(value)
			if number, err := strconv.ParseUint(id, 10, 64); err != nil || number == 0 {
				return "", fmt.Errorf("invalid mount ID for %q in fdinfo", path)
			}
			return id, nil
		}
	}
	return "", fmt.Errorf("mount ID for %q is missing from fdinfo", path)
}

func ext4MountOptions(device string) ([]byte, error) {
	blockPath, err := os.Readlink(filepath.Join("/sys/dev/block", device))
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join("/proc/fs/ext4", filepath.Base(blockPath), "options"))
}
