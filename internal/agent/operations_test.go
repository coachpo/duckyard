package agent

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

type testDocker struct {
	commands    []string
	instances   []container
	failChange  int64
	crashChange int64
	logs        string
	afterDown   []container
	removed     []string
	failDown    bool
	onFailedUp  func()
	onUp        func()
	onDown      func()
}

func (*testDocker) ready(context.Context) (bool, string) { return true, "" }

func (d *testDocker) compose(_ context.Context, _, project string, generation int64, args ...string) ([]byte, error) {
	d.commands = append(d.commands, args[0])
	switch args[0] {
	case "up":
		if generation == d.failChange {
			d.instances = []container{{Service: "web", State: "created"}}
			if d.onFailedUp != nil {
				d.onFailedUp()
			}
			return nil, dockerError{diagnostic: "port is already allocated"}
		}
		if generation == d.crashChange {
			d.instances = []container{{ID: strings.Repeat("c", 64), Name: project + "-web-1", Service: "web", State: "restarting", ExitCode: 3}}
			return nil, nil
		}
		state := "running"
		if slices.Contains(args, "--no-start") {
			state = "created"
		}
		d.instances = []container{{ID: strings.Repeat("a", 64), Name: project + "-web-1", Service: "web", State: state}}
		if d.onUp != nil {
			d.onUp()
		}
	case "logs":
		return []byte(d.logs), nil
	case "stop":
		d.instances = []container{{Service: "web", State: "exited"}}
	case "down":
		if d.onDown != nil {
			d.onDown()
		}
		if d.failDown {
			return nil, dockerError{}
		}
		d.instances = slices.Clone(d.afterDown)
	}
	return nil, nil
}

func (d *testDocker) containers(context.Context, string, string, int64) ([]container, error) {
	return d.instances, nil
}

func (d *testDocker) removeOneOffs(context.Context, string, string) error {
	for _, c := range d.instances {
		if c.OneOff == "True" {
			d.removed = append(d.removed, c.ID)
		}
	}
	isRemoved := func(c container) bool { return slices.Contains(d.removed, c.ID) }
	d.instances = slices.DeleteFunc(d.instances, isRemoved)
	d.afterDown = slices.DeleteFunc(d.afterDown, isRemoved)
	return nil
}

func (*testDocker) runningContainerStarts(_ context.Context, _ string, ids []string) map[string]string {
	starts := make(map[string]string, len(ids))
	for _, id := range ids {
		starts[id] = "2026-01-01T00:00:00Z"
	}
	return starts
}

func (*testDocker) containerError(context.Context, string, string) string { return "" }

func (*testDocker) configuredPorts(context.Context, string, string) ([]publishedPort, error) {
	return nil, nil
}

func (*testDocker) stats(context.Context, []container) model.Resources { return model.Resources{} }

func testAgent(t *testing.T) (*agent, *testDocker, model.Task) {
	t.Helper()
	root := t.TempDir()
	journal, err := openJournal(root)
	if err != nil {
		t.Fatal(err)
	}
	docker := &testDocker{}
	a := &agent{hostID: "host-local", store: journal, runtime: docker, projects: root}
	task := model.Task{
		OperationID: "op_install", Type: "install", DesiredState: "running",
		Deployment: model.Deployment{ID: "dep_local", InstanceID: "test-app", HostID: a.hostID, ComposeProject: "dy-test-app", Generation: 1},
		Plan: apppackage.Plan{
			Compose: apppackage.Composition{Services: map[string]apppackage.Service{
				"web": {
					Image: "example/app:v1.0.0", Restart: "unless-stopped",
					Mounts: []apppackage.Mount{{StorageID: "data", Target: "/var/lib/app"}},
				},
			}},
			Storage: []apppackage.Storage{{ID: "data", Type: "directory", MountPath: "/var/lib/app"}},
		},
	}
	return a, docker, task
}

// shortVerification lets tests reach a failed verification without waiting for the full window.
func shortVerification(t *testing.T) {
	t.Helper()
	saved := verificationWindow
	verificationWindow = 1500 * time.Millisecond
	t.Cleanup(func() { verificationWindow = saved })
}

