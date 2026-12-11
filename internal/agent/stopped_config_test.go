package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"duckyard/internal/model"
)

type stoppedConfigCall struct {
	generation int64
	command    string
}

// stoppedConfigRuntime records each Compose command with the generation whose
// definition it uses, which the shared fakes do not keep, and fails "up" for
// the reject generation as Compose does for a definition it cannot apply.
type stoppedConfigRuntime struct {
	composeRuntime
	reject int64
	calls  []stoppedConfigCall
}

func (r *stoppedConfigRuntime) compose(ctx context.Context, dir, project string, generation int64, args ...string) ([]byte, error) {
	r.calls = append(r.calls, stoppedConfigCall{generation, strings.Join(args, " ")})
	if args[0] == "up" && generation == r.reject {
		return nil, dockerError{diagnostic: "candidate definition rejected"}
	}
	return r.composeRuntime.compose(ctx, dir, project, generation, args...)
}

// applyConfigWhileStopped stops the installed deployment, applies a
// configuration update that keeps it stopped, and returns the update's result
// with the Compose commands it ran.
func applyConfigWhileStopped(t *testing.T, a *agent, install model.Task, rejectCandidate bool) (model.TaskResult, []stoppedConfigCall) {
	t.Helper()
	stop := install
	stop.OperationID, stop.Type, stop.DesiredState, stop.Deployment.Generation = "op_stop", "stop", "stopped", 2
	if result := runTask(t, a, stop); !result.Success {
		t.Fatalf("stop = %#v", result)
	}
	update := install
	update.OperationID, update.Type, update.DesiredState, update.Deployment.Generation = "op_config", "apply_config", "stopped", 3
	recorder := &stoppedConfigRuntime{composeRuntime: a.runtime}
	if rejectCandidate {
		recorder.reject = update.Deployment.Generation
	}
	a.runtime = recorder
	// An update that starts the deployment by mistake then fails without the full wait.
	shortVerification(t)
	return runTask(t, a, update), recorder.calls
}

func TestStoppedPlainConfigRecreatesProjectWithoutStarting(t *testing.T) {
	candidate := []stoppedConfigCall{{3, "pull --policy missing"}, {3, "stop"}, {3, "up --no-start --no-build --pull never"}}
	for _, test := range []struct {
		name       string
		reject     bool
		want       []stoppedConfigCall
		wantCode   string
		wantRecipe int64
	}{
		{name: "candidate applied", want: candidate, wantRecipe: 3},
		{
			name: "candidate rejected", reject: true, wantCode: "COMPOSE_FAILED", wantRecipe: 1,
			want: slices.Concat(candidate, []stoppedConfigCall{{1, "stop"}, {1, "up --no-start --no-build --pull missing"}}),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, _, install := testAgent(t)
			if result := runTask(t, a, install); !result.Success {
				t.Fatalf("install = %#v", result)
			}
			result, calls := applyConfigWhileStopped(t, a, install, test.reject)
			if !slices.Equal(calls, test.want) {
				t.Errorf("Compose commands = %v, want %v", calls, test.want)
			}
			if result.Success != (test.wantCode == "") || result.ErrorCode != test.wantCode || result.Report == nil || result.Report.State != "stopped" {
				t.Errorf("configuration code = %q, report = %+v, want code %q with a stopped report", result.ErrorCode, result.Report, test.wantCode)
			}
			if got := a.store.load(install.Deployment.ID).Runtime.Generation; got != test.wantRecipe {
				t.Errorf("active recipe generation = %d, want %d", got, test.wantRecipe)
			}
		})
	}
}

func TestStoppedManagedConfigRecreatesOnlyResidentsWithoutStarting(t *testing.T) {
	candidate := []stoppedConfigCall{
		{3, "pull --policy missing db"}, {3, "pull --policy missing migrate"}, {3, "pull --policy missing setup"}, {3, "pull --policy missing web"},
		{3, "stop"}, {3, "up --no-start --no-build --pull never --no-deps db web"},
	}
	for _, test := range []struct {
		name       string
		reject     bool
		want       []stoppedConfigCall
		wantCode   string
		wantRecipe int64
	}{
		{name: "candidate applied", want: candidate, wantRecipe: 3},
		{
			name: "candidate rejected", reject: true, wantCode: "COMPOSE_FAILED", wantRecipe: 1,
			want: slices.Concat(candidate, []stoppedConfigCall{{1, "stop"}, {1, "up --no-start --no-build --pull missing --no-deps db web"}}),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, docker, install := testStartup(t)
			docker.readyChecks = 1
			if result := runTask(t, a, install); !result.Success {
				t.Fatalf("install = %#v", result)
			}
			jobs := map[string]string{"setup": docker.running["setup"].ID, "migrate": docker.running["migrate"].ID}
			result, calls := applyConfigWhileStopped(t, a, install, test.reject)
			if !slices.Equal(calls, test.want) {
				t.Errorf("Compose commands = %v, want %v", calls, test.want)
			}
			if result.Success != (test.wantCode == "") || result.ErrorCode != test.wantCode || result.Report == nil || result.Report.State != "stopped" {
				t.Errorf("configuration code = %q, report = %+v, want code %q with a stopped report", result.ErrorCode, result.Report, test.wantCode)
			}
			if got := a.store.load(install.Deployment.ID).Runtime.Generation; got != test.wantRecipe {
				t.Errorf("active recipe generation = %d, want %d", got, test.wantRecipe)
			}
			for job, id := range jobs {
				if docker.running[job].ID != id || serviceReportFor(t, result.Report, job).State != "completed" {
					t.Errorf("completed job %s was not kept: container %+v", job, docker.running[job])
				}
			}
		})
	}
}
