package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

type agentEndpoint func(http.ResponseWriter, *http.Request, string) error

func (s *Server) agent(f agentEndpoint) endpoint {
	return func(w http.ResponseWriter, r *http.Request) error {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
			return issue(401, "AGENT_CERTIFICATE_REQUIRED", "Present a registered Agent certificate.")
		}
		cert := r.TLS.PeerCertificates[0]
		var id string
		err := s.store.db.QueryRowContext(r.Context(), "SELECT id FROM hosts WHERE id=? AND fingerprint=?", cert.Subject.CommonName, fingerprint(cert.Raw)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return issue(403, "UNKNOWN_AGENT", "This Agent identity is not registered.")
		}
		if err != nil {
			return err
		}
		return f(w, r, id)
	}
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request, hostID string) error {
	var body model.Heartbeat
	if err := readJSON(w, r, &body, model.MaxHeartbeatBodyBytes); err != nil {
		return err
	}
	switch body.RuntimeStatus {
	case "ready", "not_ready":
	default:
		return issue(422, "INVALID_RUNTIME_STATUS", "Use ready or not_ready.")
	}
	err := s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		h, err := scanJSON[model.Host](tx.QueryRow("SELECT body FROM hosts WHERE id=?", hostID))
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		h.LastSeen = &now
		h.RuntimeStatus = body.RuntimeStatus
		h.RuntimeDetail = ""
		if h.RuntimeStatus == "not_ready" {
			// Runtime diagnostics are codes, never raw subprocess output.
			switch body.RuntimeDetail {
			case "docker_unavailable", "compose_unavailable", "compose_version_unsupported":
				h.RuntimeDetail = body.RuntimeDetail
			default:
				h.RuntimeDetail = "docker_unavailable"
			}
		}
		h.AgentVersion = body.AgentVersion
		h.TerminalSupported = body.TerminalSupported
		h.ManagedStartupSupported = body.ManagedStartupSupported
		h.DataInheritanceSupported = body.DataInheritanceSupported
		h.Architecture = body.Architecture
		h.OS = body.OS
		h.Resources = normalizeHostResources(body.Resources)
		if _, err := tx.Exec("UPDATE hosts SET body=? WHERE id=?", encode(h), h.ID); err != nil {
			return err
		}
		for _, item := range body.Instances {
			if err := s.saveReport(tx, hostID, item, false); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) next(w http.ResponseWriter, r *http.Request, hostID string) error {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		return issue(405, "METHOD_NOT_ALLOWED", "Use GET to claim a task.")
	}
	wait := time.Duration(0)
	query := r.URL.Query()
	// A replacement Agent can poll before its first heartbeat.
	dataInheritance := query.Get("dataInheritance") == "true"
	if raw := query.Get("wait"); raw != "" {
		var err error
		wait, err = time.ParseDuration(raw)
		if err != nil || wait < 0 || wait > 25*time.Second {
			return issue(400, "INVALID_WAIT", "Send a duration between 0s and 25s.")
		}
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(350 * time.Millisecond)
	defer tick.Stop()
	for {
		body, err := s.claim(r.Context(), hostID, dataInheritance)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case <-deadline.C:
			w.WriteHeader(204)
			return nil
		case <-tick.C:
		}
	}
}

func deploymentTooLarge() *apiError {
	return issue(422, "DEPLOYMENT_TOO_LARGE", "The rendered deployment exceeds the Agent's supported size.")
}

func encodeTask(task model.Task) ([]byte, bool) {
	body := encode(task)
	return body, len(body) <= model.MaxTaskBodyBytes
}