func runTask(t *testing.T, a *agent, task model.Task) model.TaskResult {
	t.Helper()
	result, err := a.execute(t.Context(), task)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type stopAfterRecovery struct {
	composeRuntime
	stop context.CancelFunc
}

func (d stopAfterRecovery) ready(context.Context) (bool, string) {
	d.stop()
	return false, ""
}

func TestRecoveryRemovesAnObsoleteComposeDefinition(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install = %+v", result)
	}
	dir := filepath.Join(a.projects, install.Deployment.ID)
	obsolete := composePath(dir, 2)
	saved := filepath.Join(dir, "candidate-for-test")
	blocker := filepath.Join(obsolete, "block-unlink")
	docker.failChange = 2
	docker.onFailedUp = func() {
		if err := os.Rename(obsolete, saved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(obsolete, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blocker, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	change := install
	change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2
	if result := runTask(t, a, change); result.Success || result.ErrorCode != "PORT_CONFLICT" {
		t.Fatalf("failed configuration = %+v", result)
	}
	for _, path := range []string{blocker, obsolete} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(saved, obsolete); err != nil {
		t.Fatal(err)
	}
	// Acknowledgement does not make an obsolete file part of the active release.
	record := a.store.load(install.Deployment.ID)
	record.Operation.Reported = true
	if err := a.store.store(record); err != nil {
		t.Fatal(err)
	}
	journal, err := openJournal(a.store.root)
	if err != nil {
		t.Fatal(err)
	}
	a.store = journal
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	a.runtime = stopAfterRecovery{composeRuntime: docker, stop: stop}
	a.operations(ctx)
	if _, err := os.Stat(obsolete); !os.IsNotExist(err) {
		t.Fatalf("obsolete candidate definition survived Agent recovery: %v", err)
	}
	if _, err := os.Stat(composePath(dir, 1)); err != nil {
		t.Fatalf("active Compose definition was lost: %v", err)
	}
}

func TestReceiptSurvivesRestartAndFencesReplays(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success || result.Report.State != "running" {
		t.Fatalf("install result = %#v", result)
	}
	if !slices.Equal(docker.commands, []string{"pull", "up"}) {
		t.Fatalf("Docker commands = %v", docker.commands)
	}
	journal, err := openJournal(a.store.root)
	if err != nil {
		t.Fatal(err)
	}
	a.store = journal
	if pending := a.store.unreported(); len(pending) != 1 || pending[0].Operation.ID != install.OperationID {
		t.Fatal("a completed result was not available for delivery after restart")
	}
	if result := runTask(t, a, install); !result.Success || len(docker.commands) != 2 {
		t.Fatalf("duplicate changed Docker state: %#v, commands %v", result, docker.commands)
	}
	foreign := install
	foreign.Deployment.HostID = "another-host"
	if result := runTask(t, a, foreign); result.ErrorCode != "INVALID_TASK" || len(docker.commands) != 2 {
		t.Fatalf("foreign execution: %#v, commands %v", result, docker.commands)
	}
	stop := install
	stop.OperationID, stop.Type, stop.DesiredState, stop.Deployment.Generation = "op_stop", "stop", "stopped", 2
	if result := runTask(t, a, stop); !result.Success || result.Report.State != "stopped" {
		t.Fatalf("stop result = %#v", result)
	}
	if result := runTask(t, a, install); result.ErrorCode != "STALE_TASK" || len(docker.commands) != 3 {
		t.Fatalf("stale operation: %#v, commands %v", result, docker.commands)
	}
}

func TestInterruptedRestartIsNotRepeated(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install result = %#v", result)
	}
	restart := install
	restart.OperationID, restart.Type, restart.Deployment.Generation = "op_restart", "restart", 2
	record := a.store.load(install.Deployment.ID)
	record.Deployment = restart.Deployment
	record.Operation = receipt{ID: restart.OperationID, Phase: "applying"}
	if err := a.store.store(record); err != nil {
		t.Fatal(err)
	}
	if result := runTask(t, a, restart); result.ErrorCode != "RESTART_UNCERTAIN" || len(docker.commands) != 2 {
		t.Fatalf("restart recovery = %#v, commands %v", result, docker.commands)
	}
}

func TestInterruptedStopStopsPausedContainers(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install result = %#v", result)
	}
	docker.instances[0].State = "paused"
	stop := install
	stop.OperationID, stop.Type, stop.DesiredState, stop.Deployment.Generation = "op_stop", "stop", "stopped", 2
	record := a.store.load(install.Deployment.ID)
	record.Deployment = stop.Deployment
	record.Operation = receipt{ID: stop.OperationID, Phase: "applying"}
	if err := a.store.store(record); err != nil {
		t.Fatal(err)
	}
	result := runTask(t, a, stop)
	if !result.Success || result.Report == nil || result.Report.State != "stopped" || docker.instances[0].State != "exited" {
		t.Fatalf("resumed Stop result = %#v, containers = %v, commands = %v", result, docker.instances, docker.commands)
	}
}

func TestOperationReceiptsReuseVerifiedHealth(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	a, docker, install := testAgent(t)
	address := server.Listener.Addr().(*net.TCPAddr)
	host, port := address.IP.String(), address.Port
	service := install.Plan.Compose.Services["web"]
	service.Ports = []apppackage.Port{{Host: host, Published: port, Target: 80, Protocol: "tcp"}}
	install.Plan.Compose.Services["web"] = service
	install.Plan.Health = &apppackage.Probe{Service: "web", Host: host, Port: port, Path: "/", IntervalSeconds: 30, TimeoutSeconds: 15}

	result := runTask(t, a, install)
	if !result.Success || result.Report == nil || result.Report.Health != "healthy" || requests.Load() != 1 {
		t.Fatalf("install result = %+v, probe requests = %d", result.Report, requests.Load())
	}

	change := install
	change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2
	docker.failChange = change.Deployment.Generation
	result = runTask(t, a, change)
	// One probe records the health before the change and one verifies the rollback.
	if result.ErrorCode != "PORT_CONFLICT" || result.Report == nil || result.Report.Health != "healthy" || requests.Load() != 3 {
		t.Fatalf("rollback result = %+v, code = %q, probe requests = %d", result.Report, result.ErrorCode, requests.Load())
	}

	restart := install
	restart.OperationID, restart.Type, restart.Deployment.Generation = "op_restart", "restart", 3
	record := a.store.load(restart.Deployment.ID)
	record.Deployment = restart.Deployment
	record.Operation = receipt{ID: restart.OperationID, Phase: "applying"}
	if err := a.store.store(record); err != nil {
		t.Fatal(err)
	}
	result = runTask(t, a, restart)
	if result.ErrorCode != "RESTART_UNCERTAIN" || result.Report == nil || result.Report.State != "running" || result.Report.Health != "unknown" || requests.Load() != 3 {
		t.Fatalf("interrupted restart result = %+v, code = %q, probe requests = %d", result.Report, result.ErrorCode, requests.Load())
	}
}

func TestFailedConfigRestoresPreviousRecipeAndUninstallKeepsData(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install result = %#v", result)
	}
	deployment := filepath.Join(a.projects, install.Deployment.ID)
	userData := filepath.Join(deployment, "data", "data", "user.txt")
	if err := os.WriteFile(userData, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	docker.failChange = 2
	change := install
	change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2
	if result := runTask(t, a, change); result.ErrorCode != "PORT_CONFLICT" || result.Report.State != "running" {
		t.Fatalf("config failure = %#v", result)
	}
	if got := a.store.load(change.Deployment.ID).Runtime.Generation; got != 1 {
		t.Fatalf("active recipe generation = %d", got)
	}
	if !slices.Equal(docker.commands, []string{"pull", "up", "pull", "up", "up"}) {
		t.Fatalf("expected rollback after failed config, commands = %v", docker.commands)
	}
	uninstall := install
	uninstall.OperationID, uninstall.Type, uninstall.DesiredState, uninstall.Deployment.Generation = "op_remove", "uninstall", "uninstalled", 3
	if result := runTask(t, a, uninstall); !result.Success || result.Report.State != "uninstalled" {
		t.Fatalf("uninstall result = %#v", result)
	}
	if content, err := os.ReadFile(userData); err != nil || string(content) != "preserve" {
		t.Fatalf("user data lost: content %q, err %v", content, err)
	}
	if _, err := os.Stat(composePath(deployment, 1)); !os.IsNotExist(err) {
		t.Fatalf("retired Compose definition remains: %v", err)
	}
}

func TestInterruptedCandidateCleanupAfterAccessReturns(t *testing.T) {
	a, docker, task := testAgent(t)
	if !runTask(t, a, task).Success {
		t.Fatal("install failed")
	}
	task.OperationID, task.Type, task.Deployment.Generation = "op_config", "apply_config", 2
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	docker.onUp = cancel
	if _, err := a.execute(ctx, task); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted up: %v", err)
	}
	docker.onUp = nil
	dir := filepath.Join(a.projects, task.Deployment.ID)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if result := runTask(t, a, task); result.ErrorCode != "ROLLBACK_FAILED" {
		t.Fatalf("replayed config: %s", result.ErrorCode)
	}
	if _, err := os.Stat(composePath(dir, 2)); err != nil {
		t.Fatalf("touched candidate before access was restored: %v", err)
	}
	j, err := openJournal(a.store.root)
	if err != nil {
		t.Fatal(err)
	}
	a.store = j
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	task.OperationID, task.Type, task.Deployment.Generation = "op_start", "start", 3
	if !runTask(t, a, task).Success {
		t.Fatal("start failed")
	}
	if _, err := os.Stat(composePath(dir, 1)); err != nil {
		t.Fatalf("lost active recipe: %v", err)
	}
	requireMissingPath(t, composePath(dir, 2))
}

