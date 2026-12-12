package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

var escapeMountInfo = strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`)

func mountInfoFixture(mounts ...string) func() ([]byte, error) {
	var info strings.Builder
	for i, mount := range mounts {
		fmt.Fprintf(&info, "%d 99 8:1 / %s rw,relatime - xfs /dev/test rw\n", 100+i, escapeMountInfo.Replace(mount))
	}
	return func() ([]byte, error) { return []byte(info.String()), nil }
}

func inheritanceAgent(t *testing.T) (*agent, *testDocker, model.Task) {
	t.Helper()
	a, docker, task := testAgent(t)
	a.readMountInfo = mountInfoFixture("/")
	a.readMountID = func(string) (string, error) { return "100", nil }
	return a, docker, task
}

func writeStoredFile(t *testing.T, dir, storageID string) string {
	t.Helper()
	data := filepath.Join(dir, "data", storageID)
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(data, "sentinel")
	if err := os.WriteFile(file, []byte(storageID), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func requireStoredFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); string(got) != want || err != nil {
		t.Fatalf("read %s = %q, %v; want %q", path, got, err, want)
	}
}

func requireMissingPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should be absent: %v", path, err)
	}
}

func TestInstallInheritsDataBeforeMaterializing(t *testing.T) {
	for _, tc := range []struct {
		name       string
		holder     string
		firstEmpty bool
	}{
		{name: "direct source", holder: "dep_direct"},
		{name: "direct source without data", holder: "dep_earlier", firstEmpty: true},
		{name: "missing direct deployment directory", holder: "dep_earlier"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, docker, task := inheritanceAgent(t)
			task.InheritDeploymentIDs = []string{"dep_direct", "dep_earlier"}
			if tc.firstEmpty {
				if err := os.Mkdir(filepath.Join(a.projects, "dep_direct"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			source := filepath.Join(a.projects, tc.holder)
			writeStoredFile(t, source, "data")
			writeStoredFile(t, source, "old-only")
			task.Plan.Storage = append(task.Plan.Storage, apppackage.Storage{ID: "new-only", Type: "directory", MountPath: "/new"})
			service := task.Plan.Compose.Services["web"]
			service.Mounts = append(service.Mounts, apppackage.Mount{StorageID: "new-only", Target: "/new"})
			task.Plan.Compose.Services["web"] = service
			if result := runTask(t, a, task); !result.Success {
				t.Fatalf("install = %+v", result)
			}
			dir := filepath.Join(a.projects, task.Deployment.ID)
			requireStoredFile(t, filepath.Join(dir, "data", "data", "sentinel"), "data")
			requireStoredFile(t, filepath.Join(dir, "data", "old-only", "sentinel"), "old-only")
			if entries, err := os.ReadDir(filepath.Join(dir, "data", "new-only")); err != nil || len(entries) != 0 {
				t.Fatalf("new storage should be empty: %v, %v", entries, err)
			}
			requireMissingPath(t, filepath.Join(source, "data"))
			commandCount := len(docker.commands)
			if result := runTask(t, a, task); !result.Success || len(docker.commands) != commandCount {
				t.Fatalf("replayed install = %+v, commands %v", result, docker.commands)
			}
		})
	}
}

func TestInheritedDataAlreadyInDestination(t *testing.T) {
	a, _, task := inheritanceAgent(t)
	a.readMountInfo = func() ([]byte, error) {
		t.Fatal("existing target data should skip source mount checks")
		return nil, nil
	}
	task.InheritDeploymentIDs = []string{"dep_old"}
	target := writeStoredFile(t, filepath.Join(a.projects, task.Deployment.ID), "data")
	if result := runTask(t, a, task); !result.Success {
		t.Fatalf("install = %+v", result)
	}
	requireStoredFile(t, target, "data")
}

func TestStartRetriesInheritedDataAfterFailedInstall(t *testing.T) {
	a, docker, task := inheritanceAgent(t)
	task.InheritDeploymentIDs = []string{"dep_direct", "dep_earlier"}
	dir := filepath.Join(a.projects, task.Deployment.ID)
	if result := runTask(t, a, task); result.ErrorCode != "INHERITED_DATA_MISSING" || result.Failure != nil || len(docker.commands) != 0 {
		t.Fatalf("install = %+v, commands = %v", result, docker.commands)
	}
	requireMissingPath(t, filepath.Join(dir, "data"))
	requireMissingPath(t, composePath(dir, task.Deployment.Generation))
	writeStoredFile(t, filepath.Join(a.projects, "dep_earlier"), "data")
	task.OperationID, task.Type, task.Deployment.Generation = "op_start", "start", 2
	if result := runTask(t, a, task); !result.Success {
		t.Fatalf("start = %+v", result)
	}
	requireStoredFile(t, filepath.Join(dir, "data", "data", "sentinel"), "data")
	requireMissingPath(t, filepath.Join(a.projects, "dep_earlier", "data"))
	// A second Start uses the moved data and needs no mount information.
	a.readMountInfo = func() ([]byte, error) { return nil, errors.New("mount information unavailable") }
	task.OperationID, task.Deployment.Generation = "op_start_again", 3
	if result := runTask(t, a, task); !result.Success {
		t.Fatalf("second start = %+v", result)
	}
	requireStoredFile(t, filepath.Join(dir, "data", "data", "sentinel"), "data")
}

func TestUninstallAfterFailedInheritanceLeavesEarlierDataAvailable(t *testing.T) {
	a, _, task := inheritanceAgent(t)
	source := filepath.Join(a.projects, "dep_old")
	writeStoredFile(t, source, "data")
	a.readMountInfo = func() ([]byte, error) { return nil, errors.New("mount information unavailable") }
	task.InheritDeploymentIDs = []string{"dep_old"}
	if result := runTask(t, a, task); result.ErrorCode != "AGENT_STORAGE_ERROR" || result.Failure != nil {
		t.Fatalf("install = %+v", result)
	}
	dir := filepath.Join(a.projects, task.Deployment.ID)
	requireMissingPath(t, composePath(dir, 1))
	requireStoredFile(t, filepath.Join(source, "data", "data", "sentinel"), "data")
	uninstall := task
	uninstall.OperationID, uninstall.Type, uninstall.DesiredState, uninstall.Deployment.Generation = "op_remove", "uninstall", "uninstalled", 2
	uninstall.InheritDeploymentIDs = nil
	uninstall.Plan = apppackage.Plan{Compose: apppackage.Composition{Services: map[string]apppackage.Service{
		"web": {Image: "example/app:v1.0.0", Restart: "unless-stopped"},
	}}}
	if result := runTask(t, a, uninstall); !result.Success {
		t.Fatalf("uninstall = %+v", result)
	}
	requireMissingPath(t, filepath.Join(dir, "data"))
	a.readMountInfo = mountInfoFixture("/")
	task.OperationID, task.Deployment.ID, task.Deployment.InstanceID, task.Deployment.ComposeProject = "op_successor", "dep_successor", "successor", "dy-successor"
	task.InheritDeploymentIDs = []string{uninstall.Deployment.ID, "dep_old"}
	if result := runTask(t, a, task); !result.Success {
		t.Fatalf("successor = %+v", result)
	}
	requireStoredFile(t, filepath.Join(a.projects, task.Deployment.ID, "data", "data", "sentinel"), "data")
	requireMissingPath(t, filepath.Join(source, "data"))
}

func TestInheritedDataRejectsMountedSource(t *testing.T) {
	for _, nested := range []string{".", "data", "data/data", "data/data/deeper/leaf"} {
		t.Run(nested, func(t *testing.T) {
			a, docker, task := inheritanceAgent(t)
			source := filepath.Join(a.projects, "dep_source")
			stored := writeStoredFile(t, source, "data")
			resolved, err := filepath.EvalSymlinks(source)
			if err != nil {
				t.Fatal(err)
			}
			a.readMountInfo = mountInfoFixture(filepath.Dir(resolved), filepath.Join(resolved, nested))
			task.InheritDeploymentIDs = []string{"dep_source"}
			result := runTask(t, a, task)
			if result.ErrorCode != "INHERITED_DATA_UNMOVABLE" || result.Failure != nil || len(docker.commands) != 0 {
				t.Fatalf("install = %+v, commands = %v", result, docker.commands)
			}
			requireStoredFile(t, stored, "data")
			dir := filepath.Join(a.projects, task.Deployment.ID)
			requireMissingPath(t, filepath.Join(dir, "data"))
			requireMissingPath(t, composePath(dir, 1))
		})
	}
}

func TestInheritedDataRejectsSymlinkedSourceDeployment(t *testing.T) {
	a, docker, task := inheritanceAgent(t)
	task.InheritDeploymentIDs = []string{"dep_source"}
	unrelated := filepath.Join(a.projects, "dep_unrelated")
	stored := writeStoredFile(t, unrelated, "data")
	if err := os.Symlink(unrelated, filepath.Join(a.projects, "dep_source")); err != nil {
		t.Fatal(err)
	}
	if result := runTask(t, a, task); result.ErrorCode != "AGENT_STORAGE_ERROR" || len(docker.commands) != 0 {
		t.Fatalf("install = %+v, commands = %v", result, docker.commands)
	}
	requireStoredFile(t, stored, "data")
	requireMissingPath(t, filepath.Join(a.projects, task.Deployment.ID, "data"))
}

func TestInheritedDataRejectsMountUnderDestination(t *testing.T) {
	a, docker, task := inheritanceAgent(t)
	task.InheritDeploymentIDs = []string{"dep_source"}
	stored := writeStoredFile(t, filepath.Join(a.projects, "dep_source"), "data")
	destination := filepath.Join(a.projects, task.Deployment.ID)
	nested := filepath.Join(destination, "existing", "mount")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(nested)
	if err != nil {
		t.Fatal(err)
	}
	a.readMountInfo = mountInfoFixture("/", resolved)
	if result := runTask(t, a, task); result.ErrorCode != "INHERITED_DATA_UNMOVABLE" || len(docker.commands) != 0 {
		t.Fatalf("install = %+v, commands = %v", result, docker.commands)
	}
	requireStoredFile(t, stored, "data")
	requireMissingPath(t, filepath.Join(destination, "data"))
}

func TestNestedDeploymentMountResolvesPathAndDecodesMountInfo(t *testing.T) {
	root := t.TempDir()
	actual := filepath.Join(root, "has space", "dep_source")
	if err := os.MkdirAll(actual, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Dir(actual), alias); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(actual)
	if err != nil {
		t.Fatal(err)
	}
	point := filepath.Join(resolved, "data", "contains\u00a0unicode\tand\nbackslash\\040")
	ancestor := filepath.Dir(resolved)
	sibling := resolved + "-sibling"
	mountInfo, _ := mountInfoFixture(ancestor, sibling, point)()
	mounts, err := parseMountInfo(mountInfo)
	if err != nil {
		t.Fatal(err)
	}
	if mount, err := nestedDeploymentMount(filepath.Join(alias, "dep_source"), mounts); mount != point || err != nil {
		t.Fatalf("mount = %q, %v; want %q", mount, err, point)
	}
	if mount, err := nestedDeploymentMount(filepath.Join(alias, "dep_source"), mounts[:2]); mount != "" || err != nil {
		t.Fatalf("ancestor and sibling mounts blocked inheritance: %q, %v", mount, err)
	}
}

func TestInheritedDataRequiresCrashAtomicMove(t *testing.T) {
	for _, tc := range []struct {
		name, fileSystem, mountOptions, ext4Options string
		readOnlyMount, readOnlyFileSystem           bool
		optionsUnavailable                          bool
		allowed                                     bool
	}{
		{name: "ext2", fileSystem: "ext2"},
		{name: "ext4 default journal mode", fileSystem: "ext4", ext4Options: "barrier\ndata=ordered\n", allowed: true},
		{name: "ext4 legacy barrier output", fileSystem: "ext4", ext4Options: "barrier=1\ndata=journal\n", allowed: true},
		{name: "ext4 metadata-only journal", fileSystem: "ext4", ext4Options: "barrier\ndata=writeback\n", allowed: true},
		{name: "ext4 without journal", fileSystem: "ext4", ext4Options: "barrier\n"},
		{name: "ext4 without barriers", fileSystem: "ext4", ext4Options: "data=ordered\nnobarrier\n"},
		{name: "ext4 without positive barrier evidence", fileSystem: "ext4", ext4Options: "data=ordered\n"},
		{name: "ext4 missing live options", fileSystem: "ext4", mountOptions: ",data=ordered", optionsUnavailable: true},
		{name: "xfs", fileSystem: "xfs", allowed: true},
		{name: "xfs without barriers", fileSystem: "xfs", mountOptions: ",nobarrier"},
		{name: "xfs on a read-only bind mount", fileSystem: "xfs", readOnlyMount: true},
		{name: "read-only xfs filesystem", fileSystem: "xfs", readOnlyFileSystem: true},
		{name: "unverified btrfs profile", fileSystem: "btrfs"},
		{name: "unverified overlay", fileSystem: "overlay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, docker, task := inheritanceAgent(t)
			a.readMountInfo = func() ([]byte, error) {
				access, fsAccess := "rw", "rw"
				if tc.readOnlyMount {
					access = "ro"
				}
				if tc.readOnlyFileSystem {
					fsAccess = "ro"
				}
				return fmt.Appendf(nil, "100 99 8:1 / / %s,relatime shared:12 - %s /dev/test %s%s\n",
					access, tc.fileSystem, fsAccess, tc.mountOptions), nil
			}
			a.readExt4Options = func(device string) ([]byte, error) {
				if device != "8:1" || tc.fileSystem != "ext4" {
					t.Fatalf("unexpected ext4 options lookup on %s device %s", tc.fileSystem, device)
				}
				if tc.optionsUnavailable {
					return nil, os.ErrNotExist
				}
				return []byte(tc.ext4Options), nil
			}
			task.InheritDeploymentIDs = []string{"dep_source"}
			source := filepath.Join(a.projects, "dep_source")
			stored := writeStoredFile(t, source, "data")
			dir := filepath.Join(a.projects, task.Deployment.ID)
			result := runTask(t, a, task)
			if tc.allowed {
				if !result.Success {
					t.Fatalf("install = %+v", result)
				}
				requireStoredFile(t, filepath.Join(dir, "data", "data", "sentinel"), "data")
				requireMissingPath(t, filepath.Join(source, "data"))
				return
			}
			if result.ErrorCode != "INHERITED_DATA_UNMOVABLE" || len(docker.commands) != 0 {
				t.Fatalf("install = %+v, commands = %v", result, docker.commands)
			}
			requireStoredFile(t, stored, "data")
			requireMissingPath(t, filepath.Join(dir, "data"))
			requireMissingPath(t, composePath(dir, task.Deployment.Generation))
		})
	}
}

func TestInheritedDataUsesMountIDs(t *testing.T) {
	for _, tc := range []struct {
		name, sourceID, targetID, wantCode string
		safeOnTop                          bool
	}{
		{name: "unsafe mount over safe mount", sourceID: "200", targetID: "200", wantCode: "INHERITED_DATA_UNMOVABLE"},
		{name: "safe top mount hides unsafe ancestor", sourceID: "100", targetID: "100", safeOnTop: true},
		{name: "same device bind mounts", sourceID: "100", targetID: "201", wantCode: "INHERITED_DATA_UNMOVABLE", safeOnTop: true},
		{name: "mount ID removed from mountinfo", sourceID: "202", targetID: "202", wantCode: "AGENT_STORAGE_ERROR"},
		{name: "fdinfo unavailable", wantCode: "AGENT_STORAGE_ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, docker, task := inheritanceAgent(t)
			dir := filepath.Join(a.projects, task.Deployment.ID)
			resolved, err := filepath.EvalSymlinks(a.projects)
			if err != nil {
				t.Fatal(err)
			}
			a.readMountInfo = func() ([]byte, error) {
				point := escapeMountInfo.Replace(resolved)
				if tc.safeOnTop {
					info := fmt.Appendf(nil, "200 99 8:2 / %s rw - ext2 /dev/other rw\n100 200 8:1 / %s rw - xfs /dev/test rw\n", point, point)
					if tc.targetID == "201" {
						target := escapeMountInfo.Replace(filepath.Join(resolved, task.Deployment.ID))
						info = fmt.Appendf(info, "201 100 8:1 /bind %s rw - xfs /dev/test rw\n", target)
					}
					return info, nil
				}
				return fmt.Appendf(nil, "200 100 8:2 / %s rw - ext2 /dev/other rw\n100 99 8:1 / %s rw - xfs /dev/test rw\n", point, point), nil
			}
			a.readMountID = func(path string) (string, error) {
				if tc.sourceID == "" {
					return "", os.ErrNotExist
				}
				if path == dir {
					return tc.targetID, nil
				}
				return tc.sourceID, nil
			}
			task.InheritDeploymentIDs = []string{"dep_source"}
			source := filepath.Join(a.projects, "dep_source")
			stored := writeStoredFile(t, source, "data")
			result := runTask(t, a, task)
			if tc.wantCode == "" {
				if !result.Success {
					t.Fatalf("install = %+v", result)
				}
				requireStoredFile(t, filepath.Join(dir, "data", "data", "sentinel"), "data")
				requireMissingPath(t, filepath.Join(source, "data"))
				return
			}
			if result.ErrorCode != tc.wantCode || len(docker.commands) != 0 {
				t.Fatalf("install = %+v, commands = %v, want %s", result, docker.commands, tc.wantCode)
			}
			requireStoredFile(t, stored, "data")
			requireMissingPath(t, filepath.Join(dir, "data"))
			requireMissingPath(t, composePath(dir, task.Deployment.Generation))
		})
	}
}

func TestInheritedTaskRejectsInvalidSourceDeploymentID(t *testing.T) {
	a, docker, task := testAgent(t)
	task.InheritDeploymentIDs = []string{"dep_valid", "../outside"}
	if result := runTask(t, a, task); result.ErrorCode != "INVALID_TASK" || len(docker.commands) != 0 {
		t.Fatalf("invalid task = %+v, commands = %v", result, docker.commands)
	}
	requireMissingPath(t, filepath.Join(a.projects, task.Deployment.ID))
}

func TestStoppingInheritingDeploymentDoesNotNeedItsData(t *testing.T) {
	a, docker, task := inheritanceAgent(t)
	writeStoredFile(t, filepath.Join(a.projects, "dep_source"), "data")
	task.InheritDeploymentIDs = []string{"dep_source"}
	if result := runTask(t, a, task); !result.Success {
		t.Fatalf("install = %+v", result)
	}
	if err := os.RemoveAll(filepath.Join(a.projects, task.Deployment.ID, "data")); err != nil {
		t.Fatal(err)
	}
	docker.commands = nil
	stop := task
	stop.OperationID, stop.Type, stop.DesiredState, stop.Deployment.Generation = "op_stop", "stop", "stopped", 2
	if result := runTask(t, a, stop); !result.Success || !slices.Contains(docker.commands, "stop") {
		t.Fatalf("stop = %+v, commands = %v", result, docker.commands)
	}
	// Applying configuration would create empty directories in place of the data.
	apply := task
	apply.OperationID, apply.Type, apply.Deployment.Generation = "op_apply", "apply_config", 3
	if result := runTask(t, a, apply); result.ErrorCode != "INHERITED_DATA_MISSING" {
		t.Fatalf("apply_config = %+v", result)
	}
}

func TestConfigFileFailureDoesNotForgetInheritedStorage(t *testing.T) {
	a, docker, task := inheritanceAgent(t)
	task.InheritDeploymentIDs = []string{"dep_old"}
	writeStoredFile(t, filepath.Join(a.projects, "dep_old"), "data")
	dir := filepath.Join(a.projects, task.Deployment.ID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	task.Plan.Compose.Configs = map[string]apppackage.ReleaseConfig{"file": {Content: "sample"}}
	web := task.Plan.Compose.Services["web"]
	web.Configs = []apppackage.ConfigMount{{Source: "file", Target: "/config"}}
	task.Plan.Compose.Services["web"] = web
	configs := filepath.Join(dir, "configs")
	if err := os.WriteFile(configs, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if result := runTask(t, a, task); result.ErrorCode != "AGENT_STORAGE_ERROR" {
		t.Fatalf("expected release config error, got %q", result.ErrorCode)
	}
	storage := filepath.Join(dir, "data", "data")
	aside := filepath.Join(dir, "aside")
	requireStoredFile(t, filepath.Join(storage, "sentinel"), "data")
	if err := os.Rename(configs, configs+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(storage, aside); err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(a.store.root)
	if err != nil {
		t.Fatal(err)
	}
	a.store = j
	task.OperationID, task.Type, task.Deployment.Generation = "op_start", "start", 2
	if result := runTask(t, a, task); result.ErrorCode != "AGENT_STORAGE_ERROR" || len(docker.commands) != 0 {
		t.Fatalf("missing inherited data: code=%q commands=%v", result.ErrorCode, docker.commands)
	}
	requireMissingPath(t, storage)
	if err := os.Rename(aside, storage); err != nil {
		t.Fatal(err)
	}
	task.OperationID, task.Deployment.Generation = "op_retry", 3
	if !runTask(t, a, task).Success {
		t.Fatal("restored storage did not allow retry")
	}
	requireStoredFile(t, filepath.Join(storage, "sentinel"), "data")
}

func TestConfigRequiresPreviouslyMaterializedData(t *testing.T) {
	for _, tc := range []struct {
		name        string
		inherit     bool
		stop        bool
		missingRoot bool
	}{
		{name: "running with inherited storage", inherit: true},
		{name: "stopped with inherited storage", inherit: true, stop: true},
		{name: "running with local storage", missingRoot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, docker, task := inheritanceAgent(t)
			dir := filepath.Join(a.projects, task.Deployment.ID)
			if tc.inherit {
				writeStoredFile(t, filepath.Join(a.projects, "dep_source"), "data")
				task.InheritDeploymentIDs = []string{"dep_source"}
			}
			if result := runTask(t, a, task); !result.Success {
				t.Fatalf("install = %+v", result)
			}
			if !tc.inherit {
				writeStoredFile(t, dir, "data")
			}
			if tc.stop {
				task.OperationID, task.Type, task.DesiredState = "op_stop", "stop", "stopped"
				task.Deployment.Generation++
				if result := runTask(t, a, task); !result.Success {
					t.Fatalf("stop = %+v", result)
				}
			}
			storage := filepath.Join(dir, "data", "data")
			unavailable := storage
			if tc.missingRoot {
				unavailable = filepath.Dir(storage)
			}
			aside := filepath.Join(a.projects, "unavailable")
			if err := os.Rename(unavailable, aside); err != nil {
				t.Fatal(err)
			}
			docker.commands = nil
			task.OperationID, task.Type = "op_config", "apply_config"
			task.Deployment.Generation++
			result := runTask(t, a, task)
			if result.ErrorCode != "AGENT_STORAGE_ERROR" || len(docker.commands) != 0 {
				t.Fatalf("config with missing storage: success=%t code=%q commands=%v", result.Success, result.ErrorCode, docker.commands)
			}
			requireMissingPath(t, unavailable)
			requireMissingPath(t, composePath(dir, task.Deployment.Generation))
			if err := os.Rename(aside, unavailable); err != nil {
				t.Fatal(err)
			}
			task.OperationID = "op_retry"
			task.Deployment.Generation++
			if result := runTask(t, a, task); !result.Success || result.Report.State != task.DesiredState {
				t.Fatalf("retry after storage recovery = %+v", result)
			}
			requireStoredFile(t, filepath.Join(storage, "sentinel"), "data")
		})
	}
}

func TestHeartbeatReportsDataInheritanceOnlyWhereDataCanMove(t *testing.T) {
	for _, tc := range []struct {
		name, fileSystem, options string
		want                      bool
	}{
		{name: "writable xfs", fileSystem: "xfs", options: "rw", want: true},
		{name: "read-only xfs mount", fileSystem: "xfs", options: "ro"},
		{name: "btrfs", fileSystem: "btrfs", options: "rw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := inheritanceAgent(t)
			resolved, err := filepath.EvalSymlinks(a.projects)
			if err != nil {
				t.Fatal(err)
			}
			// The deployments directory may be its own disk.
			a.readMountInfo = func() ([]byte, error) {
				return fmt.Appendf(nil, "100 99 8:1 / %s %s - %s /dev/test rw\n", escapeMountInfo.Replace(resolved), tc.options, tc.fileSystem), nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			received := make(chan model.Heartbeat, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var heartbeat model.Heartbeat
				if err := json.NewDecoder(r.Body).Decode(&heartbeat); err != nil {
					t.Error(err)
				}
				received <- heartbeat
				w.WriteHeader(http.StatusNoContent)
				cancel()
			}))
			defer server.Close()
			base, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			a.client = controller{base: base, client: server.Client()}
			a.heartbeats(ctx, Config{StateDir: a.projects, HeartbeatInterval: time.Hour})
			select {
			case heartbeat := <-received:
				if heartbeat.DataInheritanceSupported != tc.want {
					t.Fatalf("dataInheritanceSupported = %t, want %t", heartbeat.DataInheritanceSupported, tc.want)
				}
			default:
				t.Fatal("the Agent did not send a heartbeat")
			}
		})
	}
}
