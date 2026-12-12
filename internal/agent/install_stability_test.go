package agent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

type installStabilityRuntime struct {
	*testDocker
	checks                int
	exitOnCheck           int
	restartingFirst       bool
	restartsBetweenChecks bool
	replaceWorker         bool
}

func (d *installStabilityRuntime) containers(context.Context, string, string, int64) ([]container, error) {
	if len(d.instances) > 0 && d.instances[0].State == "running" {
		d.checks++
		d.instances[0].OneOff = "False"
		if d.restartingFirst && d.checks == 1 {
			row := d.instances[0]
			row.State, row.ExitCode = "restarting", 3
			return []container{row}, nil
		}
		if d.checks == d.exitOnCheck {
			d.instances[0].State = "exited"
			d.instances[0].ExitCode = 3
		}
		if d.replaceWorker {
			id := strings.Repeat("b", 64)
			if d.checks > 1 {
				id = strings.Repeat("c", 64)
			}
			worker := container{ID: id, Name: "dy-test-app-worker-1", Service: "worker", State: "running", OneOff: "False"}
			return append(slices.Clone(d.instances), worker), nil
		}
	}
	return d.instances, nil
}

func (d *installStabilityRuntime) runningContainerStarts(_ context.Context, _ string, ids []string) map[string]string {
	second := int64(0)
	if d.restartsBetweenChecks {
		second = int64(d.checks)
	}
	startedAt := time.Unix(second, 0).UTC().Format(time.RFC3339Nano)
	starts := make(map[string]string, len(ids))
	for _, id := range ids {
		starts[id] = startedAt
	}
	return starts
}

func TestInstallVerifiesRunningPackagesWithoutHealthSignals(t *testing.T) {
	t.Run("a final unconfirmed run preserves the preceding exit", func(t *testing.T) {
		shortVerification(t)
		a, docker, install := testAgent(t)
		a.runtime = &installStabilityRuntime{testDocker: docker, restartingFirst: true}
		docker.logs = "web-1 | previous exit\n"
		f := runTask(t, a, install).Failure
		if f == nil || f.Service != "web" || f.ExitCode == nil || *f.ExitCode != 3 || f.Diagnostic != "previous exit" {
			t.Fatal("lost preceding exit evidence")
		}
	})

	t.Run("a later sample confirms the app is running", func(t *testing.T) {
		a, docker, install := testAgent(t)
		runtime := &installStabilityRuntime{testDocker: docker}
		a.runtime = runtime

		result := runTask(t, a, install)
		if !result.Success || result.Report == nil || result.Report.State != "running" || result.Report.Health != "unknown" || runtime.checks < 2 {
			t.Fatalf("stable installation = %#v, running checks = %d", result, runtime.checks)
		}
	})

	t.Run("an exit after the first sample fails the installation", func(t *testing.T) {
		shortVerification(t)
		a, docker, install := testAgent(t)
		docker.logs = "dy-test-app-web-1  | fatal: fixture exited after startup\n"
		a.runtime = &installStabilityRuntime{testDocker: docker, exitOnCheck: 2}

		result := runTask(t, a, install)
		failure := result.Failure
		if result.Success || result.ErrorCode != "HEALTH_CHECK_FAILED" || failure == nil || failure.Service != "web" ||
			failure.Phase != "checking_health" || failure.Reason != "exit_nonzero" || failure.ExitCode == nil || *failure.ExitCode != 3 ||
			failure.Diagnostic != "fatal: fixture exited after startup" {
			t.Fatalf("failed installation = %#v, failure = %#v", result, failure)
		}
		if !slices.Equal(docker.commands, []string{"pull", "up", "logs", "down"}) || len(docker.instances) != 0 {
			t.Fatalf("diagnostic or cleanup was skipped: commands %v, containers %v", docker.commands, docker.instances)
		}
	})

	t.Run("a restart between running samples breaks stability", func(t *testing.T) {
		shortVerification(t)
		a, docker, install := testAgent(t)
		docker.logs = "web-1 | restarted during startup\n"
		runtime := &installStabilityRuntime{testDocker: docker, restartsBetweenChecks: true}
		a.runtime = runtime

		result := runTask(t, a, install)
		if result.Success || result.ErrorCode != "HEALTH_CHECK_FAILED" || runtime.checks < 2 {
			t.Fatalf("restarting installation = %#v, running checks = %d", result, runtime.checks)
		}
		if failure := result.Failure; failure == nil || failure.Service != "web" || failure.Phase != "checking_health" ||
			failure.Reason != "timeout" || failure.ExitCode != nil || failure.Diagnostic != "restarted during startup" {
			t.Fatalf("missing restart evidence: %+v", failure)
		}
		if !slices.Contains(docker.commands, "down") || len(docker.instances) != 0 {
			t.Fatalf("failed installation was not cleaned up: commands %v, containers %v", docker.commands, docker.instances)
		}
	})

	t.Run("only the replaced resident is reported when stability times out", func(t *testing.T) {
		shortVerification(t)
		a, docker, install := testAgent(t)
		worker := install.Plan.Compose.Services["web"]
		worker.Mounts = nil
		install.Plan.Compose.Services["worker"] = worker
		a.runtime = &installStabilityRuntime{testDocker: docker, replaceWorker: true}
		docker.logs = "web-1 | web ready\nworker-1 | worker replaced\n"
		result := runTask(t, a, install)
		if result.Success || result.Failure == nil || result.Failure.Service != "worker" ||
			result.Failure.Diagnostic != "worker replaced" || result.Failure.ExitCode != nil {
			t.Fatalf("wrong replacement evidence: %+v", result.Failure)
		}
	})

	t.Run("a replacement with the same start time needs a second matching sample", func(t *testing.T) {
		a, docker, install := testAgent(t)
		worker := install.Plan.Compose.Services["web"]
		worker.Mounts = nil
		install.Plan.Compose.Services["worker"] = worker
		runtime := &installStabilityRuntime{testDocker: docker, replaceWorker: true}
		a.runtime = runtime

		// Only the worker ID changes in the second sample; the third matches the second.
		result := runTask(t, a, install)
		if !result.Success || result.Report == nil || result.Report.State != "running" ||
			result.Report.Health != "unknown" || len(result.Report.Services) != 2 || runtime.checks != 3 {
			t.Fatalf("installation after replacing one resident = %#v, running checks = %d, want success after 3", result, runtime.checks)
		}
	})
}
