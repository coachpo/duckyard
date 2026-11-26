package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

type startupDocker struct {
	testDocker
	running      map[string]container
	calls        []string
	readyChecks  int
	consecutive  int
	jobFailure   int
	afterUp      func(string)
	runtimeError string
	inspected    []string
}

func (d *startupDocker) compose(_ context.Context, _, _ string, _ int64, args ...string) ([]byte, error) {
	service := args[len(args)-1]
	d.calls = append(d.calls, strings.Join(args, " "))
	switch args[0] {
	case "up", "restart":
		current := container{ID: fmt.Sprintf("%s-%d", service, len(d.calls)), Name: "project-" + service + "-1", Service: service, State: "running"}
		switch service {
		case "db":
			current.Health = "starting"
			d.consecutive = 0
		case "setup", "migrate":
			if d.running["db"].Health != "healthy" {
				return nil, errors.New("test reached job before the database was healthy")
			}
			current.State = "exited"
			if service == "migrate" {
				current.ExitCode = d.jobFailure
			}
		case "web":
			if d.running["db"].Health != "healthy" || d.running["migrate"].State != "exited" || d.running["migrate"].ExitCode != 0 {
				return nil, errors.New("test reached app before the dependencies completed")
			}
			if d.runtimeError != "" {
				current.ID, current.State = strings.Repeat("a", 64), "created"
				d.running[service] = current
				return nil, dockerError{diagnostic: "compose command transcript"}
			}
		}
		d.running[service] = current
		if d.afterUp != nil {
			d.afterUp(service)
		}
	case "stop":
		for name, c := range d.running {
			c.State, c.Health = "exited", ""
			d.running[name] = c
		}
	case "down":
		clear(d.running)
	case "logs":
		return []byte(service + "-1 | database migration rejected password abc-def\n"), nil
	}
	return nil, nil
}

func (d *startupDocker) containers(context.Context, string, string, int64) ([]container, error) {
	if c := d.running["db"]; c.Health == "starting" {
		d.consecutive++
		if d.consecutive >= d.readyChecks {
			c.Health = "healthy"
			d.running["db"] = c
		}
	}
	var containers []container
	for _, c := range d.running {
		containers = append(containers, c)
	}
	return containers, nil
}

func (d *startupDocker) containerError(_ context.Context, _, id string) string {
	d.inspected = append(d.inspected, id)
	return d.runtimeError
}

type pendingHealthRuntime struct {
	*startupDocker
	service      string
	observations int
}

func (d *pendingHealthRuntime) containers(ctx context.Context, dir, project string, generation int64) ([]container, error) {
	rows, err := d.startupDocker.containers(ctx, dir, project, generation)
	for i := range rows {
		if c := &rows[i]; c.Service == d.service && c.State == "running" {
			d.observations++
			c.Health = ""
			if d.observations > 1 {
				c.Health = "healthy"
			}
		}
	}
	return rows, err
}

func testStartup(t *testing.T) (*agent, *startupDocker, model.Task) {
	t.Helper()
	a, _, task := testAgent(t)
	d := &startupDocker{running: make(map[string]container), readyChecks: 2}
	a.runtime = d
	job := apppackage.Service{
		Image: "example/app:v1.0.0", Restart: "no", Init: true,
		DependsOn: apppackage.Dependencies{"db": {Condition: apppackage.ServiceHealthy}},
	}
	migrate := job
	migrate.DependsOn = apppackage.Dependencies{
		"db": {Condition: apppackage.ServiceHealthy}, "setup": {Condition: apppackage.ServiceCompletedSuccessfully},
	}
	task.Plan.Compose.Services = map[string]apppackage.Service{
		"db": {
			Image: "example/db:v1.0.0", Restart: "unless-stopped",
			Healthcheck: &apppackage.Healthcheck{Test: []string{"CMD", "check"}},
		},
		"setup": job, "migrate": migrate,
		"web": {
			Image: "example/app:v1.0.0", Restart: "unless-stopped",
			DependsOn: apppackage.Dependencies{
				"db": {Condition: apppackage.ServiceHealthy}, "migrate": {Condition: apppackage.ServiceCompletedSuccessfully},
			},
			Mounts: []apppackage.Mount{{StorageID: "data", Target: "/var/lib/app"}},
		},
	}
	return a, d, task
}

func serviceReportFor(t *testing.T, report *model.InstanceReport, service string) model.ServiceReport {
	t.Helper()
	if report != nil {
		for _, item := range report.Services {
			if item.Service == service {
				return item
			}
		}
	}
	t.Fatalf("service %s absent from report %#v", service, report)
	return model.ServiceReport{}
}