func (s *Server) taskFor(tx *sql.Tx, op model.Operation, releaseID, desired string) (model.Task, error) {
	d, err := deploymentFor(tx, op.InstanceID)
	if err != nil {
		return model.Task{}, err
	}
	if d.HostID != op.HostID || d.Generation != op.Generation {
		return model.Task{}, errors.New("operation does not match active deployment")
	}
	rel, err := scanJSON[release](tx.QueryRow("SELECT body FROM releases WHERE id=? AND instance_id=?", releaseID, op.InstanceID))
	if err != nil {
		return model.Task{}, err
	}
	task := model.Task{OperationID: op.ID, Type: op.Type, Deployment: d, ReleaseID: rel.ID, DesiredState: desired, Plan: rel.Plan}
	if op.Type == "uninstall" {
		// Compose down needs project identity and topology, not runtime
		// arguments, mounts, or credentials. This also allows removing
		// instances whose older releases exceed the Agent's task limit.
		services := make(map[string]apppackage.Service, len(rel.Plan.Compose.Services))
		for name, service := range rel.Plan.Compose.Services {
			services[name] = apppackage.Service{Image: service.Image, Restart: service.Restart, Networks: service.Networks}
		}
		task.Plan = apppackage.Plan{Compose: apppackage.Composition{Services: services, Networks: rel.Plan.Compose.Networks}}
		return task, nil
	}
	task.InheritDeploymentIDs, err = inheritanceSourceDeployments(tx, d.ID)
	if err != nil {
		return model.Task{}, err
	}
	if len(rel.Plan.SecretRefs) > 0 {
		task.Secrets = make(map[string]string, len(rel.Plan.SecretRefs))
	}
	for key, ref := range rel.Plan.SecretRefs {
		value, err := s.store.secret(tx, op.InstanceID, ref)
		if err != nil {
			return model.Task{}, err
		}
		task.Secrets[key] = value
	}
	return task, nil
}

func (s *Server) claimableTask(tx *sql.Tx, hostID string, dataInheritance bool) (model.Operation, model.Task, error) {
	var afterRowID int64
	for {
		var id, releaseID, desired string
		var managedStartupSupported bool
		// A long poll can outlive the Agent's local readiness check.
		err := tx.QueryRow(`SELECT o.id,o.release_id,o.desired_state,o.rowid,
			COALESCE(json_extract(CAST(h.body AS TEXT),'$.managedStartupSupported'),0)
			FROM operations o JOIN hosts h ON h.id=o.host_id
			WHERE o.host_id=? AND o.status IN ('queued','running') AND o.rowid>?
			AND json_extract(CAST(h.body AS TEXT),'$.runtimeStatus') IS NOT 'not_ready'
			ORDER BY o.status='running' DESC,o.rowid LIMIT 1`, hostID, afterRowID).
			Scan(&id, &releaseID, &desired, &afterRowID, &managedStartupSupported)
		if err != nil {
			return model.Operation{}, model.Task{}, err
		}
		op, err := ownedOperation(tx, hostID, id)
		if err != nil {
			return model.Operation{}, model.Task{}, err
		}
		task, err := s.taskFor(tx, op, releaseID, desired)
		if err != nil {
			return model.Operation{}, model.Task{}, err
		}
		if (managedStartupSupported || !task.Plan.RequiresManagedStartup()) &&
			(dataInheritance || len(task.InheritDeploymentIDs) == 0) {
			return op, task, nil
		}
		// A running operation may have already changed the Host. Preserve its priority
		// until a compatible Agent can resume it.
		if op.Status == "running" {
			return model.Operation{}, model.Task{}, sql.ErrNoRows
		}
	}
}

func (s *Server) claim(ctx context.Context, hostID string, dataInheritance bool) ([]byte, error) {
	for {
		var body []byte
		var skipped bool
		err := s.store.transaction(ctx, func(tx *sql.Tx) error {
			op, task, err := s.claimableTask(tx, hostID, dataInheritance)
			if err != nil {
				return err
			}
			var fits bool
			body, fits = encodeTask(task)
			now := time.Now().UTC()
			if !fits {
				// Older versions could persist tasks that the Agent could not read.
				skipped = true
				op.Status, op.Phase, op.FinishedAt = "failed", "failed", &now
				problem := deploymentTooLarge()
				op.ErrorCode, op.Error = problem.Code, problem.Detail
				return persistOperation(tx, op, op.Error)
			}
			if op.Status == "running" {
				return nil
			}
			op.StartedAt = &now
			op.Status = "running"
			op.Phase = "claimed"
			return persistOperation(tx, op, "The assigned Agent claimed the operation.")
		})
		if err != nil || !skipped {
			return body, err
		}
	}
}

func persistOperation(tx *sql.Tx, op model.Operation, message string) error {
	if _, err := tx.Exec("UPDATE operations SET status=?,body=? WHERE id=?", op.Status, encode(op), op.ID); err != nil {
		return err
	}
	return saveEvent(tx, op, op.Phase, message)
}

