package agent

import (
	"context"
	"errors"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

var taskIdentifier = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,99}$`)

var errorDetails = map[string]string{
	"STALE_TASK":               "This deployment generation was already processed.",
	"INVALID_TASK":             "The task failed local identity or placement checks.",
	"INVALID_PACKAGE":          "The deployment definition failed Agent validation.",
	"DEPLOYMENT_TOO_LARGE":     "The rendered deployment exceeds the Agent's supported size.",
	"AGENT_STORAGE_ERROR":      "The Agent could not prepare private deployment files.",
	"INHERITED_DATA_MISSING":   "The Agent could not find inherited data. See the Agent logs on the target Host.",
	"INHERITED_DATA_UNMOVABLE": "The Agent could not move inherited data. See the Agent logs on the target Host.",
	"DOCKER_UNAVAILABLE":       "The local Docker Engine or Compose plugin is unavailable.",
	"PORT_CONFLICT":            "Docker could not bind the requested host port.",
	"IMAGE_PULL_FAILED":        "Docker could not pull an image in this release.",
	"COMPOSE_FAILED":           "Docker Compose could not apply the requested change.",
	"HEALTH_CHECK_FAILED":      "The application did not become healthy within the verification window.",
	"UNINSTALL_INCOMPLETE":     "Containers remain in the deployment's Compose project after removal.",
	"RESTART_UNCERTAIN":        "The Agent was interrupted during restart. Inspect the application before retrying.",
	"ROLLBACK_FAILED":          "The Agent could not recover the deployment after the failed change.",
}

type agent struct {
	client          controller
	hostID          string
	store           *journal
	runtime         composeRuntime
	projects        string
	terminals       terminalSessions
	readMountInfo   func() ([]byte, error)
	readMountID     func(string) (string, error)
	readExt4Options func(string) ([]byte, error)
}

type changeResult struct {
	candidate *recipe
	report    *model.InstanceReport
	code      string
	failure   *model.OperationFailure
}

func validTask(task model.Task, hostID string) bool {
	d := task.Deployment
	if d.HostID != hostID || d.Generation < 1 || !taskIdentifier.MatchString(d.ID) ||
		!taskIdentifier.MatchString(d.InstanceID) || !taskIdentifier.MatchString(d.ComposeProject) ||
		!taskIdentifier.MatchString(task.OperationID) {
		return false
	}
	for _, source := range task.InheritDeploymentIDs {
		if !taskIdentifier.MatchString(source) {
			return false
		}
	}
	switch task.Type {
	case "install", "start", "restart":
		return task.DesiredState == "running"
	case "stop":
		return task.DesiredState == "stopped"
	case "uninstall":
		return task.DesiredState == "uninstalled" && len(task.InheritDeploymentIDs) == 0
	case "apply_config":
		return task.DesiredState == "running" || task.DesiredState == "stopped"
	default:
		return false
	}
}

func (a *agent) execute(ctx context.Context, task model.Task) (model.TaskResult, error) {
	result := model.TaskResult{Generation: task.Deployment.Generation}
	if !validTask(task, a.hostID) {
		return failedResult(result, "INVALID_TASK"), nil
	}
	record := a.store.load(task.Deployment.ID)
	switch current := record.Deployment.Generation; {
	case current == 0:
		record.Deployment = task.Deployment
	case current > task.Deployment.Generation || (current == task.Deployment.Generation && record.Operation.ID != task.OperationID):
		return failedResult(result, "STALE_TASK"), nil
	case record.Deployment.HostID != task.Deployment.HostID || record.Deployment.InstanceID != task.Deployment.InstanceID || record.Deployment.ComposeProject != task.Deployment.ComposeProject:
		return failedResult(result, "INVALID_TASK"), nil
	case current == task.Deployment.Generation && record.Operation.Result != nil:
		return *record.Operation.Result, nil
	case current < task.Deployment.Generation && record.Operation.Result == nil:
		return failedResult(result, "INVALID_TASK"), nil
	}
	resumeTerminals, err := a.terminals.pause(ctx, task.Deployment.ID)
	if err != nil {
		return result, err
	}
	defer resumeTerminals()
	if record.Operation.ID != task.OperationID {
		record.Deployment = task.Deployment
		record.Operation = receipt{ID: task.OperationID, Phase: "preparing"}
		record.Redact = slices.Clone(record.Redact)
		for _, value := range task.Secrets {
			if value != "" && !slices.Contains(record.Redact, value) {
				record.Redact = append(record.Redact, value)
			}
		}
		if err := a.savePhase(ctx, &record, "preparing"); err != nil {
			return result, err
		}
	}

	dir := filepath.Join(a.projects, record.Deployment.ID)
	previous := record.Runtime
	change, err := a.apply(ctx, task, &record, dir)
	if err != nil {
		return result, err
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	result.Report = change.report
	if change.code == "" {
		result.Success = true
		if task.Type == "uninstall" {
			record.Runtime = nil
			record.Redact = nil
			result.Report = &model.InstanceReport{DeploymentID: record.Deployment.ID, Generation: result.Generation, State: "uninstalled", Health: "unknown"}
		} else {
			record.Runtime = change.candidate
		}
	} else {
		result = failedResult(result, change.code)
		result.Failure = change.failure
	}
	inspectRecipe := record.Runtime
	if inspectRecipe == nil && change.code == "ROLLBACK_FAILED" {
		inspectRecipe = change.candidate
	}
	if result.Report == nil && inspectRecipe != nil {
		inspectCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		result.Report, _ = a.inspect(inspectCtx, dir, record, inspectRecipe)
		cancel()
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	record.Operation.Phase = "completed"
	record.Operation.Result = &result
	record.Operation.PartialStartup = nil
	// Keep the removal intent with the result so recovery can finish cleanup.
	obsolete := slices.Clone(record.ObsoleteCompose)
	for _, materialized := range []*recipe{previous, change.candidate} {
		if materialized != nil && (record.Runtime == nil || materialized.Generation != record.Runtime.Generation) &&
			!slices.Contains(obsolete, materialized.Generation) {
			obsolete = append(obsolete, materialized.Generation)
		}
	}
	record.ObsoleteCompose = obsolete
	if err := a.store.store(record); err != nil {
		return model.TaskResult{}, err
	}
	a.removeObsoleteCompose(record)
	return result, nil
}

func (a *agent) removeObsoleteCompose(record deploymentRecord) {
	if len(record.ObsoleteCompose) == 0 {
		return
	}
	dir := filepath.Join(a.projects, record.Deployment.ID)
	var remaining []int64
	for _, generation := range record.ObsoleteCompose {
		if err := os.Remove(composePath(dir, generation)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("could not remove inactive local Compose definition for deployment %s", record.Deployment.ID)
			remaining = append(remaining, generation)
		}
	}
	if len(remaining) == len(record.ObsoleteCompose) {
		return
	}
	if err := syncDirectory(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("could not persist inactive Compose definition removal for deployment %s", record.Deployment.ID)
		return
	}
	record.ObsoleteCompose = remaining
	if err := a.store.store(record); err != nil {
		log.Printf("could not record Compose definition removal for deployment %s", record.Deployment.ID)
	}
}

func failedResult(result model.TaskResult, code string) model.TaskResult {
	result.ErrorCode = code
	result.Error = errorDetails[code]
	return result
}

func (a *agent) apply(ctx context.Context, task model.Task, record *deploymentRecord, dir string) (changeResult, error) {
	work, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	phase := record.Operation.Phase
	if err := privateDirectory(dir); err != nil {
		return changeResult{code: "AGENT_STORAGE_ERROR"}, nil
	}
	// Stopping a materialized deployment touches no storage, so it stays possible
	// when the inherited data directory is missing or unreadable.
	stopping := task.Type == "stop" && record.Runtime != nil
	if len(task.InheritDeploymentIDs) > 0 && !stopping {
		if code, err := a.inheritData(dir, task.InheritDeploymentIDs); err != nil {
			log.Printf("could not inherit data for deployment %s: %v", task.Deployment.ID, err)
			return changeResult{code: code}, nil
		}
	}
	change := changeResult{candidate: record.Runtime}
	if task.Type == "install" || task.Type == "apply_config" || change.candidate == nil {
		change.candidate = &recipe{Generation: task.Deployment.Generation, Plan: task.Plan}
		if phase != "rolling_back" {
			definition, err := apppackage.Materialize(task.Plan, task.Secrets, dir)
			if errors.Is(err, apppackage.ErrDeploymentTooLarge) {
				change.code = "DEPLOYMENT_TOO_LARGE"
				return change, nil
			}
			if errors.Is(err, apppackage.ErrDeploymentStorage) {
				change.code = "AGENT_STORAGE_ERROR"
				return change, nil
			}
			if err != nil {
				change.code = "INVALID_PACKAGE"
				return change, nil
			}
			if err := writePrivate(composePath(dir, change.candidate.Generation), definition); err != nil {
				change.code = "AGENT_STORAGE_ERROR"
				return change, nil
			}
		}
	}
	candidate := change.candidate
	if task.Type != "apply_config" && record.Runtime == nil {
		// A failed install may have created containers. Keep its recipe for inspection and removal.
		record.Runtime = candidate
		if err := a.store.store(*record); err != nil {
			return change, err
		}
	}
	if phase == "rolling_back" {
		change.failure = record.Operation.FailureDetail
		change.report, change.code = a.rollback(ctx, *record, task, dir, candidate)
		return change, nil
	}

	d := task.Deployment
	managedStartup := candidate.Plan.HasStartupDependencies()
	command := func(args ...string) error {
		_, err := a.runtime.compose(work, dir, d.ComposeProject, candidate.Generation, args...)
		return err
	}
	if task.Type == "restart" && phase == "applying" {
		change.code = "RESTART_UNCERTAIN"
		return change, nil
	}
	if phase == "preparing" || phase == "pulling_images" {
		if ready, _ := a.ready(work); !ready {
			change.code = "DOCKER_UNAVAILABLE"
			return change, nil
		}
		if task.Type == "install" || task.Type == "apply_config" {
			if err := a.savePhase(ctx, record, "pulling_images"); err != nil {
				return change, err
			}
			if candidate.Plan.RequiresManagedStartup() {
				for _, service := range candidate.Plan.ServiceNames() {
					if err := command("pull", "--policy", "missing", service); err != nil {
						failure := serviceCommandFailure(err, service, "pulling_images", "IMAGE_PULL_FAILED")
						change.code, change.failure = failure.code, &failure.detail
						return change, nil
					}
				}
			} else if err := command("pull", "--policy", "missing"); err != nil {
				change.code = classifyDockerError(err, "IMAGE_PULL_FAILED")
				return change, nil
			}
		}
		if task.Type == "apply_config" && task.DesiredState == "running" && record.Runtime != nil {
			// Record the original running residents before applying the candidate.
			partial, err := a.snapshotPartialStartup(work, dir, *record)
			if err != nil {
				change.code = classifyDockerError(err, "COMPOSE_FAILED")
				return change, nil
			}
			record.Operation.PartialStartup = partial
		}
	}

	if phase != "checking_health" {
		if task.Type == "start" || task.Type == "restart" {
			if err := candidate.Plan.ValidateStorageDirectories(dir); err != nil {
				change.code = "AGENT_STORAGE_ERROR"
				return change, nil
			}
		}
		if err := a.savePhase(ctx, record, "applying"); err != nil {
			return change, err
		}
		var err error
		var failure *startupFailure
		switch task.Type {
		case "install", "start", "apply_config":
			if task.DesiredState == "stopped" {
				err = command("stop")
				if err == nil {
					args := []string{"up", "--no-start", "--no-build", "--pull", "never"}
					if managedStartup {
						args = append(append(args, "--no-deps"), residentServices(candidate.Plan)...)
					}
					err = command(args...)
				}
			} else if managedStartup {
				if task.Type != "install" {
					if err = a.releaseConflictingPorts(work, dir, d.ComposeProject, candidate); err != nil {
						break
					}
				}
				failure, err = a.reconcileStartup(work, dir, record, candidate, startupReconcile)
				if err != nil {
					return change, err
				}
			} else {
				// Compose reconciles the project against current container config hashes.
				err = command("up", "--detach", "--no-build", "--pull", "missing")
			}
		case "stop":
			if phase != "applying" || !a.inactive(work, dir, d, candidate) {
				err = command("stop")
			}
		case "restart":
			if managedStartup {
				failure, err = a.reconcileStartup(work, dir, record, candidate, startupRestart)
				if err != nil {
					return change, err
				}
			} else {
				err = command("restart")
			}
		case "uninstall":
			// A running one-off can still hold the Compose network open.
			err = a.runtime.removeOneOffs(work, dir, d.ComposeProject)
			if err == nil {
				err = command("down")
			}
		}
		if err != nil {
			change.code = classifyDockerError(err, "COMPOSE_FAILED")
			return a.handleChangeFailure(ctx, task, record, dir, change)
		}
		if failure != nil {
			change.code, change.failure = failure.code, &failure.detail
			a.captureFailureDiagnostic(ctx, dir, *record, candidate, change.failure)
			return a.handleChangeFailure(ctx, task, record, dir, change)
		}
		if err := a.savePhase(ctx, record, "checking_health"); err != nil {
			return change, err
		}
	}
	var verified bool
	change.report, verified = a.verify(ctx, dir, *record, candidate, task.DesiredState, nil, task.Type == "install")
	if verified {
		return change, nil
	}
	change.code = "HEALTH_CHECK_FAILED"
	if task.Type == "uninstall" {
		// Containers outside the package services and one-off cleanup can still hold the project.
		inspectCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		containers, err := a.runtime.containers(inspectCtx, dir, d.ComposeProject, candidate.Generation)
		cancel()
		if err == nil && len(containers) != 0 {
			change.code = "UNINSTALL_INCOMPLETE"
		}
	}
	// Record the cause before a failed install's cleanup or a rollback replaces the containers.
	if task.DesiredState == "running" {
		if failure := failedService(change.report, candidate); failure != nil {
			change.failure = &failure.detail
			a.captureFailureDiagnostic(ctx, dir, *record, candidate, change.failure)
		}
	}
	return a.handleChangeFailure(ctx, task, record, dir, change)
}

func (a *agent) inactive(ctx context.Context, dir string, d model.Deployment, candidate *recipe) bool {
	containers, err := a.runtime.containers(ctx, dir, d.ComposeProject, candidate.Generation)
	if err != nil {
		return false
	}
	state, _ := containerState(candidate.Plan, containers)
	return state == "stopped"
}

func (a *agent) handleChangeFailure(ctx context.Context, task model.Task, record *deploymentRecord, dir string, change changeResult) (changeResult, error) {
	if ctx.Err() != nil {
		return change, ctx.Err()
	}
	if task.Type != "install" && task.Type != "apply_config" {
		return change, nil
	}
	if task.Type == "install" && change.candidate.Plan.HasStartupDependencies() {
		// The installed project's containers retain job outcomes across explicit
		// retries. All dependents of failed or incomplete jobs stay gated.
		return change, nil
	}
	record.Operation.Failure = change.code
	record.Operation.FailureDetail = change.failure
	if err := a.savePhase(ctx, record, "rolling_back"); err != nil {
		return change, err
	}
	change.report, change.code = a.rollback(ctx, *record, task, dir, change.candidate)
	return change, nil
}

func (a *agent) rollback(ctx context.Context, record deploymentRecord, task model.Task, dir string, candidate *recipe) (*model.InstanceReport, string) {
	rollback, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	d := record.Deployment
	restore := record.Runtime
	desired := task.DesiredState
	if task.Type == "install" || restore == nil {
		// Without an earlier deployment, undo the candidate's Compose changes
		// and preserve the declared data directories.
		restore = candidate
		desired = "uninstalled"
	}
	if desired != "uninstalled" {
		if err := restore.Plan.ValidateStorageDirectories(dir); err != nil {
			return nil, "ROLLBACK_FAILED"
		}
	}
	command := func(args ...string) error {
		_, err := a.runtime.compose(rollback, dir, d.ComposeProject, restore.Generation, args...)
		return err
	}
	var err error
	switch desired {
	case "uninstalled":
		err = command("down")
	case "stopped":
		err = command("stop")
		if err == nil {
			args := []string{"up", "--no-start", "--no-build", "--pull", "missing"}
			if restore.Plan.HasStartupDependencies() {
				args = append(append(args, "--no-deps"), residentServices(restore.Plan)...)
			}
			err = command(args...)
		}
	default:
		if restore.Plan.HasStartupDependencies() {
			err = a.releaseConflictingPorts(rollback, dir, d.ComposeProject, restore)
			if partial := record.Operation.PartialStartup; partial != nil && !partial.ProbeFailed {
				err = errors.Join(err, a.restorePartialStartup(rollback, dir, d.ComposeProject, restore, partial))
			} else {
				failure, reconcileErr := a.reconcileStartup(rollback, dir, &record, restore, startupRestore)
				if failure != nil || reconcileErr != nil {
					return nil, "ROLLBACK_FAILED"
				}
			}
		} else {
			err = command("up", "--detach", "--no-build", "--pull", "missing")
		}
	}
	if err != nil {
		return nil, "ROLLBACK_FAILED"
	}
	report, verified := a.verify(ctx, dir, record, restore, desired, record.Operation.PartialStartup, false)
	if !verified {
		return report, "ROLLBACK_FAILED"
	}
	return report, record.Operation.Failure
}

// verificationWindow bounds how long a deployment may take to reach its desired
// state after Compose applies a change.
var verificationWindow = 50 * time.Second

func (a *agent) verify(ctx context.Context, dir string, record deploymentRecord, candidate *recipe, desired string, partial *partialStartup, requireStability bool) (*model.InstanceReport, bool) {
	startup, cancel := context.WithTimeout(ctx, verificationWindow)
	defer cancel()
	var observed *model.InstanceReport
	var previousStarts map[string]string
	for startup.Err() == nil {
		report, containers := a.inspect(startup, dir, record, candidate)
		var starts map[string]string
		if report != nil {
			observed = report
			switch {
			case partial != nil && !partial.ProbeFailed:
				if partial.restored(candidate.Plan, report.Services) {
					return report, true
				}
			case desired == "running":
				if report.State != "running" || report.Health == "starting" {
					break
				}
				if candidate.Plan.Health == nil || partial != nil {
					if !requireStability || report.Health != "unknown" {
						return report, true
					}
					// Two running samples can belong to different runs of a crash-looping container.
					var ids []string
					for _, c := range containers {
						if isManagedContainer(candidate.Plan, c) && !candidate.Plan.Compose.Services[c.Service].Init {
							ids = append(ids, c.ID)
						}
					}
					starts = a.runtime.runningContainerStarts(startup, dir, ids)
					if len(starts) != 0 && maps.Equal(previousStarts, starts) {
						return report, true
					}
					break
				}
				// A probe started in the startup window gets its full configured timeout.
				if probeHealth(ctx, candidate.Plan.Health) {
					report.Health = "healthy"
					return report, true
				}
				if ctx.Err() == nil {
					report.Health = "unhealthy"
				}
			case desired == "stopped":
				if report.State == "stopped" {
					return report, true
				}
			case desired == "uninstalled":
				if report.State == "stopped" && len(containers) == 0 {
					return report, true
				}
			}
		}
		previousStarts = starts
		if !wait(startup, time.Second) {
			break
		}
	}
	return observed, false
}

func (a *agent) inspect(ctx context.Context, dir string, record deploymentRecord, candidate *recipe) (*model.InstanceReport, []container) {
	containers, err := a.runtime.containers(ctx, dir, record.Deployment.ComposeProject, candidate.Generation)
	if err != nil {
		return nil, nil
	}
	state, health := containerState(candidate.Plan, containers)
	if state == "running" && health != "starting" && candidate.Plan.Health != nil {
		health = "unknown"
	}
	return &model.InstanceReport{
		DeploymentID: record.Deployment.ID, Generation: record.Deployment.Generation, State: state, Health: health,
		Services:        serviceReports(candidate.Plan, containers),
		TerminalTargets: runningTerminalTargets(candidate.Plan, containers),
	}, containers
}

func (a *agent) ready(ctx context.Context) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return a.runtime.ready(ctx)
}

func (a *agent) savePhase(ctx context.Context, record *deploymentRecord, phase string) error {
	record.Operation.Phase = phase
	if err := a.store.store(*record); err != nil {
		return err
	}
	if a.client.client == nil {
		return nil
	}
	eventCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	event := model.OperationEvent{Generation: record.Deployment.Generation, Phase: phase, At: time.Now().UTC()}
	_, _ = a.client.request(eventCtx, http.MethodPost, "/operations/"+record.Operation.ID+"/events", event, nil)
	return nil
}

func classifyDockerError(err error, fallback string) string {
	var dockerErr dockerError
	if errors.As(err, &dockerErr) {
		diagnostic := dockerErr.diagnostic
		if strings.Contains(diagnostic, "port is already allocated") || strings.Contains(diagnostic, "address already in use") {
			return "PORT_CONFLICT"
		}
		if strings.Contains(diagnostic, "cannot connect to the docker daemon") || strings.Contains(diagnostic, "failed to connect to the docker api") {
			return "DOCKER_UNAVAILABLE"
		}
	}
	return fallback
}

func wait(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