func TestManagedStartupWaitsForDatabaseAndPreservesCompletedJobs(t *testing.T) {
	a, docker, install := testStartup(t)
	result := runTask(t, a, install)
	if !result.Success || result.Report.State != "running" {
		t.Fatalf("install = %#v, calls %v", result, docker.calls)
	}
	job := serviceReportFor(t, result.Report, "migrate")
	if job.State != "completed" || job.ExitCode == nil || *job.ExitCode != 0 || !job.Init {
		t.Fatalf("job report = %#v", job)
	}
	originalID := docker.running["migrate"].ID
	clearCalls := func() { docker.calls = nil }
	clearCalls()
	restart := install
	restart.OperationID, restart.Type, restart.Deployment.Generation = "op_restart", "restart", 2
	if result := runTask(t, a, restart); !result.Success {
		t.Fatalf("restart = %#v", result)
	}
	if expected := []string{"restart --no-deps db", "restart --no-deps web"}; !slices.Equal(docker.calls, expected) {
		t.Fatalf("restart commands = %v, want %v", docker.calls, expected)
	}
	clearCalls()
	stop := install
	stop.OperationID, stop.Type, stop.DesiredState, stop.Deployment.Generation = "op_stop", "stop", "stopped", 3
	if result := runTask(t, a, stop); !result.Success {
		t.Fatalf("stop = %#v", result)
	}
	start := install
	start.OperationID, start.Type, start.Deployment.Generation = "op_start", "start", 4
	if result := runTask(t, a, start); !result.Success || docker.running["migrate"].ID != originalID {
		t.Fatalf("start = %#v, calls %v", result, docker.calls)
	}
}

func TestManagedStartupWaitsForDeclaredHealthStatus(t *testing.T) {
	for _, name := range []string{"db", "web"} {
		t.Run(name, func(t *testing.T) {
			a, docker, task := testStartup(t)
			docker.readyChecks = 1
			service := task.Plan.Compose.Services[name]
			service.Healthcheck = &apppackage.Healthcheck{Test: []string{"CMD", "check"}}
			task.Plan.Compose.Services[name] = service
			pending := &pendingHealthRuntime{startupDocker: docker, service: name}
			a.runtime = pending

			result := runTask(t, a, task)
			if !result.Success || pending.observations < 2 {
				t.Fatalf("install = %#v, health observations = %d", result, pending.observations)
			}
			if report := serviceReportFor(t, result.Report, name); report.Health != "healthy" {
				t.Fatalf("service settled without passing health: %#v", report)
			}

			pending.observations = 0
			record := a.store.load(task.Deployment.ID)
			report, _ := a.inspect(t.Context(), a.projects, record, record.Runtime)
			if service := serviceReportFor(t, report, name); service.Health != "starting" {
				t.Fatalf("missing health status was not reported as pending: %#v", service)
			}
			failure := failedService(report, record.Runtime)
			if failure == nil || failure.detail.Service != name || failure.detail.Phase != "checking_health" ||
				failure.detail.Reason != "timeout" {
				t.Fatalf("pending health timeout did not identify the service: %#v", failure)
			}
		})
	}
}

func TestManagedStartupStillRejectsMissingInheritedHealthcheck(t *testing.T) {
	a, docker, task := testStartup(t)
	db := task.Plan.Compose.Services["db"]
	db.Healthcheck = nil
	task.Plan.Compose.Services["db"] = db
	a.runtime = &pendingHealthRuntime{startupDocker: docker, service: "db"}

	result := runTask(t, a, task)
	if result.Success || result.Failure == nil || result.Failure.Service != "db" ||
		result.Failure.Reason != "healthcheck_missing" || docker.running["migrate"].State != "" {
		t.Fatalf("install = %#v, calls %v", result, docker.calls)
	}
}

func TestManagedStartupReportsAndRetriesTheFailedJob(t *testing.T) {
	a, docker, install := testStartup(t)
	docker.jobFailure = 23
	install.Plan.SecretRefs = map[string]string{"DB_PASSWORD": "ref"}
	web := install.Plan.Compose.Services["web"]
	web.Environment = map[string]apppackage.EnvValue{"DB_PASSWORD": {SecretKey: "DB_PASSWORD"}}
	install.Plan.Compose.Services["web"] = web
	install.Secrets = map[string]string{"DB_PASSWORD": "abc-def"}
	result := runTask(t, a, install)
	failure := result.Failure
	if result.Success || failure == nil || failure.Service != "migrate" || failure.Phase != "applying" ||
		failure.Reason != "exit_nonzero" || failure.ExitCode == nil || *failure.ExitCode != 23 ||
		failure.Diagnostic != "database migration rejected password [redacted]" {
		t.Fatalf("install diagnostic = %#v", failure)
	}
	if _, started := docker.running["web"]; started {
		t.Fatal("a failed job launched its dependent")
	}
	if job := serviceReportFor(t, result.Report, "migrate"); job.State != "failed" || job.ExitCode == nil || *job.ExitCode != 23 {
		t.Fatalf("failed job report = %#v", job)
	}
	setupID, failedID := docker.running["setup"].ID, docker.running["migrate"].ID
	docker.jobFailure = 0
	start := install
	start.OperationID, start.Type, start.Deployment.Generation = "op_retry", "start", 2
	result = runTask(t, a, start)
	if !result.Success || docker.running["setup"].ID != setupID || docker.running["migrate"].ID == failedID ||
		!slices.Contains(docker.calls, "up --detach --no-deps --no-build --pull missing --force-recreate migrate") {
		t.Fatalf("retry = %#v, calls %v", result, docker.calls)
	}
}