func TestUnsafeDirectoryDuringRecovery(t *testing.T) {
	for _, phase := range []string{"applying", "checking_health", "rolling_back"} {
		t.Run(phase, func(t *testing.T) {
			a, docker, task := testAgent(t)
			if !runTask(t, a, task).Success {
				t.Fatal("install failed")
			}
			task.OperationID, task.Type, task.Deployment.Generation = "op_config", "apply_config", 2
			record := a.store.load(task.Deployment.ID)
			record.Deployment = task.Deployment
			record.Operation = receipt{ID: task.OperationID, Phase: phase}
			if phase == "rolling_back" {
				record.Operation.FailureDetail = &model.OperationFailure{Service: "web", Phase: "applying", Reason: "port_conflict"}
			}
			if err := a.store.store(record); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(a.projects, task.Deployment.ID)
			if err := os.Chmod(dir, 0755); err != nil {
				t.Fatal(err)
			}
			docker.commands = nil
			result := runTask(t, a, task)
			if result.ErrorCode != "ROLLBACK_FAILED" || result.Report != nil || len(docker.commands) > 0 ||
				phase == "rolling_back" && (result.Failure == nil || result.Failure.Reason != "port_conflict") {
				t.Fatalf("unsafe replay: code=%s report=%t commands=%v", result.ErrorCode, result.Report != nil, docker.commands)
			}
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			task.OperationID, task.Type, task.Deployment.Generation = "op_start", "start", 3
			if !runTask(t, a, task).Success {
				t.Fatal("failed to resume after restoring access")
			}
		})
	}
}