var phases = map[string]struct {
	order   int
	message string
}{
	"preparing":       {1, "Preparing deployment files."},
	"pulling_images":  {2, "Pulling pinned images."},
	"applying":        {3, "Applying the Compose operation."},
	"checking_health": {4, "Checking application health."},
	"rolling_back":    {5, "Recovering the deployment after a failed change."},
	"completed":       {6, "Finished Agent execution."},
}

var taskErrors = map[string]string{
	"STALE_TASK":               "The Agent already processed a newer deployment generation.",
	"INVALID_TASK":             "The task did not match the Agent deployment.",
	"INVALID_PACKAGE":          "The Agent rejected the deployment material.",
	"DEPLOYMENT_TOO_LARGE":     "The rendered deployment exceeds the Agent's supported size.",
	"AGENT_STORAGE_ERROR":      "The Agent could not access deployment storage. Check the state and data directories on the target Host.",
	"INHERITED_DATA_MISSING":   "The Agent could not find retained data. Check the Agent logs on the target Host.",
	"INHERITED_DATA_UNMOVABLE": "The Agent could not move retained data. Check the Agent logs on the target Host.",
	"DOCKER_UNAVAILABLE":       "The Agent could not reach its local Docker runtime.",
	"PORT_CONFLICT":            "The configured Host port is in use.",
	"IMAGE_PULL_FAILED":        "The Agent could not pull a pinned image.",
	"COMPOSE_FAILED":           "Docker Compose could not complete the operation.",
	"HEALTH_CHECK_FAILED":      "The application did not become healthy.",
	"UNINSTALL_INCOMPLETE":     "Containers remain in the instance's Compose project after removal.",
	"RESTART_UNCERTAIN":        "The Agent could not verify whether the interrupted restart completed.",
	"ROLLBACK_FAILED":          "The Agent could not recover the deployment after the failed change.",
}

func ownedOperation(tx *sql.Tx, hostID, operationID string) (model.Operation, error) {
	return scanJSON[model.Operation](tx.QueryRow("SELECT body FROM operations WHERE id=? AND host_id=?", operationID, hostID))
}

