package agent

import (
	"context"
	"errors"
	"fmt"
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

type startupDocker struct {
	testDocker
	running         map[string]container
	calls           []string
	readyChecks     int
	consecutive     int
	jobFailure      int
	afterUp         func(string)
	failUp          func(string, int64) error
	beforeCommand   func(int64, []string) error
	applyGeneration map[string]int64
	publishedPorts  map[int64]map[string]int
	runtimeError    string
	inspected       []string
}

func (d *startupDocker) compose(_ context.Context, _, _ string, generation int64, args ...string) ([]byte, error) {
	service := args[len(args)-1]
	d.calls = append(d.calls, strings.Join(args, " "))
	if d.beforeCommand != nil {
		if err := d.beforeCommand(generation, args); err != nil {
			return nil, err
		}
	}
	switch args[0] {
	case "up", "restart":
		if d.failUp != nil {
			if err := d.failUp(service, generation); err != nil {
				return nil, err
			}
		}
		current := container{ID: fmt.Sprintf("%s-%d", service, len(d.calls)), Name: "project-" + service + "-1", Service: service, State: "running"}
		switch {
		case slices.Contains(args, "--no-start"):
			current.State = "created"
		case service == "db":
			current.Health = "starting"
			d.consecutive = 0
		case service == "setup" || service == "migrate":
			if d.running["db"].Health != "healthy" {
				return nil, errors.New("test reached job before the database was healthy")
			}
			current.State = "exited"
			if service == "migrate" {
				current.ExitCode = d.jobFailure
			}
		case service == "web":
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
		if d.applyGeneration != nil {
			d.applyGeneration[service] = generation
		}
		if port := d.publishedPorts[generation][service]; port != 0 && current.State == "running" {
			for owner, peer := range d.running {
				if owner != service && peer.State == "running" && d.publishedPorts[d.applyGeneration[owner]][owner] == port {
					current.State = "created"
					d.running[service] = current
					return nil, dockerError{diagnostic: fmt.Sprintf("port is already allocated: %d by %s", port, owner)}
				}
			}
		}
		if d.afterUp != nil {
			d.afterUp(service)
		}
	case "stop":
		for name, c := range d.running {
			if len(args) > 1 && !slices.Contains(args[1:], name) {
				continue
			}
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
		if port := d.publishedPorts[d.applyGeneration[c.Service]][c.Service]; port != 0 && c.State == "running" {
			c.Publishers = []publishedPort{{Number: port, Protocol: "tcp"}}
		}
		containers = append(containers, c)
	}
	return containers, nil
}

func (d *startupDocker) containerError(_ context.Context, _, id string) string {
	d.inspected = append(d.inspected, id)
	return d.runtimeError
}

func (*startupDocker) removeOneOffs(context.Context, string, string) error { return nil }

func (d *startupDocker) configuredPorts(_ context.Context, _, id string) ([]publishedPort, error) {
	for name, c := range d.running {
		if c.ID == id {
			if port := d.publishedPorts[d.applyGeneration[name]][name]; port != 0 {
				return []publishedPort{{Number: port, Protocol: "tcp"}}, nil
			}
			return nil, nil
		}
	}
	return nil, errors.New("no such container")
}

type pendingHealthRuntime struct {
	composeRuntime
	service      string
	observations int
}

func (d *pendingHealthRuntime) containers(ctx context.Context, dir, project string, generation int64) ([]container, error) {
	rows, err := d.composeRuntime.containers(ctx, dir, project, generation)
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

type observedStartup struct {
	*startupDocker
	observe func([]container)
}

func (d observedStartup) containers(ctx context.Context, dir, project string, generation int64) ([]container, error) {
	rows, err := d.startupDocker.containers(ctx, dir, project, generation)
	d.observe(rows)
	return rows, err
}

func TestInitRequiresSimultaneouslyReadyDependencies(t *testing.T) {
	a, docker, task := testStartup(t)
	docker.readyChecks = 1
	task.Plan.Compose.Services["cache"] = task.Plan.Compose.Services["db"]
	task.Plan.Compose.Services["setup"].DependsOn["cache"] = apppackage.Dependency{Condition: apppackage.ServiceHealthy}
	samples := 0
	a.runtime = observedStartup{docker, func(rows []container) {
		samples++
		for i := range rows {
			switch rows[i].Service {
			case "cache":
				rows[i].Health = "healthy"
				if samples > 1 {
					rows[i].Health = "unhealthy"
				}
			case "db":
				if samples == 1 {
					rows[i].Health = "starting"
				}
			}
		}
	}}
	shortVerification(t)
	result := runTask(t, a, task)
	if result.Failure == nil || result.Failure.Service != "cache" || result.Failure.Phase != "applying" || docker.running["setup"].ID != "" {
		t.Fatalf("started without a jointly ready observation: %v", docker.calls)
	}
}

func TestResumingAnExistingInitDoesNotRepeatItsFailure(t *testing.T) {
	a, docker, task := testStartup(t)
	docker.readyChecks = 1
	docker.running["migrate"] = container{ID: "existing", Service: "migrate", State: "running"}
	task.Type, task.OperationID = "start", "op_resume"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observations := 0
	a.runtime = observedStartup{docker, func(rows []container) {
		if docker.running["setup"].State == "exited" {
			observations++
			if observations == 3 {
				cancel()
			}
		}
	}}
	if _, err := a.execute(ctx, task); !errors.Is(err, context.Canceled) {
		t.Fatal("expected interruption while awaiting initialization")
	}
	docker.running["migrate"] = container{ID: "existing", Service: "migrate", State: "exited", ExitCode: 23}
	a.runtime = docker
	j, err := openJournal(a.store.root)
	if err != nil {
		t.Fatal(err)
	}
	a.store = j
	result := runTask(t, a, task)
	if result.Failure == nil || result.Failure.Service != "migrate" || result.Failure.ExitCode == nil ||
		*result.Failure.ExitCode != 23 || docker.running["migrate"].ID != "existing" {
		t.Fatalf("replayed existing job: %v", docker.calls)
	}
	task.OperationID, task.Deployment.Generation = "op_retry", 2
	if !runTask(t, a, task).Success || docker.running["migrate"].ID == "existing" {
		t.Fatal("explicit retry did not run the failed job")
	}
}

func TestInitReplacementIsNotStartedAgain(t *testing.T) {
	a, docker, task := testStartup(t)
	writeStoredFile(t, filepath.Join(a.projects, task.Deployment.ID), "data")
	docker.readyChecks = 1
	docker.running["old"] = container{ID: "old", Service: "migrate", State: "exited", ExitCode: 23}
	docker.running["migrate"] = container{ID: "replacement", Service: "migrate", State: "exited"}
	record := deploymentRecord{Deployment: task.Deployment, Operation: receipt{ID: task.OperationID, Phase: "applying", InitAttempts: map[string]string{"migrate": "old"}}}
	if err := a.store.store(record); err != nil {
		t.Fatal(err)
	}
	shortVerification(t)
	runTask(t, a, task)
	if docker.running["migrate"].ID != "replacement" {
		t.Fatalf("completed replacement was rerun: %v", docker.calls)
	}
}

func TestRecoveryObservationFailureDoesNotBlameAJob(t *testing.T) {
	a, _, task := testStartup(t)
	writeStoredFile(t, filepath.Join(a.projects, task.Deployment.ID), "data")
	record := deploymentRecord{Deployment: task.Deployment, Operation: receipt{
		ID: task.OperationID, Phase: "applying", InitAttempts: map[string]string{"migrate": "", "setup": ""},
	}}
	if err := a.store.store(record); err != nil {
		t.Fatal(err)
	}
	a.runtime = samplingRuntime{onContainers: func() error { return errors.New("project unavailable") }}
	result := runTask(t, a, task)
	if result.ErrorCode != "HEALTH_CHECK_FAILED" || result.Failure != nil {
		t.Fatalf("project-wide read failure: code=%q attributed=%t", result.ErrorCode, result.Failure != nil)
	}
}

func TestResumedInitFailurePrecedesPortReconciliation(t *testing.T) {
	a, docker, task := testStartup(t)
	task.Type = "start"
	addStartupPublishedPorts(task.Plan, map[string]int{"web": 18081})
	docker.running["migrate"] = container{ID: "new", Service: "migrate", State: "exited", ExitCode: 23}
	docker.running["db"] = container{ID: "db", Service: "db", State: "running", Publishers: []publishedPort{{Number: 18081, Protocol: "tcp"}}}
	docker.beforeCommand = func(_ int64, args []string) error {
		if args[0] == "stop" {
			return dockerError{}
		}
		return nil
	}
	record := deploymentRecord{Deployment: task.Deployment, Runtime: &recipe{Plan: task.Plan, Generation: 1},
		Operation: receipt{ID: task.OperationID, Phase: "applying", InitAttempts: map[string]string{"migrate": ""}}}
	if err := a.store.store(record); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(a.projects, task.Deployment.ID)
	writeStoredFile(t, dir, "data")
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f := runTask(t, a, task).Failure
	if f == nil || f.Service != "migrate" || f.ExitCode == nil || *f.ExitCode != 23 || slices.Contains(docker.calls, "stop db") {
		t.Fatalf("port reconciliation hid the failed attempt: %v", docker.calls)
	}
}

func TestFailureDiagnosticsMaskOverlappingFragmentsAndPreserveService(t *testing.T) {
	a, docker, task := testAgent(t)
	record := deploymentRecord{Deployment: task.Deployment, Redact: []string{"we\nprefix=X\nXYZ-payload"}}
	docker.instances = []container{{ID: strings.Repeat("a", 64), Name: "project-web-1", Service: "web", State: "exited"}}
	docker.logs = "web-1 | failed prefix=XYZ-payload\n"
	for _, runtimeErr := range []string{"", "failed prefix=XYZ-payload"} {
		a.runtime = runtimeWithContainerErrors{docker, map[string]string{docker.instances[0].ID: runtimeErr}}
		f := model.OperationFailure{Service: "web"}
		a.captureFailureDiagnostic(t.Context(), "", record, &recipe{Plan: task.Plan}, &f)
		if f.Diagnostic != "failed [redacted]" {
			t.Errorf("missing or partly exposed diagnostic: container error=%t", runtimeErr != "")
		}
	}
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
			pending := &pendingHealthRuntime{composeRuntime: docker, service: name}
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

func TestPlainStartupWaitsForDeclaredHealthStatus(t *testing.T) {
	a, docker, task := testAgent(t)
	service := task.Plan.Compose.Services["web"]
	service.Healthcheck = &apppackage.Healthcheck{Test: []string{"CMD", "check"}}
	task.Plan.Compose.Services["web"] = service
	pending := &pendingHealthRuntime{composeRuntime: docker, service: "web"}
	a.runtime = pending

	result := runTask(t, a, task)
	if !result.Success || result.Report == nil || result.Report.Health != "healthy" || pending.observations < 2 {
		t.Fatalf("install settled before declared healthcheck: success=%t report=%+v observations=%d", result.Success, result.Report, pending.observations)
	}
	if report := serviceReportFor(t, result.Report, "web"); report.Health != "healthy" {
		t.Fatalf("service report did not reflect the declared healthcheck: %+v", report)
	}

	pending.observations = 0
	record := a.store.load(task.Deployment.ID)
	report, _ := a.inspect(t.Context(), a.projects, record, record.Runtime)
	if report == nil || report.State != "running" || report.Health != "starting" || serviceReportFor(t, report, "web").Health != "starting" {
		t.Fatalf("pending declared healthcheck was not reported as starting: %+v", report)
	}
}

func TestManagedStartupStillRejectsMissingInheritedHealthcheck(t *testing.T) {
	a, docker, task := testStartup(t)
	db := task.Plan.Compose.Services["db"]
	db.Healthcheck = nil
	task.Plan.Compose.Services["db"] = db
	a.runtime = &pendingHealthRuntime{composeRuntime: docker, service: "db"}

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

func TestManagedConfigRollbackRestoresPartialDeployment(t *testing.T) {
	for _, test := range []struct {
		name             string
		dbRunning        bool
		interrupt        bool
		priorDBUnhealthy bool
	}{
		{name: "partial deployment with pruned init dependency", dbRunning: true},
		{name: "partial deployment after Agent restart", dbRunning: true, interrupt: true},
		{name: "no running residents after Agent restart", interrupt: true},
		{name: "unhealthy running dependency", dbRunning: true, priorDBUnhealthy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, docker, install := testStartup(t)
			docker.readyChecks = 1
			docker.jobFailure = 23
			docker.applyGeneration = make(map[string]int64)
			original, candidate := "original", "candidate"
			db := install.Plan.Compose.Services["db"]
			db.Environment = map[string]apppackage.EnvValue{"APP_CONFIG": {Literal: &original}}
			install.Plan.Compose.Services["db"] = db
			install.Plan.Compose.Services["aux"] = apppackage.Service{Image: db.Image, Restart: db.Restart}
			client := install.Plan.Compose.Services["aux"]
			client.Environment = db.Environment
			client.DependsOn = apppackage.Dependencies{"setup": {Condition: apppackage.ServiceCompletedSuccessfully}}
			if test.priorDBUnhealthy {
				client.DependsOn["db"] = apppackage.Dependency{Condition: apppackage.ServiceHealthy}
			}
			install.Plan.Compose.Services["client"] = client
			if result := runTask(t, a, install); result.ErrorCode != "HEALTH_CHECK_FAILED" ||
				result.Failure == nil || result.Failure.Service != "migrate" {
				t.Fatalf("expected partial installation, got %+v", result)
			}
			for _, service := range []string{"aux", "client", "db"} {
				if service != "aux" && test.dbRunning {
					continue
				}
				c := docker.running[service]
				c.State, c.Health = "exited", ""
				docker.running[service] = c
			}
			markDBUnhealthy := func() {
				db := docker.running["db"]
				db.Health = "unhealthy"
				docker.running["db"] = db
			}
			if test.priorDBUnhealthy {
				markDBUnhealthy()
			}
			oldMigration := docker.running["migrate"].ID
			update := install
			update.OperationID, update.Type, update.Deployment.Generation = "op_config", "apply_config", 2
			update.Plan.Compose.Services = maps.Clone(install.Plan.Compose.Services)
			db.Environment = map[string]apppackage.EnvValue{"APP_CONFIG": {Literal: &candidate}}
			update.Plan.Compose.Services["db"] = db
			client.Environment = db.Environment
			update.Plan.Compose.Services["client"] = client
			var candidateMigration string
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			docker.afterUp = func(service string) {
				if service == "db" && test.priorDBUnhealthy && docker.applyGeneration[service] == 1 {
					markDBUnhealthy()
				}
				if service == "client" && test.dbRunning && docker.applyGeneration[service] == 1 && docker.applyGeneration["db"] != 1 {
					t.Error("rollback applied the client before its database")
				}
				if service != "migrate" {
					return
				}
				if candidateMigration != "" {
					t.Error("rollback or resume reran the failed initialization")
				}
				candidateMigration = docker.running[service].ID
				if docker.applyGeneration["db"] != 2 || docker.running["aux"].State != "running" {
					t.Error("candidate did not apply before initialization failed")
				}
				if test.interrupt {
					cancel()
				} else if !test.priorDBUnhealthy {
					delete(docker.running, "setup")
				}
			}
			if test.interrupt {
				if result, err := a.execute(ctx, update); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted configuration returned %+v, %v", result, err)
				}
				journal, err := openJournal(a.store.root)
				if err != nil {
					t.Fatal(err)
				}
				a.store = journal
			}
			result := runTask(t, a, update)
			failure := result.Failure
			if result.Success || result.ErrorCode != "HEALTH_CHECK_FAILED" || failure == nil ||
				failure.Service != "migrate" || failure.ExitCode == nil || *failure.ExitCode != 23 {
				t.Fatalf("configuration failure should survive rollback, got code=%q failure=%+v client generation=%d", result.ErrorCode, failure, docker.applyGeneration["client"])
			}
			for _, service := range []string{"aux", "client", "db"} {
				wantRunning := service != "aux" && test.dbRunning
				if docker.applyGeneration[service] != 1 || (docker.running[service].State == "running") != wantRunning {
					t.Fatalf("rollback did not restore %s definition and state: generation=%v, container=%+v", service, docker.applyGeneration[service], docker.running[service])
				}
			}
			if candidateMigration == "" || candidateMigration == oldMigration || docker.running["migrate"].ID != candidateMigration ||
				serviceReportFor(t, result.Report, "migrate").State != "failed" || serviceReportFor(t, result.Report, "web").State != "pending" {
				t.Fatalf("rollback did not preserve initialization outcome and gating: %+v", result.Report)
			}
			if test.priorDBUnhealthy && serviceReportFor(t, result.Report, "db").Health != "unhealthy" {
				t.Fatalf("rollback did not preserve the observed unhealthy dependency: %+v", result.Report)
			}
		})
	}
}

func addStartupPublishedPorts(plan apppackage.Plan, bindings map[string]int) {
	for service, port := range bindings {
		definition, exists := plan.Compose.Services[service]
		if !exists {
			definition = apppackage.Service{Image: "example/app:v1.0.0", Restart: "unless-stopped"}
		}
		definition.Ports = []apppackage.Port{{Host: "127.0.0.1", Published: port, Target: 80, Protocol: "tcp"}}
		plan.Compose.Services[service] = definition
	}
}

func TestManagedConfigResumesInitAfterPortTransfer(t *testing.T) {
	a, docker, install := testStartup(t)
	docker.readyChecks = 1
	docker.jobFailure = 23
	docker.applyGeneration = make(map[string]int64)
	docker.publishedPorts = map[int64]map[string]int{
		1: {"a": 18081, "db": 18082},
		2: {"a": 18082, "db": 18081},
	}
	addStartupPublishedPorts(install.Plan, docker.publishedPorts[1])
	if result := runTask(t, a, install); result.Failure == nil || result.Failure.Service != "migrate" {
		t.Fatalf("expected a partial install, got %+v", result)
	}
	update := install
	update.OperationID, update.Type, update.Deployment.Generation = "op_config", "apply_config", 2
	update.Plan.Compose.Services = maps.Clone(install.Plan.Compose.Services)
	addStartupPublishedPorts(update.Plan, docker.publishedPorts[2])
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	docker.afterUp = func(service string) {
		if service == "migrate" {
			job := docker.running[service]
			job.State, job.ExitCode = "running", 0
			docker.running[service] = job
			cancel()
		}
	}
	if _, err := a.execute(ctx, update); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted configuration returned %v", err)
	}
	jobID := docker.running["migrate"].ID
	if docker.running["migrate"].State != "running" || docker.applyGeneration["db"] != 2 {
		t.Fatal("candidate did not transfer the ports and start migration before interruption")
	}
	docker.beforeCommand = func(_ int64, args []string) error {
		if args[0] == "stop" && slices.Contains(args[1:], "db") {
			job := docker.running["migrate"]
			job.State, job.ExitCode = "exited", 23
			docker.running["migrate"] = job
		}
		return nil
	}
	docker.afterUp = func(service string) {
		if job := docker.running["migrate"]; service == "db" && job.State == "running" {
			job.State = "exited"
			docker.running["migrate"] = job
		}
	}
	journal, err := openJournal(a.store.root)
	if err != nil {
		t.Fatal(err)
	}
	a.store = journal
	result := runTask(t, a, update)
	if job := docker.running["migrate"]; !result.Success || job.ID != jobID || job.ExitCode != 0 {
		t.Fatalf("resumed configuration did not preserve the running migration: code=%q job=%+v", result.ErrorCode, job)
	}
}

func TestManagedStartReclaimsPortsAfterFailedConfigRollback(t *testing.T) {
	t.Run("running holder", func(t *testing.T) { testManagedStartReclaimsPorts(t, false) })
	t.Run("restarting holder without a live binding", func(t *testing.T) { testManagedStartReclaimsPorts(t, true) })
}

func testManagedStartReclaimsPorts(t *testing.T, restarting bool) {
	t.Helper()
	a, docker, install := testStartup(t)
	docker.readyChecks = 1
	docker.jobFailure = 23
	docker.applyGeneration = make(map[string]int64)
	docker.publishedPorts = map[int64]map[string]int{
		1: {"a": 18081, "b": 18082},
		2: {"a": 18083, "b": 18081},
	}
	addStartupPublishedPorts(install.Plan, docker.publishedPorts[1])
	if result := runTask(t, a, install); result.Failure == nil || result.Failure.Service != "migrate" {
		t.Fatalf("expected a partial install, got %+v", result)
	}
	setupID := docker.running["setup"].ID
	update := install
	update.OperationID, update.Type, update.Deployment.Generation = "op_config", "apply_config", 2
	update.Plan.Compose.Services = maps.Clone(install.Plan.Compose.Services)
	addStartupPublishedPorts(update.Plan, docker.publishedPorts[2])
	docker.beforeCommand = func(generation int64, _ []string) error {
		if generation == 1 {
			return dockerError{diagnostic: "docker unavailable during rollback"}
		}
		return nil
	}
	if result := runTask(t, a, update); result.ErrorCode != "ROLLBACK_FAILED" ||
		docker.applyGeneration["b"] != 2 || docker.running["b"].State != "running" {
		t.Fatalf("expected rollback failure with candidate B still running, got %q", result.ErrorCode)
	}
	docker.beforeCommand = nil
	docker.jobFailure = 0
	if restarting {
		b := docker.running["b"]
		b.State = "restarting"
		docker.running["b"] = b
		docker.beforeCommand = func(_ int64, args []string) error {
			if b := docker.running["b"]; args[0] == "up" && b.State == "restarting" {
				b.State = "running"
				docker.running["b"] = b
			}
			return nil
		}
	}
	start := install
	start.OperationID, start.Type, start.Deployment.Generation = "op_start", "start", 3
	if result := runTask(t, a, start); !result.Success {
		t.Fatalf("Start after rollback failed to reclaim the old port: %q", result.ErrorCode)
	}
	for _, name := range []string{"a", "b"} {
		if docker.applyGeneration[name] != 1 || docker.running[name].State != "running" {
			t.Errorf("%s did not resume from the previous recipe: generation=%d state=%s", name, docker.applyGeneration[name], docker.running[name].State)
		}
	}
	if docker.running["setup"].ID != setupID {
		t.Fatal("Start reran completed initialization")
	}
}

func TestManagedConfigAppliesReassignedPorts(t *testing.T) {
	for _, candidate := range []struct {
		name  string
		ports map[string]int
	}{
		{"take a later service's port", map[string]int{"a": 18082, "b": 18083}},
		{"swap two ports", map[string]int{"a": 18082, "b": 18081}},
	} {
		t.Run(candidate.name, func(t *testing.T) {
			a, docker, install := testStartup(t)
			docker.readyChecks = 1
			docker.applyGeneration = make(map[string]int64)
			docker.publishedPorts = map[int64]map[string]int{1: {"a": 18081, "b": 18082}, 2: candidate.ports}
			addStartupPublishedPorts(install.Plan, docker.publishedPorts[1])
			if result := runTask(t, a, install); !result.Success {
				t.Fatalf("install failed: %q", result.ErrorCode)
			}
			setupID := docker.running["setup"].ID
			update := install
			update.OperationID, update.Type, update.Deployment.Generation = "op_config", "apply_config", 2
			update.Plan.Compose.Services = maps.Clone(install.Plan.Compose.Services)
			addStartupPublishedPorts(update.Plan, candidate.ports)
			if result := runTask(t, a, update); !result.Success {
				t.Fatalf("configuration with unique final ports failed: %q", result.ErrorCode)
			}
			for service := range candidate.ports {
				if docker.applyGeneration[service] != 2 || docker.running[service].State != "running" {
					t.Errorf("%s did not start on its candidate port: generation=%d, state=%s", service, docker.applyGeneration[service], docker.running[service].State)
				}
			}
			if docker.running["setup"].ID != setupID {
				t.Fatal("port reassignment reran completed initialization")
			}
		})
	}
}

func TestManagedConfigRollbackReclaimsPortFromAnotherService(t *testing.T) {
	a, docker, install := testStartup(t)
	docker.readyChecks = 1
	docker.jobFailure = 23
	docker.applyGeneration = make(map[string]int64)
	docker.publishedPorts = map[int64]map[string]int{
		1: {"a": 18081, "b": 18082},
		2: {"a": 18083, "b": 18081},
	}
	addStartupPublishedPorts(install.Plan, docker.publishedPorts[1])
	if result := runTask(t, a, install); result.Failure == nil || result.Failure.Service != "migrate" {
		t.Fatalf("expected a partial install with failed initialization, got %+v", result)
	}
	setupID := docker.running["setup"].ID
	update := install
	update.OperationID, update.Type, update.Deployment.Generation = "op_config", "apply_config", 2
	update.Plan.Compose.Services = maps.Clone(install.Plan.Compose.Services)
	addStartupPublishedPorts(update.Plan, docker.publishedPorts[2])
	docker.afterUp = func(service string) {
		if service == "migrate" && (docker.applyGeneration["a"] != 2 || docker.applyGeneration["b"] != 2 ||
			docker.running["a"].State != "running" || docker.running["b"].State != "running") {
			t.Fatal("candidate must have transferred the port before initialization fails")
		}
	}
	result := runTask(t, a, update)
	if result.Success || result.ErrorCode != "HEALTH_CHECK_FAILED" || result.Failure == nil || result.Failure.Service != "migrate" {
		t.Fatalf("expected the original initialization failure after rollback, got %q (a=%q, b=%q)", result.ErrorCode, docker.running["a"].State, docker.running["b"].State)
	}
	for _, service := range []string{"a", "b"} {
		if docker.applyGeneration[service] != 1 || docker.running[service].State != "running" {
			t.Fatalf("%s did not resume on its old port from recipe 1: generation=%d, state=%s", service, docker.applyGeneration[service], docker.running[service].State)
		}
	}
	if docker.running["setup"].ID != setupID || serviceReportFor(t, result.Report, "web").State != "pending" {
		t.Fatalf("rollback did not preserve completed initialization and service gating: %+v", result.Report)
	}
}

func TestManagedConfigRollbackRestoresPreviouslyRunningUnhealthyDeployment(t *testing.T) {
	a, docker, install := testStartup(t)
	docker.readyChecks = 1
	docker.applyGeneration = make(map[string]int64)
	client := apppackage.Service{
		Image: "example/app:v1.0.0", Restart: "unless-stopped",
		DependsOn: apppackage.Dependencies{"db": {Condition: apppackage.ServiceHealthy}},
	}
	install.Plan.Compose.Services["client"] = client
	install.Plan.Compose.Services["z-web"] = install.Plan.Compose.Services["web"]
	delete(install.Plan.Compose.Services, "web")
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install failed: %q", result.ErrorCode)
	}
	setDBUnhealthy := func() {
		db := docker.running["db"]
		db.Health = "unhealthy"
		docker.running["db"] = db
	}
	setDBUnhealthy()
	migrationID := docker.running["migrate"].ID

	update := install
	update.OperationID, update.Type, update.Deployment.Generation = "op_config", "apply_config", 2
	update.Plan.Compose.Services = maps.Clone(install.Plan.Compose.Services)
	value := "candidate"
	client.Environment = map[string]apppackage.EnvValue{"SETTING": {Literal: &value}}
	update.Plan.Compose.Services["client"] = client
	docker.afterUp = func(service string) {
		if service == "db" && docker.applyGeneration[service] == 1 {
			setDBUnhealthy()
		}
	}
	docker.failUp = func(service string, generation int64) error {
		if service == "z-web" && generation == 2 {
			if docker.applyGeneration["client"] != 2 {
				t.Fatal("candidate must have changed the client before the later service fails")
			}
			return dockerError{diagnostic: "candidate service could not start"}
		}
		return nil
	}
	result := runTask(t, a, update)
	if result.Success || result.ErrorCode != "COMPOSE_FAILED" || result.Failure == nil || result.Failure.Service != "z-web" || docker.applyGeneration["client"] != 1 {
		t.Fatalf("rollback did not restore the client and preserve the original failure: code=%q client generation=%d failure=%+v", result.ErrorCode, docker.applyGeneration["client"], result.Failure)
	}
	if serviceReportFor(t, result.Report, "client").State != "running" || serviceReportFor(t, result.Report, "db").Health != "unhealthy" ||
		docker.running["migrate"].ID != migrationID {
		t.Fatalf("rollback did not restore the former running state and preserve initialization: %+v", result.Report)
	}
}

func TestManagedConfigRollbackKeepsOriginalFailureWhenProbeWasFailing(t *testing.T) {
	a, docker, install := testStartup(t)
	docker.readyChecks = 1
	docker.applyGeneration = make(map[string]int64)
	var status atomic.Int32
	status.Store(http.StatusNoContent)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) }))
	t.Cleanup(server.Close)
	address := server.Listener.Addr().(*net.TCPAddr)
	app := install.Plan.Compose.Services["web"]
	app.Ports = []apppackage.Port{{Host: address.IP.String(), Published: address.Port, Target: 80, Protocol: "tcp"}}
	install.Plan.Compose.Services["web"] = app
	install.Plan.Health = &apppackage.Probe{Service: "web", Host: address.IP.String(), Port: address.Port, Path: "/", IntervalSeconds: 30, TimeoutSeconds: 5}
	if result := runTask(t, a, install); !result.Success {
		t.Fatalf("install failed: %q", result.ErrorCode)
	}
	// Docker still reports every resident as ready, but the application stopped answering.
	status.Store(http.StatusServiceUnavailable)
	shortVerification(t)

	update := install
	update.OperationID, update.Type, update.Deployment.Generation = "op_config", "apply_config", 2
	update.Plan.Compose.Services = maps.Clone(install.Plan.Compose.Services)
	docker.failUp = func(service string, generation int64) error {
		if service == "web" && generation == 2 {
			return dockerError{diagnostic: "candidate service could not start"}
		}
		return nil
	}
	// The startup fake rejects starting web before the restored database is healthy again.
	result := runTask(t, a, update)
	if result.ErrorCode != "COMPOSE_FAILED" || result.Failure == nil || result.Failure.Service != "web" || docker.applyGeneration["web"] != 1 {
		t.Fatalf("rollback did not keep the original failure: code=%q failure=%+v web generation=%d", result.ErrorCode, result.Failure, docker.applyGeneration["web"])
	}
	if serviceReportFor(t, result.Report, "web").State != "running" || serviceReportFor(t, result.Report, "db").Health != "healthy" {
		t.Fatalf("rollback did not restore the previous residents in order: %+v", result.Report)
	}
}