func TestInvalidDeploymentDirectoryFinishesWithStorageError(t *testing.T) {
	a, docker, task := testAgent(t)
	dir := filepath.Join(a.projects, task.Deployment.ID)
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	result := runTask(t, a, task)
	if result.ErrorCode != "AGENT_STORAGE_ERROR" || len(docker.commands) != 0 {
		t.Fatalf("unexpected result: %#v, commands %v", result, docker.commands)
	}
	if receipt := a.store.load(task.Deployment.ID).Operation; receipt.Result == nil || receipt.Result.ErrorCode != result.ErrorCode {
		t.Fatalf("storage failure did not leave a completed receipt: %#v", receipt)
	}
}

func TestDeploymentStorageFailureIsReportedAsLocalError(t *testing.T) {
	a, docker, task := testAgent(t)
	dir := filepath.Join(a.projects, task.Deployment.ID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("unexpected local file"), 0600); err != nil {
		t.Fatal(err)
	}
	result := runTask(t, a, task)
	if result.ErrorCode != "AGENT_STORAGE_ERROR" || len(docker.commands) != 0 {
		t.Fatalf("storage preparation result = %#v, commands = %v", result, docker.commands)
	}
}

func replaceStorageWithSymlink(t *testing.T, a *agent, deploymentID string) {
	t.Helper()
	storage := filepath.Join(a.projects, deploymentID, "data", "data")
	moved := filepath.Join(a.projects, "moved-data")
	if err := os.Rename(storage, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, storage); err != nil {
		t.Fatal(err)
	}
}

func TestCachedStartAndRestartRejectInvalidStorageWithoutPreventingRemoval(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			a, docker, install := testAgent(t)
			if result := runTask(t, a, install); !result.Success {
				t.Fatalf("install result = %#v", result)
			}
			replaceStorageWithSymlink(t, a, install.Deployment.ID)
			next := install
			next.OperationID, next.Type, next.Deployment.Generation = "op_resume", action, 2
			if result := runTask(t, a, next); result.ErrorCode != "AGENT_STORAGE_ERROR" || !slices.Equal(docker.commands, []string{"pull", "up"}) {
				t.Fatalf("%s used invalid storage: %#v, commands = %v", action, result, docker.commands)
			}
			stop := install
			stop.OperationID, stop.Type, stop.DesiredState, stop.Deployment.Generation = "op_stop", "stop", "stopped", 3
			if result := runTask(t, a, stop); !result.Success {
				t.Fatalf("invalid storage prevented stop: %#v", result)
			}
			remove := install
			remove.OperationID, remove.Type, remove.DesiredState, remove.Deployment.Generation = "op_remove", "uninstall", "uninstalled", 4
			if result := runTask(t, a, remove); !result.Success || !slices.Equal(docker.commands, []string{"pull", "up", "stop", "down"}) {
				t.Fatalf("invalid storage prevented removal: %#v, commands = %v", result, docker.commands)
			}
		})
	}
}

func TestRollbackDoesNotUseInvalidCachedStorage(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install result = %#v", result)
	}
	change := install
	change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2
	docker.failChange = change.Deployment.Generation
	docker.onFailedUp = func() { replaceStorageWithSymlink(t, a, install.Deployment.ID) }
	if result := runTask(t, a, change); result.ErrorCode != "ROLLBACK_FAILED" || !slices.Equal(docker.commands, []string{"pull", "up", "pull", "up"}) {
		t.Fatalf("rollback used invalid storage: %#v, commands = %v", result, docker.commands)
	}
}

