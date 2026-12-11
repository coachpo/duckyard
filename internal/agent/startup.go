package agent

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

type startupMode int

const (
	startupReconcile startupMode = iota
	startupRestart
	startupRestore
)

type startupFailure struct {
	code   string
	detail model.OperationFailure
}

func serviceFailure(service, phase, reason, code string) *startupFailure {
	return &startupFailure{code: code, detail: model.OperationFailure{
		Service: service, Phase: phase, Reason: reason,
	}}
}

func serviceCommandFailure(err error, service, phase, fallback string) *startupFailure {
	code := classifyDockerError(err, fallback)
	return serviceFailure(service, phase, strings.ToLower(code), code)
}

// The same ordering is used for a fresh installation and a resumed operation.
// Plans are validated before they can reach the Agent's journal.
func startupOrder(plan apppackage.Plan) []string {
	names := plan.ServiceNames()
	order := make([]string, 0, len(names))
	visited := make(map[string]bool, len(names))
	var visit func(string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		for _, dependency := range slices.Sorted(maps.Keys(plan.Compose.Services[name].DependsOn)) {
			visit(dependency)
		}
		order = append(order, name)
	}
	for _, name := range names {
		visit(name)
	}
	return order
}

func residentServices(plan apppackage.Plan) []string {
	names := plan.ServiceNames()
	return slices.DeleteFunc(names, func(name string) bool {
		return plan.Compose.Services[name].Init
	})
}

func managedContainers(plan apppackage.Plan, containers []container) map[string]container {
	byService := make(map[string]container, len(containers))
	for _, c := range containers {
		if isManagedContainer(plan, c) {
			byService[c.Service] = c
		}
	}
	return byService
}

func isManagedContainer(plan apppackage.Plan, c container) bool {
	_, exists := plan.Compose.Services[c.Service]
	return exists && !strings.EqualFold(c.OneOff, "true")
}

func containerHealth(c container, check *apppackage.Healthcheck) string {
	if c.State == "running" && c.Health == "" && check != nil && !check.Disable {
		// A running row can reach Compose before the Engine's first health status.
		return "starting"
	}
	return c.Health
}

func serviceReports(plan apppackage.Plan, containers []container) []model.ServiceReport {
	byService := managedContainers(plan, containers)
	names := plan.ServiceNames()
	reports := make([]model.ServiceReport, 0, len(names))
	for _, name := range names {
		service := plan.Compose.Services[name]
		report := model.ServiceReport{Service: name, Init: service.Init, State: "pending", Health: "unknown"}
		if c, exists := byService[name]; exists {
			if c.State == "exited" || (c.ExitCode != 0 && (c.State == "restarting" || c.State == "dead")) {
				report.ExitCode = &c.ExitCode
			}
			switch c.State {
			case "created", "running", "restarting", "paused", "dead":
				report.State = c.State
			case "exited":
				switch {
				case !report.Init:
					report.State = "stopped"
				case c.ExitCode == 0:
					report.State = "completed"
				default:
					report.State = "failed"
				}
			default:
				report.State = "unknown"
			}
			switch health := containerHealth(c, service.Healthcheck); health {
			case "starting", "healthy", "unhealthy":
				report.Health = health
			}
		}
		reports = append(reports, report)
	}
	return reports
}

func managedContainerState(plan apppackage.Plan, containers []container) (string, string) {
	active, complete, checking, healthy := false, true, false, false
	for _, service := range serviceReports(plan, containers) {
		switch service.State {
		case "running", "restarting", "paused", "dead":
			active = true
		}
		if service.Init {
			complete = complete && service.State == "completed"
			continue
		}
		complete = complete && service.State == "running" && service.Health != "unhealthy"
		checking = checking || service.Health == "starting"
		healthy = healthy || service.Health == "healthy"
	}
	switch {
	case !active:
		return "stopped", "unknown"
	case !complete:
		return "degraded", "unhealthy"
	case checking:
		return "running", "starting"
	case healthy:
		return "running", "healthy"
	default:
		return "running", "unknown"
	}
}

