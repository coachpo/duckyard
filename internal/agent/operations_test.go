package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

type testDocker struct {
	commands   []string
	instances  []container
	failChange int64
	failDown   bool
	onFailedUp func()
	onDown     func()
}

func (*testDocker) ready(context.Context) (bool, string) { return true, "" }

func (d *testDocker) compose(_ context.Context, _, _ string, generation int64, args ...string) ([]byte, error) {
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
		state := "running"
		if slices.Contains(args, "--no-start") {
			state = "created"
		}
		d.instances = []container{{Service: "web", State: state}}
	case "stop":
		d.instances = []container{{Service: "web", State: "exited"}}
	case "down":
		if d.onDown != nil {
			d.onDown()
		}
		if d.failDown {
			return nil, dockerError{}
		}
		d.instances = nil
	}
	return nil, nil
}

func (d *testDocker) containers(context.Context, string, string, int64) ([]container, error) {
	return d.instances, nil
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
	if result.ErrorCode != "PORT_CONFLICT" || result.Report == nil || result.Report.Health != "healthy" || requests.Load() != 2 {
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
	if result.ErrorCode != "RESTART_UNCERTAIN" || result.Report == nil || result.Report.State != "running" || result.Report.Health != "unknown" || requests.Load() != 2 {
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