func TestFailedConfigurationWithoutPriorRecipeRecovers(t *testing.T) {
	for _, test := range []struct {
		name        string
		interrupt   bool
		failDown    bool
		failureCode string
	}{
		{name: "clean up", failureCode: "PORT_CONFLICT"},
		{name: "resume cleanup", interrupt: true, failureCode: "PORT_CONFLICT"},
		{name: "start current release after cleanup fails", failDown: true, failureCode: "ROLLBACK_FAILED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, docker, install := testAgent(t)
			service := install.Plan.Compose.Services["web"]
			service.Command = []string{"current-config"}
			install.Plan.Compose.Services["web"] = service
			dir := filepath.Join(a.projects, install.Deployment.ID)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if result := runTask(t, a, install); result.ErrorCode != "AGENT_STORAGE_ERROR" {
				t.Fatalf("expected installation to fail before Compose ran: %#v", result)
			}
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			storage := filepath.Join(dir, "data", "data")
			if err := os.MkdirAll(storage, 0700); err != nil {
				t.Fatal(err)
			}
			data := filepath.Join(storage, "keep")
			if err := os.WriteFile(data, []byte("preserved"), 0600); err != nil {
				t.Fatal(err)
			}

			change := install
			change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2
			service.Command = []string{"candidate-config"}
			change.Plan.Compose.Services = map[string]apppackage.Service{"web": service}
			docker.failChange = change.Deployment.Generation
			docker.failDown = test.failDown
			commands := []string{"pull", "up", "down"}
			if test.interrupt {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				docker.onDown = cancel
				if result, err := a.execute(ctx, change); err != context.Canceled {
					t.Fatalf("expected interruption during rollback, got %#v with %v", result, err)
				}
				journal, err := openJournal(a.store.root)
				if err != nil {
					t.Fatal(err)
				}
				a.store = journal
				docker.onDown = nil
				commands = append(commands, "down")
			}
			result := runTask(t, a, change)
			if result.Success || result.ErrorCode != test.failureCode || result.Report == nil || !slices.Equal(docker.commands, commands) {
				t.Fatalf("failed config result = %#v, commands = %v", result, docker.commands)
			}
			if !test.failDown && len(docker.instances) != 0 {
				t.Fatalf("candidate containers remain after successful cleanup: %v", docker.instances)
			}
			if contents, err := os.ReadFile(data); err != nil || string(contents) != "preserved" {
				t.Fatalf("deployment data was lost: %q, %v", contents, err)
			}

			start := install
			start.OperationID, start.Type, start.Deployment.Generation = "op_start", "start", 3
			if test.interrupt {
				aside := filepath.Join(a.projects, "offline")
				if err := os.Rename(storage, aside); err != nil {
					t.Fatal(err)
				}
				journal, err := openJournal(a.store.root)
				if err != nil {
					t.Fatal(err)
				}
				a.store = journal
				if result := runTask(t, a, start); result.ErrorCode != "AGENT_STORAGE_ERROR" || !slices.Equal(docker.commands, commands) {
					t.Fatalf("Start replaced data after a failed first configuration: %s %v", result.ErrorCode, docker.commands)
				}
				requireMissingPath(t, storage)
				if err := os.Rename(aside, storage); err != nil {
					t.Fatal(err)
				}
				start.OperationID, start.Deployment.Generation = "op_retry", 4
			}
			if result := runTask(t, a, start); !result.Success {
				t.Fatalf("start of current release after failed config: %#v", result)
			}
			definition, err := os.ReadFile(composePath(dir, start.Deployment.Generation))
			if err != nil || !strings.Contains(string(definition), "current-config") || strings.Contains(string(definition), "candidate-config") {
				t.Fatalf("start did not materialize the current release: %s, %v", definition, err)
			}
		})
	}
}

func TestInterruptedChangeDoesNotReplaceMissingStorage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      bool
		priorRecipe bool
		wantCode    string
	}{
		{name: "install", wantCode: "AGENT_STORAGE_ERROR"},
		{name: "configuration after failed install", config: true, wantCode: "AGENT_STORAGE_ERROR"},
		{name: "configuration with unavailable rollback", config: true, priorRecipe: true, wantCode: "ROLLBACK_FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, docker, task := testAgent(t)
			dir := filepath.Join(a.projects, task.Deployment.ID)
			if tc.config {
				if tc.priorRecipe {
					if !runTask(t, a, task).Success {
						t.Fatal("prior install failed")
					}
				} else {
					task.InheritDeploymentIDs = []string{"dep_old"}
					if result := runTask(t, a, task); result.ErrorCode != "INHERITED_DATA_MISSING" {
						t.Fatalf("expected no recipe, got %s", result.ErrorCode)
					}
					writeStoredFile(t, dir, "data")
				}
				task.OperationID, task.Type, task.Deployment.Generation = "op_config", "apply_config", 2
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			docker.onUp = cancel
			if _, err := a.execute(ctx, task); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected interruption after up, got %v", err)
			}
			docker.onUp, docker.commands = nil, nil
			storage := filepath.Join(dir, "data", "data")
			if err := os.Rename(storage, filepath.Join(a.projects, "offline")); err != nil {
				t.Fatal(err)
			}
			journal, err := openJournal(a.store.root)
			if err != nil {
				t.Fatal(err)
			}
			a.store = journal
			result := runTask(t, a, task)
			if result.ErrorCode != tc.wantCode || slices.Contains(docker.commands, "up") ||
				(!tc.priorRecipe && len(docker.instances) != 0) {
				t.Fatalf("replayed change: code=%q commands=%v remaining=%d", result.ErrorCode, docker.commands, len(docker.instances))
			}
			requireMissingPath(t, storage)
		})
	}
}

func TestFailedPlainInstallReportsFailureBeforeCleanup(t *testing.T) {
	shortVerification(t)
	a, docker, install := testAgent(t)
	install.Plan.SecretRefs = map[string]string{"DB_PASSWORD": "ref"}
	web := install.Plan.Compose.Services["web"]
	web.Environment = map[string]apppackage.EnvValue{"DB_PASSWORD": {SecretKey: "DB_PASSWORD"}}
	install.Plan.Compose.Services["web"] = web
	install.Secrets = map[string]string{"DB_PASSWORD": "hunter2-secret"}
	docker.crashChange = install.Deployment.Generation
	docker.logs = "dy-test-app-web-1  | fatal: cannot open the database with password hunter2-secret\n"

	result := runTask(t, a, install)
	failure := result.Failure
	if result.Success || result.ErrorCode != "HEALTH_CHECK_FAILED" || failure == nil || failure.Service != "web" ||
		failure.Phase != "checking_health" || failure.Reason != "exit_nonzero" || failure.ExitCode == nil || *failure.ExitCode != 3 ||
		failure.Diagnostic != "fatal: cannot open the database with password [redacted]" {
		t.Fatalf("failed install = %#v, failure = %#v", result, failure)
	}
	if !slices.Equal(docker.commands, []string{"pull", "up", "logs", "down"}) || len(docker.instances) != 0 {
		t.Fatalf("diagnostic was not captured before cleanup: commands %v, containers %v", docker.commands, docker.instances)
	}
}