// snapshotPartialStartup records the residents that were running before a
// change if the deployment would not have passed verification then, so a
// rollback restores and verifies that state rather than a health it never had.
// When Docker reported every resident ready and only the HTTP probe failed, the
// rollback keeps its usual restore and Docker checks and skips only the probe.
func (a *agent) snapshotPartialStartup(ctx context.Context, dir string, record deploymentRecord) (*partialStartup, error) {
	previous := record.Runtime
	containers, err := a.runtime.containers(ctx, dir, record.Deployment.ComposeProject, previous.Generation)
	if err != nil {
		return nil, err
	}
	byService := managedContainers(previous.Plan, containers)
	partial := &partialStartup{Running: make(map[string]bool)}
	complete := true
	for name, service := range previous.Plan.Compose.Services {
		c := byService[name]
		switch {
		case service.Init:
			complete = complete && c.State == "exited" && c.ExitCode == 0
		case c.State == "running":
			partial.Running[name] = true
			health := containerHealth(c, service.Healthcheck)
			complete = complete && health != "starting" && health != "unhealthy"
			for dependency, readiness := range service.DependsOn {
				if readiness.Condition == apppackage.ServiceHealthy && byService[dependency].Health != "healthy" {
					complete = false
				}
			}
		default:
			complete = false
		}
	}
	if !complete {
		return partial, nil
	}
	if previous.Plan.Health == nil || probeBaseline(ctx, previous.Plan.Health) {
		return nil, nil
	}
	// A canceled probe says nothing about the deployment.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &partialStartup{ProbeFailed: true}, nil
}

// baselineProbeLimit bounds each probe of a deployment's health before a change.
var baselineProbeLimit = 5 * time.Second

