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
		if !isManagedContainer(plan, c) {
			continue
		}
		// Reports and dependency gates have one slot per service. Select the
		// least ready replica, not whichever row Compose returned last.
		service := plan.Compose.Services[c.Service]
		current, found := byService[c.Service]
		if !found || cmp.Or(cmp.Compare(readiness(service, c), readiness(service, current)), cmp.Compare(c.ID, current.ID)) < 0 {
			byService[c.Service] = c
		}
	}
	return byService
}

func readiness(service apppackage.Service, c container) int {
	switch {
	case service.Init && c.State == "exited" && c.ExitCode == 0:
		return 6
	case c.State == "exited" || c.State == "dead" || c.State == "restarting" && c.ExitCode != 0:
		return 0
	case c.State != "running":
		return 1
	}
	switch containerHealth(c, service.Healthcheck) {
	case "unhealthy":
		return 2
	case "starting":
		return 3
	case "healthy":
		return 5
	default:
		return 4
	}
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
	for _, c := range containers {
		if c.State == "running" && isManagedContainer(previous.Plan, c) && !previous.Plan.Compose.Services[c.Service].Init {
			partial.Running[c.Service] = true
		}
	}
	complete := true
	for name, service := range previous.Plan.Compose.Services {
		c := byService[name]
		switch {
		case service.Init:
			complete = complete && c.State == "exited" && c.ExitCode == 0
		case c.State == "running":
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

func (p partialStartup) restored(plan apppackage.Plan, containers []container) bool {
	// A managed restore keeps formerly inactive residents unstarted. A plain
	// restore starts the whole project as before, so they may run or fail again.
	gated := plan.HasStartupDependencies()
	missing := maps.Clone(p.Running)
	for _, c := range containers {
		if !isManagedContainer(plan, c) || plan.Compose.Services[c.Service].Init {
			continue
		}
		if p.Running[c.Service] {
			if c.State == "running" {
				delete(missing, c.Service)
			}
		} else if gated && c.State != "created" && c.State != "exited" {
			return false
		}
	}
	return len(missing) == 0
}

// Inspect the attempted jobs before port transfers or dependency commands
// can obscure their outcome. A superseded container may still be listed.
func (a *agent) recoveredInitFailure(ctx context.Context, dir string, record deploymentRecord, candidate *recipe) (*startupFailure, error) {
	rows, err := a.runtime.containers(ctx, dir, record.Deployment.ComposeProject, candidate.Generation)
	if err != nil {
		return nil, err
	}
	for _, c := range rows {
		if isManagedContainer(candidate.Plan, c) && record.Operation.initFailed(c.Service, c) {
			return exitFailure(c.Service, "applying", c), nil
		}
	}
	return nil, nil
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
		} else {
			if failure := a.awaitDependencies(ctx, dir, project, candidate, service.DependsOn, nil); failure != nil {
				return failure, nil
			}
			if mode == startupRestart {
				args = []string{"restart", "--no-deps"}
			}
		}
		if err := command(append(args, name)...); err != nil {
			return serviceCommandFailure(err, name, "applying", "COMPOSE_FAILED"), nil
		}
		if service.Init {
			if failure := a.awaitService(ctx, dir, project, candidate, name, apppackage.ServiceCompletedSuccessfully, nil); failure != nil {
				return failure, nil
			}
		}
	}
	return nil, nil
}

// A retry replaces a previous failed container. Only the replacement's
// exit status belongs to this attempt.
func (r receipt) initFailed(name string, c container) bool {
	previous, attempted := r.InitAttempts[name]
	return attempted && previous != c.ID && (c.State == "dead" || c.State == "exited" && c.ExitCode != 0)
}

func (a *agent) prepareInit(ctx context.Context, dir string, record *deploymentRecord, candidate *recipe, name string) (start, recreate bool, failure *startupFailure, err error) {
	project := record.Deployment.ComposeProject
	containers, err := a.runtime.containers(ctx, dir, project, candidate.Generation)
	if err != nil {
		return false, false, serviceFailure(name, "applying", "unobserved", "HEALTH_CHECK_FAILED"), nil
	}
	observed := managedContainers(candidate.Plan, containers)
	current := observed[name]
	if current.State == "exited" && current.ExitCode == 0 {
		return false, false, nil, nil
	}
	// A single service-level recreation would also replace the running or
	// completed attempt. Do not retry while conflicting job rows coexist.
	for _, row := range containers {
		if row.Service == name && row.ID != current.ID && isManagedContainer(candidate.Plan, row) {
			return false, false, serviceFailure(name, "applying", "init_incomplete", "HEALTH_CHECK_FAILED"), nil
		}
	}
	failed := current.State == "exited" || current.State == "dead"
	if record.Operation.initFailed(name, current) {
		return false, false, exitFailure(name, "applying", current), nil
	}
	// Dependencies gate a new attempt, not observation of an existing one.
	// A later outage must not replace a completed job's recorded outcome.
	if current.State != "running" {
		if failure := a.awaitDependencies(ctx, dir, project, candidate, candidate.Plan.Compose.Services[name].DependsOn, observed); failure != nil {
			return false, false, failure, nil
		}
	}
	if _, attempted := record.Operation.InitAttempts[name]; !attempted {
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
	if current.State == "running" {
		// Taking over a running job is also an attempt for this operation.
		return false, false, a.awaitService(ctx, dir, project, candidate, name, apppackage.ServiceCompletedSuccessfully, nil), nil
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

func (a *agent) awaitDependencies(ctx context.Context, dir, project string, candidate *recipe, dependencies apppackage.Dependencies, observed map[string]container) *startupFailure {
	names := slices.Sorted(maps.Keys(dependencies))
	if len(names) == 0 {
		return nil
	}
	pending := names[0]
	for ctx.Err() == nil {
		if observed == nil {
			containers, err := a.runtime.containers(ctx, dir, project, candidate.Generation)
			if err != nil {
				return serviceFailure(pending, "applying", "unobserved", "HEALTH_CHECK_FAILED")
			}
			observed = managedContainers(candidate.Plan, containers)
		}
		// All direct dependencies must be ready in the same observation.
		pending = ""
		for _, name := range names {
			ready, failure := dependencyReady(name, dependencies[name].Condition, observed[name], candidate.Plan.Compose.Services[name].Healthcheck)
			if failure != nil {
				return failure
			}
			if !ready && pending == "" {
				pending = name
			}
		}
		if pending == "" {
			return nil
		}
		observed = nil
		if !wait(ctx, time.Second) {
			break
		}
	}
	return serviceFailure(pending, "applying", "timeout", "HEALTH_CHECK_FAILED")
}

func (a *agent) awaitService(ctx context.Context, dir, project string, candidate *recipe, name, condition string, observed map[string]container) *startupFailure {
	return a.awaitDependencies(ctx, dir, project, candidate, apppackage.Dependencies{name: {Condition: condition}}, observed)
}

func dependencyReady(name, condition string, c container, check *apppackage.Healthcheck) (bool, *startupFailure) {
	switch c.State {
	case "running":
		if condition == apppackage.ServiceStarted {
			return true, nil
		}
		if condition == apppackage.ServiceHealthy {
			switch containerHealth(c, check) {
			case "healthy":
				return true, nil
			case "":
				return false, serviceFailure(name, "applying", "healthcheck_missing", "HEALTH_CHECK_FAILED")
			case "unhealthy":
				return false, serviceFailure(name, "applying", "unhealthy", "HEALTH_CHECK_FAILED")
			}
		}
	case "exited", "dead":
		if condition == apppackage.ServiceCompletedSuccessfully && c.State == "exited" && c.ExitCode == 0 {
			return true, nil
		}
		return false, exitFailure(name, "applying", c)
	case "restarting":
		if c.ExitCode != 0 {
			return false, exitFailure(name, "applying", c)
		}
	}
	return false, nil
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

// Match on the original text: replacing one fragment first can expose
// the unmatched suffix of an overlapping fragment from a multiline secret.
func diagnosticText(text string, secrets []string) string {
	var ends []int
	for _, secret := range secrets {
		for _, part := range strings.FieldsFunc(secret, func(r rune) bool { return r == '\r' || r == '\n' }) {
			for offset := 0; offset < len(text); {
				at := strings.Index(text[offset:], part)
				if at < 0 {
					break
				}
				at += offset
				if ends == nil {
					ends = make([]int, len(text))
				}
				ends[at] = max(ends[at], at+len(part))
				offset = at + 1
			}
		}
	}
	if ends == nil {
		return text
	}
	var b strings.Builder
	end := 0
	for i, next := range ends {
		if next > end {
			if i >= end {
				b.WriteString(text[end:i])
				b.WriteString("[redacted]")
			}
			end = next
		}
	}
	b.WriteString(text[end:])
	return b.String()
}

func (a *agent) containerDiagnostic(ctx context.Context, dir, id string, secrets []string) string {
	if !model.ValidTerminalContainer(id) {
		return ""
	}
	detail := diagnosticText(a.runtime.containerError(ctx, dir, id), secrets)
	return limitUTF8(strings.TrimSpace(detail), 4096)
}

// A project-wide command doesn't identify a service. Only attribute its
// failure when a single managed service has a container error before cleanup.
func (a *agent) composeFailure(ctx context.Context, dir string, record deploymentRecord, candidate *recipe, code string) *model.OperationFailure {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	containers, err := a.runtime.containers(ctx, dir, record.Deployment.ComposeProject, candidate.Generation)
	if err != nil {
		return nil
	}
	var failure *model.OperationFailure
	portPublishers := 0
	for _, service := range candidate.Plan.Compose.Services {
		if len(service.Ports) > 0 {
			portPublishers++
		}
	}
	for _, c := range containers {
		if c.State == "running" || !isManagedContainer(candidate.Plan, c) {
			continue
		}
		if code == "PORT_CONFLICT" && len(candidate.Plan.Compose.Services[c.Service].Ports) == 0 {
			continue
		}
		detail := a.containerDiagnostic(ctx, dir, c.ID, record.Redact)
		if ctx.Err() != nil {
			return nil
		}
		if detail == "" {
			continue
		}
		if failure != nil && failure.Service != c.Service {
			return nil
		}
		failure = &model.OperationFailure{Service: c.Service, Phase: "applying", Reason: strings.ToLower(code), Diagnostic: detail}
	}
	if code == "PORT_CONFLICT" && portPublishers > 1 && failure != nil &&
		classifyDockerError(dockerError{diagnostic: strings.ToLower(failure.Diagnostic)}, "") != code {
		return nil
	}
	return failure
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
	if detail := a.containerDiagnostic(ctx, dir, c.ID, record.Redact); detail != "" {
		failure.Diagnostic = detail
		return
	}
	// Docker timestamps keep the tail in the order the service wrote it.
	output, err := a.runtime.compose(ctx, dir, project, candidate.Generation, "logs", "--no-color", "--timestamps", "--tail", "6", failure.Service)
	if err != nil {
		return
	}
	// Match the unredacted Compose prefix before masking and truncating
	// the message. A secret may also happen to match part of a service name.
	names := map[string]bool{failure.Service: true}
	for _, row := range containers {
		if row.Service == failure.Service && isManagedContainer(candidate.Plan, row) {
			names[row.Name] = true
			if _, suffix, ok := strings.Cut(row.Name, "-"+row.Service+"-"); ok {
				names[row.Service+"-"+suffix] = true
			}
		}
	}
	var lines []string
	for _, line := range strings.Split(strings.ToValidUTF8(string(output), "�"), "\n") {
		name, message, ok := strings.Cut(line, " |")
		if ok && names[strings.TrimSpace(name)] {
			lines = append(lines, diagnosticText(strings.TrimPrefix(message, " "), record.Redact))
		}
	}
	failure.Diagnostic = limitUTF8(strings.Join(lines, "\n"), 4096)
}