type runtimeWithContainerErrors struct {
	*testDocker
	details map[string]string
}

func (d runtimeWithContainerErrors) containerError(_ context.Context, _, id string) string {
	return d.details[id]
}

func TestPlainComposeFailureKeepsOnlyAttributableContainerErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      bool
		inspectable bool
		ambiguous   bool
	}{
		{name: "install cleanup", inspectable: true},
		{name: "config rollback", config: true, inspectable: true},
		{name: "unrelated containers only"},
		{name: "two possible services", inspectable: true, ambiguous: true},
		{name: "only an old error on a different port publisher", ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, docker, task := testAgent(t)
			addStartupPublishedPorts(task.Plan, map[string]int{"web": 18081})
			if tc.config {
				if result := runTask(t, a, task); !result.Success {
					t.Fatal("install failed")
				}
				task.OperationID, task.Type, task.Deployment.Generation = "op_config", "apply_config", 2
			}
			webID, otherID := strings.Repeat("a", 64), strings.Repeat("b", 64)
			if tc.ambiguous {
				addStartupPublishedPorts(task.Plan, map[string]int{"worker": 18082})
			} else if !tc.config {
				task.Plan.Compose.Services["worker"] = apppackage.Service{Image: "example/worker:1.0.0", Restart: "unless-stopped"}
			}
			docker.failChange = task.Deployment.Generation
			docker.onFailedUp = func() {
				docker.instances = []container{
					{ID: otherID, Service: "web", OneOff: "True", State: "created"},
					{ID: strings.Repeat("c", 64), Service: "orphan", State: "created"},
					{ID: strings.Repeat("d", 64), Service: "worker", State: "exited"},
				}
				if tc.inspectable {
					docker.instances = append(docker.instances, container{ID: webID, Service: "web", State: "created"})
				}
			}
			task.Plan.SecretRefs = map[string]string{"TOKEN": "ref"}
			task.Secrets = map[string]string{"TOKEN": "fixture-only"}
			a.runtime = runtimeWithContainerErrors{docker, map[string]string{
				webID: "could not bind fixture-only", otherID: "unrelated", strings.Repeat("c", 64): "old worker",
				strings.Repeat("d", 64): "old exec error",
			}}
			result := runTask(t, a, task)
			if result.Success || result.ErrorCode != "PORT_CONFLICT" || result.Report == nil ||
				tc.config && result.Report.State != "running" || !tc.config && len(docker.instances) != 0 {
				t.Fatalf("wrong cleanup or rollback: code=%s commands=%v", result.ErrorCode, docker.commands)
			}
			failure := result.Failure
			if !tc.inspectable || tc.ambiguous {
				if failure != nil {
					t.Fatal("attributed an unrelated container failure to the application")
				}
			} else if failure == nil || failure.Service != "web" || failure.Phase != "applying" ||
				failure.Reason != "port_conflict" || failure.Diagnostic != "could not bind [redacted]" {
				t.Fatal("missing or unredacted runtime error before cleanup")
			}
		})
	}
}

func TestFailedPlainConfigReportsProbeFailureAndRestoresPrevious(t *testing.T) {
	probe := func(status int) (*httptest.Server, *apppackage.Probe) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(server.Close)
		address := server.Listener.Addr().(*net.TCPAddr)
		return server, &apppackage.Probe{Service: "web", Host: address.IP.String(), Port: address.Port, Path: "/", IntervalSeconds: 30, TimeoutSeconds: 5}
	}
	withProbe := func(task model.Task, health *apppackage.Probe) model.Task {
		task.Plan.Compose.Services = maps.Clone(task.Plan.Compose.Services)
		web := task.Plan.Compose.Services["web"]
		web.Ports = []apppackage.Port{{Host: health.Host, Published: health.Port, Target: 80, Protocol: "tcp"}}
		task.Plan.Compose.Services["web"] = web
		task.Plan.Health = health
		return task
	}
	_, healthy := probe(http.StatusNoContent)
	_, failing := probe(http.StatusServiceUnavailable)

	a, docker, install := testAgent(t)
	install = withProbe(install, healthy)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install = %#v", result)
	}
	shortVerification(t)
	docker.logs = "dy-test-app-web-1  | listening on the wrong port\n"
	change := withProbe(install, failing)
	change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2

	result := runTask(t, a, change)
	failure := result.Failure
	if result.ErrorCode != "HEALTH_CHECK_FAILED" || failure == nil || failure.Service != "web" || failure.Phase != "checking_health" ||
		failure.Reason != "http_probe_failed" || failure.Diagnostic != "listening on the wrong port" {
		t.Fatalf("failed configuration = %#v, failure = %#v", result, failure)
	}
	if result.Report == nil || result.Report.State != "running" || result.Report.Health != "healthy" || a.store.load(change.Deployment.ID).Runtime.Generation != 1 {
		t.Fatalf("previous deployment was not restored: report %+v", result.Report)
	}
	if !slices.Equal(docker.commands, []string{"pull", "up", "pull", "up", "logs", "up"}) {
		t.Fatalf("diagnostic was not captured before rollback: commands %v", docker.commands)
	}
}