// probeBaseline reports whether a deployment passes its HTTP probe before a
// change. One transient failure must not relax the rollback check. Each attempt
// is bounded so a hung endpoint cannot consume the change's budget, and an
// attempt cut short by that bound keeps the full check, because it shows
// nothing about a probe the package allows more time.
func probeBaseline(ctx context.Context, probe *apppackage.Probe) bool {
	for i := range 3 {
		if i > 0 && !wait(ctx, time.Second) {
			return false
		}
		attempt, cancel := context.WithTimeout(ctx, baselineProbeLimit)
		healthy := probeHealth(attempt, probe)
		bounded := errors.Is(attempt.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if healthy || bounded {
			return true
		}
	}
	return false
}

func (a *agent) releaseConflictingPorts(ctx context.Context, dir, project string, desired *recipe) error {
	// The supported bind addresses overlap, so ownership is per port and protocol.
	owners := make(map[publishedPort]string)
	for name, service := range desired.Plan.Compose.Services {
		for _, port := range service.Ports {
			owners[publishedPort{Number: port.Published, Protocol: port.Protocol}] = name
		}
	}
	if len(owners) == 0 {
		return nil
	}
	containers, err := a.runtime.containers(ctx, dir, project, desired.Generation)
	if err != nil {
		return err
	}
	// A replay or failed rollback may have already changed which service holds a port.
	holders := make(map[string]bool)
	for _, c := range containers {
		if !isManagedContainer(desired.Plan, c) {
			continue
		}
		ports := c.Publishers
		switch c.State {
		case "running", "paused":
		case "restarting":
			// Docker may clear live bindings while the restart policy is waiting to retry.
			ports, err = a.runtime.configuredPorts(ctx, dir, c.ID)
			if err != nil {
				return err
			}
		default:
			continue
		}
		for _, port := range ports {
			if owner := owners[port]; owner != "" && owner != c.Service {
				holders[c.Service] = true
				break
			}
		}
	}
	if len(holders) == 0 {
		return nil
	}
	_, err = a.runtime.compose(ctx, dir, project, desired.Generation, append([]string{"stop"}, slices.Sorted(maps.Keys(holders))...)...)
	return err
}

func (a *agent) restorePartialStartup(ctx context.Context, dir, project string, restore *recipe, partial *partialStartup) error {
	containers, err := a.runtime.containers(ctx, dir, project, restore.Generation)
	if err != nil {
		return err
	}
	byService := managedContainers(restore.Plan, containers)
	command := func(args ...string) error {
		_, err := a.runtime.compose(ctx, dir, project, restore.Generation, args...)
		return err
	}
	var restoreErr error
	for _, name := range residentServices(restore.Plan) {
		if _, exists := byService[name]; !exists || partial.Running[name] {
			continue
		}
		if err := command("stop", name); err != nil {
			restoreErr = errors.Join(restoreErr, err)
			continue
		}
		// Restore the old definition without starting a suspended or gated service.
		if err := command("up", "--no-start", "--no-deps", "--no-build", "--pull", "missing", name); err != nil {
			restoreErr = errors.Join(restoreErr, err)
		}
	}
	// A prerequisite can already have been unhealthy while its dependent was
	// running. Restore that dependent's old definition even in that state.
	for _, name := range startupOrder(restore.Plan) {
		if partial.Running[name] {
			if err := command("up", "--detach", "--no-deps", "--no-build", "--pull", "missing", name); err != nil {
				restoreErr = errors.Join(restoreErr, err)
			}
		}
	}
	return restoreErr
}

func (p partialStartup) restored(plan apppackage.Plan, services []model.ServiceReport) bool {
	// A managed restore keeps formerly inactive residents unstarted. A plain
	// restore starts the whole project as before, so they may run or fail again.
	gated := plan.HasStartupDependencies()
	for _, service := range services {
		if service.Init {
			continue
		}
		if p.Running[service.Service] {
			if service.State != "running" {
				return false
			}
		} else if gated && service.State != "pending" && service.State != "created" && service.State != "stopped" {
			return false
		}
	}
	return true
}

func (a *agent) reconcileStartup(ctx context.Context, dir string, record *deploymentRecord, candidate *recipe, mode startupMode) (*startupFailure, error) {
	project := record.Deployment.ComposeProject
	if mode != startupReconcile {
		var byService map[string]container
		for _, service := range candidate.Plan.ServiceNames() {
			if !candidate.Plan.Compose.Services[service].Init {
				continue
			}
			if byService == nil {
				containers, err := a.runtime.containers(ctx, dir, project, candidate.Generation)
				if err != nil {
					return serviceFailure(service, "applying", "unobserved", "HEALTH_CHECK_FAILED"), nil
				}
				byService = managedContainers(candidate.Plan, containers)
			}
			c := byService[service]
			if c.State != "exited" || c.ExitCode != 0 {
				return serviceFailure(service, "applying", "init_incomplete", "HEALTH_CHECK_FAILED"), nil
			}
		}
	}
	command := func(args ...string) error {
		_, err := a.runtime.compose(ctx, dir, project, candidate.Generation, args...)
		return err
	}
	for _, name := range startupOrder(candidate.Plan) {
		service := candidate.Plan.Compose.Services[name]
		if service.Init && mode != startupReconcile {
			continue
		}
		for _, dependency := range slices.Sorted(maps.Keys(service.DependsOn)) {
			if failure := a.awaitService(ctx, dir, project, candidate, dependency, service.DependsOn[dependency].Condition); failure != nil {
				return failure, nil
			}
		}
		args := []string{"up", "--detach", "--no-deps", "--no-build", "--pull", "missing"}
		if service.Init {
			start, recreate, failure, err := a.prepareInit(ctx, dir, record, candidate, name)
			if failure != nil || err != nil {
				return failure, err
			}
			if !start {
				continue
			}
			if recreate {
				args = append(args, "--force-recreate")
			}
		} else if mode == startupRestart {
			args = []string{"restart", "--no-deps"}
		}
		if err := command(append(args, name)...); err != nil {
			return serviceCommandFailure(err, name, "applying", "COMPOSE_FAILED"), nil
		}
		if service.Init {
			if failure := a.awaitService(ctx, dir, project, candidate, name, apppackage.ServiceCompletedSuccessfully); failure != nil {
				return failure, nil
			}
		}
	}
	return nil, nil
}

func (a *agent) prepareInit(ctx context.Context, dir string, record *deploymentRecord, candidate *recipe, name string) (start, recreate bool, failure *startupFailure, err error) {
	project := record.Deployment.ComposeProject
	containers, err := a.runtime.containers(ctx, dir, project, candidate.Generation)
	if err != nil {
		return false, false, serviceFailure(name, "applying", "unobserved", "HEALTH_CHECK_FAILED"), nil
	}
	current := managedContainers(candidate.Plan, containers)[name]
	if current.State == "exited" && current.ExitCode == 0 {
		return false, false, nil, nil
	}
	if current.State == "running" {
		return false, false, a.awaitService(ctx, dir, project, candidate, name, apppackage.ServiceCompletedSuccessfully), nil
	}
	previous, attempted := record.Operation.InitAttempts[name]
	failed := current.State == "exited" || current.State == "dead"
	if attempted && failed && previous != current.ID {
		// A replacement container records the outcome even if the Agent
		// was interrupted before it could journal the result.
		return false, false, exitFailure(name, "applying", current), nil
	}
	if !attempted {
		attempts := maps.Clone(record.Operation.InitAttempts)
		if attempts == nil {
			attempts = make(map[string]string)
		}
		// Recreate a previously failed container on an explicit retry so
		// recovery can distinguish the old outcome from the new attempt.
		if failed {
			attempts[name] = current.ID
		} else {
			attempts[name] = ""
		}
		record.Operation.InitAttempts = attempts
		if err := a.store.store(*record); err != nil {
			return false, false, nil, err
		}
	}
	return true, failed, nil, nil
}

func exitFailure(name, phase string, c container) *startupFailure {
	reason := "exited"
	if c.ExitCode != 0 {
		reason = "exit_nonzero"
	}
	failure := serviceFailure(name, phase, reason, "HEALTH_CHECK_FAILED")
	failure.detail.ExitCode = &c.ExitCode
	return failure
}

func (a *agent) awaitService(ctx context.Context, dir, project string, candidate *recipe, name, condition string) *startupFailure {
	check := candidate.Plan.Compose.Services[name].Healthcheck
	for ctx.Err() == nil {
		containers, err := a.runtime.containers(ctx, dir, project, candidate.Generation)
		if err != nil {
			return serviceFailure(name, "applying", "unobserved", "HEALTH_CHECK_FAILED")
		}
		c := managedContainers(candidate.Plan, containers)[name]
		switch c.State {
		case "running":
			health := containerHealth(c, check)
			if condition == apppackage.ServiceStarted || (condition == apppackage.ServiceHealthy && health == "healthy") {
				return nil
			}
			if condition == apppackage.ServiceHealthy {
				switch health {
				case "":
					return serviceFailure(name, "applying", "healthcheck_missing", "HEALTH_CHECK_FAILED")
				case "unhealthy":
					return serviceFailure(name, "applying", "unhealthy", "HEALTH_CHECK_FAILED")
				}
			}
		case "exited", "dead":
			if condition == apppackage.ServiceCompletedSuccessfully && c.State == "exited" && c.ExitCode == 0 {
				return nil
			}
			return exitFailure(name, "applying", c)
		case "restarting":
			if c.ExitCode != 0 {
				return exitFailure(name, "applying", c)
			}
		}
		if !wait(ctx, time.Second) {
			break
		}
	}
	return serviceFailure(name, "applying", "timeout", "HEALTH_CHECK_FAILED")
}

func failedService(report *model.InstanceReport, candidate *recipe) *startupFailure {
	if report == nil {
		return nil
	}
	reports := slices.Clone(report.Services)
	// Among failures of the same kind, name a prerequisite before its dependents.
	order := startupOrder(candidate.Plan)
	slices.SortStableFunc(reports, func(a, b model.ServiceReport) int {
		return cmp.Compare(slices.Index(order, a.Service), slices.Index(order, b.Service))
	})
	sort.SliceStable(reports, func(i, j int) bool {
		return reports[i].ExitCode != nil && reports[j].ExitCode == nil
	})
	for _, service := range reports {
		switch {
		case service.Init && service.State == "completed":
			continue
		case service.ExitCode != nil:
			return exitFailure(service.Service, "checking_health", container{ExitCode: *service.ExitCode})
		case service.Health == "unhealthy":
			return serviceFailure(service.Service, "checking_health", "unhealthy", "HEALTH_CHECK_FAILED")
		case service.State != "running" || service.Health == "starting":
			return serviceFailure(service.Service, "checking_health", "timeout", "HEALTH_CHECK_FAILED")
		}
	}
	if candidate.Plan.Health != nil {
		return serviceFailure(candidate.Plan.Health.Service, "checking_health", "http_probe_failed", "HEALTH_CHECK_FAILED")
	}
	return nil
}

func (a *agent) captureFailureDiagnostic(ctx context.Context, dir string, record deploymentRecord, candidate *recipe, failure *model.OperationFailure) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	project := record.Deployment.ComposeProject
	containers, err := a.runtime.containers(ctx, dir, project, candidate.Generation)
	if err != nil {
		return
	}
	c := managedContainers(candidate.Plan, containers)[failure.Service]
	if model.ValidTerminalContainer(c.ID) {
		detail := secretRedactor(record.Redact).Replace(a.runtime.containerError(ctx, dir, c.ID))
		if detail = strings.TrimSpace(detail); detail != "" {
			failure.Diagnostic = limitUTF8(detail, 4096)
			return
		}
	}
	// Docker timestamps keep the tail in the order the service wrote it.
	output, err := a.runtime.compose(ctx, dir, project, candidate.Generation, "logs", "--no-color", "--timestamps", "--tail", "6", failure.Service)
	if err != nil {
		return
	}
	var lines []string
	for _, line := range parseLogs(output, containers, record.Redact) {
		if line.Service == failure.Service {
			lines = append(lines, line.Line)
		}
	}
	failure.Diagnostic = limitUTF8(strings.Join(lines, "\n"), 4096)
}