func (s *Server) recordEvent(w http.ResponseWriter, r *http.Request, hostID string) error {
	var body model.OperationEvent
	if err := readJSON(w, r, &body, 32768); err != nil {
		return err
	}
	phase, ok := phases[body.Phase]
	if !ok {
		return issue(422, "INVALID_OPERATION_PHASE", "The phase is not recognized.")
	}
	err := s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		op, err := ownedOperation(tx, hostID, r.PathValue("id"))
		if err != nil {
			return err
		}
		if body.Generation != op.Generation {
			return issue(409, "STALE_GENERATION", "The operation generation is stale.")
		}
		if op.Status == "succeeded" || op.Status == "failed" {
			return nil
		}
		if op.Status != "running" {
			return issue(409, "OPERATION_NOT_CLAIMED", "Claim the operation before reporting progress.")
		}
		// A claimed operation starts at order zero. Progress reports are best effort,
		// so accept forward skips but do not append duplicate or older phases.
		if phase.order <= phases[op.Phase].order {
			return nil
		}
		// A persisted operation may already have been rewound, while its history still records the higher phase.
		rows, err := tx.Query("SELECT phase FROM events WHERE operation_id=?", op.ID)
		recorded, err := collectRows(rows, err, func(row scanner) (string, error) {
			var previous string
			err := row.Scan(&previous)
			return previous, err
		})
		if err != nil {
			return err
		}
		for _, previous := range recorded {
			if phase.order <= phases[previous].order {
				return nil
			}
		}
		op.Phase = body.Phase
		return persistOperation(tx, op, phase.message)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request, hostID string) error {
	var body struct {
		model.TaskResult
		Success *bool `json:"success"`
	}
	if err := readJSON(w, r, &body, model.MaxHeartbeatBodyBytes); err != nil {
		return err
	}
	if body.Success == nil {
		return issue(422, "INVALID_TASK_RESULT", "Report whether the operation succeeded.")
	}
	success := *body.Success
	err := s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		op, err := ownedOperation(tx, hostID, r.PathValue("id"))
		if err != nil {
			return err
		}
		if body.Generation != op.Generation {
			return issue(409, "STALE_GENERATION", "The operation generation is stale.")
		}
		if op.Status == "succeeded" || op.Status == "failed" {
			return nil
		}
		if op.Status != "running" {
			return issue(409, "OPERATION_NOT_CLAIMED", "Claim the operation before reporting a result.")
		}
		i, err := getInstanceRow(tx, op.InstanceID)
		if err != nil {
			return err
		}
		if i.Generation != op.Generation {
			return issue(409, "STALE_GENERATION", "The deployment generation is stale.")
		}
		if body.Report != nil {
			if body.Report.DeploymentID != i.DeploymentID || body.Report.Generation != op.Generation {
				return issue(422, "INVALID_TASK_RESULT", "The report does not match the operation deployment.")
			}
			if err := s.saveReport(tx, hostID, *body.Report, true); err != nil {
				return err
			}
			i, err = getInstanceRow(tx, op.InstanceID)
			if err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		op.FinishedAt = &now
		op.Status = "succeeded"
		op.Phase = "succeeded"
		message := "Operation succeeded."
		if !success {
			op.Status = "failed"
			op.Phase = "failed"
			op.ErrorCode = body.ErrorCode
			op.Error = taskErrors[body.ErrorCode]
			if op.Error == "" {
				op.ErrorCode = "AGENT_OPERATION_FAILED"
				op.Error = "The Agent could not complete the operation."
			}
			op.Failure, err = s.operationFailure(tx, i.ID, body.Failure)
			if err != nil {
				return err
			}
			message = op.Error
		}
		if success && op.Type == "apply_config" {
			rel, err := scanJSON[release](tx.QueryRow(`SELECT releases.body FROM releases JOIN operations
				ON releases.id=operations.release_id WHERE operations.id=?`, op.ID))
			if err != nil {
				return err
			}
			applyRelease(&i, rel)
		}
		retired := success && op.Type == "uninstall"
		if retired {
			i.ObservedState = "uninstalled"
			i.Health = "unknown"
			i.Services = nil
			if _, err := tx.Exec("DELETE FROM reports WHERE deployment_id=?", i.DeploymentID); err != nil {
				return err
			}
		}
		i.UpdatedAt = now
		if _, err := tx.Exec("UPDATE instances SET body=?,retired=? WHERE id=?", encode(i), retired, i.ID); err != nil {
			return err
		}
		return persistOperation(tx, op, message)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) operationFailure(tx *sql.Tx, instanceID string, failure *model.OperationFailure) (*model.OperationFailure, error) {
	if failure == nil || !apppackage.ValidServiceName(failure.Service) {
		return nil, nil
	}
	if _, ok := phases[failure.Phase]; !ok {
		return nil, nil
	}
	switch failure.Reason {
	case "image_pull_failed", "compose_failed", "port_conflict", "docker_unavailable",
		"exit_nonzero", "exited", "unhealthy", "timeout", "init_incomplete", "unobserved",
		"http_probe_failed", "healthcheck_missing":
	default:
		return nil, nil
	}
	safe := *failure
	if safe.Diagnostic != "" {
		redact, err := s.logRedactor(tx, instanceID)
		if err != nil {
			return nil, err
		}
		safe.Diagnostic = redact.Replace(safe.Diagnostic)
		safe.Diagnostic = strings.ToValidUTF8(safe.Diagnostic[:min(len(safe.Diagnostic), 4096)], "")
	}
	return &safe, nil
}

func normalizeServiceReports(services []model.ServiceReport) []model.ServiceReport {
	seen := make(map[string]bool, len(services))
	return slices.DeleteFunc(services, func(report model.ServiceReport) bool {
		if !apppackage.ValidServiceName(report.Service) || seen[report.Service] {
			return true
		}
		switch report.State {
		case "pending", "created", "running", "restarting", "stopped", "completed", "failed", "paused", "dead", "unknown":
		default:
			return true
		}
		switch report.Health {
		case "", "unknown", "starting", "healthy", "unhealthy":
		default:
			return true
		}
		seen[report.Service] = true
		return false
	})
}

func (s *Server) saveReport(tx *sql.Tx, hostID string, body model.InstanceReport, strict bool) error {
	var instanceID string
	err := tx.QueryRow(`SELECT d.instance_id FROM deployments d JOIN instances i ON i.id=d.instance_id
		WHERE d.id=? AND d.host_id=? AND d.generation=? AND i.retired=0`,
		body.DeploymentID, hostID, body.Generation).Scan(&instanceID)
	if errors.Is(err, sql.ErrNoRows) && !strict {
		return nil
	}
	if err != nil {
		return err
	}

	var prior model.InstanceReport
	if strict || body.Logs == nil || body.Resources.CPUPercent == nil || body.Resources.MemoryUsed == nil {
		prior, err = scanJSON[model.InstanceReport](tx.QueryRow("SELECT body FROM reports WHERE deployment_id=?", body.DeploymentID))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if strict && prior.Generation == body.Generation {
			// The Agent only collects this generation after journaling the
			// result. Its same-generation heartbeat is a later observation.
			return nil
		}
	}

	switch body.State {
	case "running", "stopped", "degraded", "uninstalled", "unknown":
	default:
		body.State = "unknown"
	}
	switch body.Health {
	case "healthy", "unhealthy", "starting", "unknown":
	default:
		body.Health = "unknown"
	}
	if len(body.Logs) > 250 {
		body.Logs = body.Logs[len(body.Logs)-250:]
	}
	body.TerminalTargets = slices.DeleteFunc(body.TerminalTargets, func(target model.TerminalTarget) bool {
		return !model.ValidTerminalContainer(target.ID) || target.Name == "" || target.Service == ""
	})
	if len(body.Logs) > 0 {
		redact, err := s.logRedactor(tx, instanceID)
		if err != nil {
			return err
		}
		for j := range body.Logs {
			line := &body.Logs[j]
			line.Line = redact.Replace(line.Line)
			line.Service = redact.Replace(line.Service)
			if len(line.Line) > 4096 {
				line.Line = line.Line[:4096]
			}
			if len(line.Service) > 128 {
				line.Service = line.Service[:128]
			}
		}
	}
	if body.Logs == nil {
		body.Logs = prior.Logs
	}
	if body.Resources == (model.Resources{}) {
		body.Resources = prior.Resources
	} else {
		if body.Resources.CPUPercent == nil {
			body.Resources.CPUPercent = prior.Resources.CPUPercent
		}
		if body.Resources.MemoryUsed == nil {
			body.Resources.MemoryUsed = prior.Resources.MemoryUsed
			if body.Resources.MemoryTotal == 0 {
				body.Resources.MemoryTotal = prior.Resources.MemoryTotal
			}
		}
	}

	i, err := getInstanceRow(tx, instanceID)
	if err != nil {
		return err
	}
	i.ObservedState = body.State
	i.Health = body.Health
	body.Services = normalizeServiceReports(body.Services)
	i.Services = body.Services
	i.UpdatedAt = time.Now().UTC()
	if _, err := tx.Exec("UPDATE instances SET body=? WHERE id=?", encode(i), i.ID); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO reports VALUES(?,?) ON CONFLICT(deployment_id) DO UPDATE SET body=excluded.body", body.DeploymentID, encode(body))
	return err
}

func (s *Server) logRedactor(tx *sql.Tx, instanceID string) (*strings.Replacer, error) {
	rows, err := tx.Query("SELECT id,value FROM secrets WHERE instance_id=?", instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	const marker = "[redacted]"
	// Agent logs can already contain the marker. Match it as a whole, after
	// any longer Secret but before a shorter fragment that occurs within it.
	fragments := map[string]struct{}{marker: {}}
	for rows.Next() {
		var ref string
		var sealed []byte
		if err := rows.Scan(&ref, &sealed); err != nil {
			return nil, err
		}
		value, err := s.store.openSecret(instanceID, ref, sealed)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.FieldsFunc(value, func(r rune) bool { return r == '\r' || r == '\n' }) {
			fragments[line] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	values := make([]string, 0, len(fragments))
	for fragment := range fragments {
		values = append(values, fragment)
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	replacements := make([]string, 0, 2*len(values))
	for _, value := range values {
		replacements = append(replacements, value, marker)
	}
	return strings.NewReplacer(replacements...), nil
}