func TestFailedPlainConfigRollbackMatchesThePreviousHealth(t *testing.T) {
	for _, test := range []struct {
		name          string
		probe         bool
		failingBefore bool
		flakyBefore   bool
		crashBefore   bool
		failingAfter  bool
		wantCode      string
		wantState     string
	}{
		{name: "failing HTTP probe before the change", probe: true, failingBefore: true, wantCode: "PORT_CONFLICT", wantState: "running"},
		{name: "crash looping before the change", crashBefore: true, wantCode: "PORT_CONFLICT", wantState: "degraded"},
		{name: "healthy deployment that does not recover", probe: true, failingAfter: true, wantCode: "ROLLBACK_FAILED", wantState: "running"},
		{name: "one failed probe of a healthy deployment", probe: true, flakyBefore: true, failingAfter: true, wantCode: "ROLLBACK_FAILED", wantState: "running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, docker, install := testAgent(t)
			var status, flakes atomic.Int32
			status.Store(http.StatusNoContent)
			if test.probe {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if flakes.Add(-1) >= 0 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.WriteHeader(int(status.Load()))
				}))
				t.Cleanup(server.Close)
				address := server.Listener.Addr().(*net.TCPAddr)
				web := install.Plan.Compose.Services["web"]
				web.Ports = []apppackage.Port{{Host: address.IP.String(), Published: address.Port, Target: 80, Protocol: "tcp"}}
				install.Plan.Compose.Services["web"] = web
				install.Plan.Health = &apppackage.Probe{Service: "web", Host: address.IP.String(), Port: address.Port, Path: "/", IntervalSeconds: 30, TimeoutSeconds: 5}
			}
			if result := runTask(t, a, install); !result.Success {
				t.Fatalf("install = %#v", result)
			}
			if test.failingBefore {
				status.Store(http.StatusServiceUnavailable)
			}
			if test.flakyBefore {
				flakes.Store(1)
			}
			if test.crashBefore {
				docker.crashChange = install.Deployment.Generation
				docker.instances = []container{{ID: strings.Repeat("c", 64), Name: "dy-test-app-web-1", Service: "web", State: "restarting", ExitCode: 3}}
			}
			if test.failingAfter {
				docker.onFailedUp = func() { status.Store(http.StatusServiceUnavailable) }
			}
			shortVerification(t)
			docker.failChange = 2
			change := install
			change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2

			result := runTask(t, a, change)
			if result.ErrorCode != test.wantCode || result.Report == nil || result.Report.State != test.wantState {
				t.Fatalf("failed configuration = %#v, report = %+v", result, result.Report)
			}
			if got := a.store.load(change.Deployment.ID).Runtime.Generation; got != 1 {
				t.Fatalf("active recipe generation = %d", got)
			}
			if !slices.Equal(docker.commands, []string{"pull", "up", "pull", "up", "up"}) {
				t.Fatalf("commands = %v", docker.commands)
			}
		})
	}
}