func TestHealthBaselineKeepsTheFullCheckForSlowProbes(t *testing.T) {
	saved := baselineProbeLimit
	baselineProbeLimit = 100 * time.Millisecond
	t.Cleanup(func() { baselineProbeLimit = saved })
	probe := func(handler http.HandlerFunc) *apppackage.Probe {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		address := server.Listener.Addr().(*net.TCPAddr)
		return &apppackage.Probe{Host: address.IP.String(), Port: address.Port, Path: "/", IntervalSeconds: 30, TimeoutSeconds: 10}
	}
	// The package allows 10 s, so an answer slower than the baseline bound is not a failure.
	slow := probe(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if !probeBaseline(t.Context(), slow) {
		t.Fatal("a probe cut short by the baseline bound relaxed the rollback check")
	}
	failing := probe(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	if probeBaseline(t.Context(), failing) {
		t.Fatal("a failing probe was taken as healthy")
	}
}

func TestFailedServiceNamesTheFailingPrerequisiteFirst(t *testing.T) {
	exit := 1
	plan := apppackage.Plan{Compose: apppackage.Composition{Services: map[string]apppackage.Service{
		"app": {DependsOn: apppackage.Dependencies{"db": {Condition: apppackage.ServiceStarted}}},
		"db":  {},
	}}}
	report := &model.InstanceReport{Services: []model.ServiceReport{
		{Service: "app", State: "restarting", ExitCode: &exit},
		{Service: "db", State: "restarting", ExitCode: &exit},
	}}
	if failure := failedService(report, &recipe{Plan: plan}); failure == nil || failure.detail.Service != "db" {
		t.Fatalf("failure = %+v, want the database that app depends on", failure)
	}
}

func TestFailureDiagnosticKeepsTheOrderTheServiceWrote(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	id := strings.Repeat("c", 64)
	// Without Docker timestamps, the tail would be ordered by the application's own
	// stamps and an unstamped panic would move ahead of the lines before it.
	fakeDocker := `#!/bin/sh
shift 4
case "$*" in
  *' ps --all --no-trunc --format '*)
    printf '%s\n' '{"ID":"` + id + `","Name":"dy-test-web-1","Service":"web","State":"restarting","Health":"","OneOff":"False","ExitCode":1,"Publishers":[]}' ;;
  *' logs --no-color --timestamps --tail 6 web')
    printf '%s\n' 'web-1  | 2026-12-11T10:00:00.000000001Z 2026-12-11T09:59:59Z INFO starting' \
      'web-1  | 2026-12-11T10:00:00.000000002Z 2026-12-11T09:59:59.5Z ERROR cannot open the database' \
      'web-1  | 2026-12-11T10:00:00.000000003Z panic: no database' ;;
  *' logs --no-color --tail 6 web')
    printf '%s\n' 'web-1  | 2026-12-11T09:59:59Z INFO starting' 'web-1  | 2026-12-11T09:59:59.5Z ERROR cannot open the database' \
      'web-1  | panic: no database' ;;
  'container inspect --format {{json .State.Error}} '*) printf '""\n' ;;
  *) exit 1 ;;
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
	a := &agent{runtime: docker{socket: filepath.Join(dir, "unused.sock"), config: dir, lock: lock}}
	record := deploymentRecord{Deployment: model.Deployment{ComposeProject: "dy-test"}}
	candidate := &recipe{Generation: 1, Plan: apppackage.Plan{Compose: apppackage.Composition{Services: map[string]apppackage.Service{"web": {}}}}}
	failure := &model.OperationFailure{Service: "web"}
	a.captureFailureDiagnostic(t.Context(), dir, record, candidate, failure)
	starting, failed, panicked := strings.Index(failure.Diagnostic, "INFO starting"), strings.Index(failure.Diagnostic, "ERROR cannot open"), strings.Index(failure.Diagnostic, "panic:")
	if starting < 0 || !(starting < failed && failed < panicked) {
		t.Fatalf("diagnostic reordered the service output: %q", failure.Diagnostic)
	}
}

func TestManagedStartupReportsSanitizedContainerRuntimeError(t *testing.T) {
	a, docker, task := testStartup(t)
	docker.runtimeError = "OCI runtime denied alpha-line\rbeta-line: " + strings.Repeat("界", 2000)
	docker.running["oneoff"] = container{
		ID: strings.Repeat("b", 64), Service: "web", State: "exited", OneOff: "True",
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
	for _, tc := range []struct {
		name        string
		exitCode    int
		unhealthyDB bool
		rejectDB    bool
	}{
		{name: "completed"},
		{name: "failed", exitCode: 23},
		{name: "failed before dependency outage", exitCode: 23, unhealthyDB: true},
		{name: "failed before dependency command failure", exitCode: 23, rejectDB: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exitCode := tc.exitCode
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
			if tc.rejectDB {
				docker.failUp = func(name string, _ int64) error {
					if name == "db" {
						return dockerError{}
					}
					return nil
				}
			}
			if tc.unhealthyDB {
				// A prerequisite that later becomes unhealthy must not hide the
				// outcome of the job that ran before the interruption.
				docker.afterUp = func(service string) {
					if service == "db" {
						db := docker.running["db"]
						db.Health = "unhealthy"
						docker.running["db"] = db
					}
				}
			}
			result := runTask(t, a, install)
			if result.Success != (exitCode == 0) || docker.running["migrate"].ID != migrationID {
				t.Fatalf("replayed install = %#v, calls %v", result, docker.calls)
			}
			if exitCode != 0 && (result.Failure == nil || result.Failure.Service != "migrate" ||
				result.Failure.Reason != "exit_nonzero" || result.Failure.ExitCode == nil || *result.Failure.ExitCode != exitCode ||
				docker.running["web"].State != "") {
				t.Fatalf("wrong initialization failure after replay, calls %v", docker.calls)
			}
			if tc.unhealthyDB {
				install.OperationID, install.Type, install.Deployment.Generation = "op_retry", "start", 2
				retry := runTask(t, a, install)
				if retry.Success || retry.Failure == nil || retry.Failure.Service != "db" || retry.Failure.Reason != "unhealthy" ||
					docker.running["migrate"].ID != migrationID {
					t.Fatalf("retry bypassed unhealthy dependency, calls %v", docker.calls)
				}
			}
		})
	}
}