func TestManagedStartupReportsSanitizedContainerRuntimeError(t *testing.T) {
	a, docker, task := testStartup(t)
	docker.runtimeError = "OCI runtime denied alpha-line\rbeta-line: " + strings.Repeat("界", 2000)
	docker.running["oneoff"] = container{
		ID: strings.Repeat("b", 64), Service: "web", State: "exited", Labels: composeOneOffLabel + "=True",
	}
	task.Plan.SecretRefs = map[string]string{"APP_SECRET": "ref"}
	web := task.Plan.Compose.Services["web"]
	web.Environment = map[string]apppackage.EnvValue{"APP_SECRET": {SecretKey: "APP_SECRET"}}
	task.Plan.Compose.Services["web"] = web
	task.Secrets = map[string]string{"APP_SECRET": "alpha-line\r\nbeta-line"}

	result := runTask(t, a, task)
	failure := result.Failure
	if result.Success || failure == nil || failure.Service != "web" || failure.Reason != "compose_failed" {
		t.Fatalf("result had wrong failure type: %v", result.ErrorCode)
	}
	if !slices.Equal(docker.inspected, []string{strings.Repeat("a", 64)}) {
		t.Fatalf("Docker inspect selected %v", docker.inspected)
	}
	const expected = "OCI runtime denied [redacted]\r[redacted]: "
	if !strings.HasPrefix(failure.Diagnostic, expected) || len(failure.Diagnostic) > 4096 ||
		strings.Contains(failure.Diagnostic, "compose command transcript") {
		t.Fatal("runtime diagnostic was missing, unredacted or unbounded")
	}
}

func TestManagedStartupReportingPreservesResidentExitCode(t *testing.T) {
	a, docker, task := testStartup(t)
	if result := runTask(t, a, task); !result.Success {
		t.Fatalf("install = %#v", result)
	}
	record := a.store.load(task.Deployment.ID)
	for _, state := range []string{"restarting", "dead"} {
		t.Run(state, func(t *testing.T) {
			web := docker.running["web"]
			web.State, web.ExitCode = state, 23
			docker.running["web"] = web
			report, _ := a.inspect(t.Context(), a.projects, record, record.Runtime)
			service := serviceReportFor(t, report, "web")
			if service.State != state || service.ExitCode == nil || *service.ExitCode != 23 {
				t.Fatalf("web state = %#v, want %s with exit code 23", service, state)
			}
			failure := failedService(report, record.Runtime)
			if failure == nil || failure.detail.Service != "web" || failure.detail.Phase != "checking_health" ||
				failure.detail.Reason != "exit_nonzero" || failure.detail.ExitCode == nil || *failure.detail.ExitCode != 23 {
				t.Fatalf("health gate failure = %#v, want the observed web exit", failure)
			}
		})
	}
}

func TestManagedStartupRecoversExitedJobWithoutRepeatingIt(t *testing.T) {
	for _, exitCode := range []int{0, 23} {
		t.Run(fmt.Sprint(exitCode), func(t *testing.T) {
			a, docker, install := testStartup(t)
			docker.jobFailure = exitCode
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			docker.afterUp = func(service string) {
				if service == "migrate" {
					cancel()
				}
			}
			if _, err := a.execute(ctx, install); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted install = %v", err)
			}
			migrationID := docker.running["migrate"].ID
			docker.afterUp = nil
			journal, err := openJournal(a.store.root)
			if err != nil {
				t.Fatal(err)
			}
			a.store = journal
			result := runTask(t, a, install)
			if result.Success != (exitCode == 0) || docker.running["migrate"].ID != migrationID {
				t.Fatalf("replayed install = %#v, calls %v", result, docker.calls)
			}
			if exitCode != 0 && (result.Failure == nil || result.Failure.Reason != "exit_nonzero" || docker.running["web"].State != "") {
				t.Fatalf("replayed failure = %#v, calls %v", result, docker.calls)
			}
		})
	}
}