func TestDockerRemoveOneOffsWaitsOnlyForTheListedContainer(t *testing.T) {
	id, otherID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	conflict := func(id string) string {
		return "Error response from daemon: removal of container " + id + " is already in progress"
	}
	for _, test := range []struct {
		name, listed, firstFailure string
		wantError                  bool
		wantAttempts               int
	}{
		{"same container removal is in progress", id, conflict(id), false, 2},
		{"different container removal is in progress", id, conflict(otherID), true, 1},
		{"another daemon error", id, "Error response from daemon: permission denied", true, 1},
		{"truncated container ID", id[:12], "", true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			fakeDocker := `#!/bin/sh
shift 4
case "$*" in
  'container ls --all --quiet --no-trunc --filter label=com.docker.compose.project=dy-test-app --filter label=com.docker.compose.oneoff=True')
    printf '%s\n' '` + test.listed + `'
    ;;
  'container rm --force ` + id + `')
    if [ ! -f rm-calls ]; then
      printf '%s\n' '` + test.firstFailure + `' >&2
      printf 'remove\n' >> rm-calls
      exit 1
    fi
    printf 'remove\n' >> rm-calls
    ;;
  *) printf '%s\n' "$*" >> unexpected-calls; exit 1 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDocker), 0700); err != nil {
				t.Fatal(err)
			}
			lock, err := lockDirectory(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			d := docker{socket: filepath.Join(dir, "unused.sock"), config: dir, lock: lock}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := d.removeOneOffs(ctx, dir, "dy-test-app"); (err != nil) != test.wantError {
				t.Errorf("removeOneOffs error = %v, want error %t", err, test.wantError)
			}
			calls, err := os.ReadFile(filepath.Join(dir, "rm-calls"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if got := strings.Count(string(calls), "\n"); got != test.wantAttempts {
				t.Errorf("removal attempts = %d, want %d", got, test.wantAttempts)
			}
			if calls, err := os.ReadFile(filepath.Join(dir, "unexpected-calls")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected Docker calls = %q, read error = %v", calls, err)
			}
		})
	}
}

func TestUninstallRemovesOneOffContainers(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install = %#v", result)
	}
	shortVerification(t)
	exited, running := strings.Repeat("d", 64), strings.Repeat("e", 64)
	docker.afterDown = []container{
		{ID: exited, Service: "web", State: "exited", OneOff: "True"},
		{ID: running, Service: "old-worker", State: "running", OneOff: "True"},
	}
	docker.instances = append(docker.instances, docker.afterDown...)
	uninstall := install
	uninstall.OperationID, uninstall.Type, uninstall.DesiredState, uninstall.Deployment.Generation = "op_remove", "uninstall", "uninstalled", 2
	if result := runTask(t, a, uninstall); !result.Success || result.Report.State != "uninstalled" {
		t.Fatalf("uninstall with one-off containers = %#v", result)
	}
	if !slices.Equal(docker.removed, []string{exited, running}) {
		t.Fatalf("directly removed containers = %v", docker.removed)
	}
}

func TestUninstallReportsUnmanagedContainersLeftInTheProject(t *testing.T) {
	a, docker, install := testAgent(t)
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install = %#v", result)
	}
	shortVerification(t)
	docker.afterDown = []container{{ID: strings.Repeat("d", 64), Service: "old-worker", State: "exited", OneOff: "False"}}
	docker.instances = append(docker.instances, docker.afterDown...)
	uninstall := install
	uninstall.OperationID, uninstall.Type, uninstall.DesiredState, uninstall.Deployment.Generation = "op_remove", "uninstall", "uninstalled", 2
	result := runTask(t, a, uninstall)
	if result.Success || result.ErrorCode != "UNINSTALL_INCOMPLETE" || result.Error != errorDetails["UNINSTALL_INCOMPLETE"] {
		t.Fatalf("uninstall with a leftover container = %#v", result)
	}
	if len(docker.removed) != 0 {
		t.Fatalf("directly removed containers = %v, want none", docker.removed)
	}

	docker.afterDown = nil
	retry := uninstall
	retry.OperationID, retry.Deployment.Generation = "op_remove_again", 3
	if result := runTask(t, a, retry); !result.Success || result.Report.State != "uninstalled" {
		t.Fatalf("uninstall after removing the leftover = %#v", result)
	}
}

func TestCanceledHealthBaselineIsNotRecorded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The Agent stops while it probes the deployment before the change.
		if requests.Add(1) == 2 {
			cancel()
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	a, _, install := testAgent(t)
	address := server.Listener.Addr().(*net.TCPAddr)
	web := install.Plan.Compose.Services["web"]
	web.Ports = []apppackage.Port{{Host: address.IP.String(), Published: address.Port, Target: 80, Protocol: "tcp"}}
	install.Plan.Compose.Services["web"] = web
	install.Plan.Health = &apppackage.Probe{Service: "web", Host: address.IP.String(), Port: address.Port, Path: "/", IntervalSeconds: 30, TimeoutSeconds: 5}
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install = %#v", result)
	}

	change := install
	change.OperationID, change.Type, change.Deployment.Generation = "op_config", "apply_config", 2
	if _, err := a.execute(ctx, change); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted change returned %v, want the cancellation", err)
	}
	if operation := a.store.load(change.Deployment.ID).Operation; operation.PartialStartup != nil || operation.Phase == "applying" {
		t.Fatalf("an interrupted probe was recorded as the deployment's health: %+v", operation)
	}
	if result := runTask(t, a, change); !result.Success || requests.Load() < 3 {
		t.Fatalf("resumed change = %#v after %d probe requests", result, requests.Load())
	}
}

func TestFailedInstallCleansContainersAndCanStartAgain(t *testing.T) {
	a, docker, install := testAgent(t)
	docker.failChange = install.Deployment.Generation
	data := filepath.Join(a.projects, install.Deployment.ID, "data", "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(data, "keep")
	if err := os.WriteFile(sentinel, []byte("preserved"), 0600); err != nil {
		t.Fatal(err)
	}
	result := runTask(t, a, install)
	if result.ErrorCode != "PORT_CONFLICT" || len(docker.instances) != 0 {
		t.Fatalf("failed install left containers: %#v, containers %v", result, docker.instances)
	}
	if !slices.Equal(docker.commands, []string{"pull", "up", "down"}) {
		t.Fatalf("unexpected cleanup commands: %v", docker.commands)
	}
	docker.failChange = 0
	start := install
	start.OperationID, start.Type, start.Deployment.Generation = "op_start", "start", 2
	if result := runTask(t, a, start); !result.Success || result.Report.State != "running" {
		t.Fatalf("start after failed install: %#v", result)
	}
	if content, err := os.ReadFile(sentinel); err != nil || string(content) != "preserved" {
		t.Fatalf("user data lost: content %q, err %v", content, err)
	}
}
