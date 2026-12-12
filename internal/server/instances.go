package server

import (
	"cmp"
	"crypto/hmac"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

type installRequest struct {
	SourceID             string         `json:"sourceId,omitempty"`
	AppID                string         `json:"appId"`
	Version              string         `json:"version"`
	InstanceID           string         `json:"instanceId"`
	HostID               string         `json:"hostId"`
	Config               map[string]any `json:"config"`
	InheritDataFrom      string         `json:"inheritDataFrom,omitempty"`
	ExpectedSourceCommit string         `json:"expectedSourceCommit,omitempty"`
}

func getInstanceRow(tx *sql.Tx, id string) (model.Instance, error) {
	return scanJSON[model.Instance](tx.QueryRow("SELECT body FROM instances WHERE id=?", id))
}

func accepted(w http.ResponseWriter, op model.Operation) {
	w.Header().Set("Location", api+"/operations/"+op.ID)
	reply(w, 202, map[string]string{"operationId": op.ID, "instanceId": op.InstanceID, "status": op.Status})
}

func (s *Server) install(w http.ResponseWriter, r *http.Request) error {
	var body installRequest
	if err := readJSON(w, r, &body, 1<<20); err != nil {
		return err
	}
	if !slug.MatchString(body.InstanceID) || len(body.InstanceID) > 63 || body.HostID == "" {
		return issue(422, "INVALID_INSTALL", "Provide a lowercase instance ID (up to 63 characters) and a target Host.")
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 255 {
		return issue(400, "INVALID_IDEMPOTENCY_KEY", "Use a key of at most 255 characters.")
	}
	hash := s.store.requestHash(body)
	var op model.Operation
	err := s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		if key != "" {
			var storedHash []byte
			var operationID string
			err := tx.QueryRow("SELECT request_hash,operation_id FROM install_keys WHERE key=?", key).Scan(&storedHash, &operationID)
			if err == nil {
				if !hmac.Equal(hash, storedHash) {
					return issue(409, "IDEMPOTENCY_CONFLICT", "The key was already used with a different request.")
				}
				op, err = scanJSON[model.Operation](tx.QueryRow("SELECT body FROM operations WHERE id=?", operationID))
				return err
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		p, source, err := s.findApp(r.Context(), tx, body.SourceID, body.AppID, body.Version, body.ExpectedSourceCommit)
		if err != nil {
			return err
		}
		host, err := scanJSON[model.Host](tx.QueryRow("SELECT body FROM hosts WHERE id=?", body.HostID))
		if errors.Is(err, sql.ErrNoRows) {
			return issue(404, "HOST_NOT_FOUND", "The target Host does not exist.")
		}
		if err != nil {
			return err
		}
		if host.ManagementStatus != "active" {
			return issue(409, "HOST_MAINTENANCE", "The target Host is in maintenance.")
		}
		if _, err := getInstanceRow(tx, body.InstanceID); err == nil {
			return issue(409, "INSTANCE_EXISTS", "The instance ID is already reserved.")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var sourceDeploymentID string
		if body.InheritDataFrom != "" {
			sourceDeploymentID, err = validateInheritanceSource(tx, body.InheritDataFrom, host.ID, p.Manifest.Metadata.ID)
			if err != nil {
				return err
			}
		}

		now := time.Now().UTC()
		dep := model.Deployment{ID: randomID("dep_"), InstanceID: body.InstanceID, HostID: body.HostID, ComposeProject: randomID("dy-"), Generation: 1}
		instance := model.Instance{
			ID: body.InstanceID, PackageID: p.Manifest.Metadata.ID, PackageVersion: p.Manifest.Metadata.Version,
			HostID: dep.HostID, DeploymentID: dep.ID, ComposeProject: dep.ComposeProject, Generation: 1,
			DesiredState: "running", ObservedState: "unknown", Health: "unknown", ConfigFields: p.Manifest.Spec.Config, UpdatedAt: now,
		}
		if _, err := tx.Exec("INSERT INTO instances(id,body) VALUES(?,?)", instance.ID, encode(instance)); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO deployments VALUES(?,?,?,?,?)", dep.ID, instance.ID, dep.HostID, dep.Generation, dep.ComposeProject); err != nil {
			return err
		}
		if sourceDeploymentID != "" {
			if _, err := tx.Exec("INSERT INTO inherited_data(deployment_id,source_deployment_id) VALUES(?,?)", dep.ID, sourceDeploymentID); err != nil {
				return err
			}
		}
		rel, err := s.prepareRelease(tx, p, &source, instance.ID, 1, body.Config, nil)
		if err != nil {
			return err
		}
		if err := checkHostPorts(tx, dep.HostID, instance.ID, rel.Plan); err != nil {
			return err
		}
		applyRelease(&instance, rel)
		op, err = s.enqueue(tx, &instance, rel.ID, "install", "running")
		if err != nil {
			return err
		}
		if key != "" {
			_, err = tx.Exec("INSERT INTO install_keys VALUES(?,?,?)", key, hash, op.ID)
		}
		return err
	})
	if err != nil {
		return err
	}
	accepted(w, op)
	return nil
}

func applyRelease(i *model.Instance, rel release) {
	i.Config = rel.Config
	i.SecretKeys = []string{}
	for _, field := range i.ConfigFields {
		if _, ok := rel.Plan.SecretRefs[field.Key]; ok {
			i.SecretKeys = append(i.SecretKeys, field.Key)
		}
	}
	i.CurrentReleaseID = rel.ID
	i.Revision = rel.Revision
	// A stored empty list distinguishes a Release without bindings from an older instance record.
	i.Ports = []model.PublishedPort{}
	for name, service := range rel.Plan.Compose.Services {
		for _, port := range service.Ports {
			i.Ports = append(i.Ports, model.PublishedPort{Service: name, Port: port})
		}
	}
	slices.SortFunc(i.Ports, func(a, b model.PublishedPort) int {
		return cmp.Or(cmp.Compare(a.Published, b.Published), cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Service, b.Service))
	})
}

type hostPort struct {
	number   int
	protocol string
}

const releaseBindings = `
	CROSS JOIN json_each(CAST(r.body AS TEXT),'$.plan.compose.services') service
	CROSS JOIN json_each(service.value,'$.ports') binding`

// checkHostPorts rejects a plan that publishes a port another instance on the
// Host still reserves. Stopped and failed instances keep their ports so they can
// start again. A queued or running change reserves the ports of both its current
// and target release, because either may hold them when the change finishes.
// The supported bind addresses overlap, so ownership is per port and protocol.
func checkHostPorts(tx *sql.Tx, hostID, instanceID string, plan apppackage.Plan) error {
	wanted := make(map[hostPort]bool)
	for _, service := range plan.Compose.Services {
		for _, port := range service.Ports {
			wanted[hostPort{port.Published, port.Protocol}] = true
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	rows, err := tx.Query(`SELECT i.id, json_extract(binding.value,'$.published'), json_extract(binding.value,'$.protocol')
		FROM deployments d
		JOIN instances i ON i.id=d.instance_id
		LEFT JOIN operations o ON o.id=json_extract(CAST(i.body AS TEXT),'$.operationId')
		JOIN releases r ON r.id IN (`+currentReleaseID+`, `+pendingReleaseID+`)`+releaseBindings+`
		WHERE d.host_id=? AND i.id<>? AND i.retired=0
		ORDER BY i.id, 2, 3`, hostID, instanceID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var holder string
		var port hostPort
		if err := rows.Scan(&holder, &port.number, &port.protocol); err != nil {
			return err
		}
		if wanted[port] {
			return issue(409, "PORT_CONFLICT", fmt.Sprintf("Port %d/%s on this Host is reserved by instance %s.", port.number, port.protocol, holder))
		}
	}
	return rows.Err()
}

func configError() error {
	return issue(422, "CONFIG_VALIDATION_FAILED", "Check the package configuration field types, required values, and allowed options.")
}

func (s *Server) prepareRelease(tx *sql.Tx, p *apppackage.Package, source *packageSource, instanceID string, revision int64, input map[string]any, prior *release) (release, error) {
	cfg, err := p.Normalize(input)
	if err != nil {
		return release{}, configError()
	}
	plan, err := p.Prepare(cfg)
	if errors.Is(err, apppackage.ErrDeploymentTooLarge) {
		return release{}, deploymentTooLarge()
	}
	if err != nil {
		return release{}, configError()
	}
	plain := map[string]any{}
	sensitive := map[string]bool{}
	for _, field := range p.Manifest.Spec.Config {
		if field.Sensitive() {
			sensitive[field.Key] = true
		}
	}
	for key, value := range cfg {
		if !sensitive[key] {
			plain[key] = value
		}
	}
	secrets := make(map[string]string, len(plan.SecretRefs))
	for key := range plan.SecretRefs {
		value, ok := cfg[key].(string)
		if !ok {
			return release{}, configError()
		}
		secrets[key] = value
		if prior != nil {
			if id, ok := prior.Plan.SecretRefs[key]; ok {
				prev, err := s.store.secret(tx, instanceID, id)
				if err != nil {
					return release{}, err
				}
				if value == prev {
					plan.SecretRefs[key] = id
					continue
				}
			}
		}
		id, err := s.store.putSecret(tx, instanceID, value)
		if err != nil {
			return release{}, err
		}
		plan.SecretRefs[key] = id
	}
	if err := apppackage.ValidateMaterialization(plan, secrets); err != nil {
		if errors.Is(err, apppackage.ErrDeploymentTooLarge) {
			return release{}, deploymentTooLarge()
		}
		return release{}, configError()
	}
	appYAML, composeYAML := p.Source()
	rel := release{Source: source, ID: randomID("rel_"), Plan: plan, Config: plain, AppYAML: appYAML, ComposeYAML: composeYAML, Revision: revision, CreatedAt: time.Now().UTC()}
	_, err = tx.Exec("INSERT INTO releases VALUES(?,?,?)", rel.ID, instanceID, encode(rel))
	return rel, err
}

func (s *Server) enqueue(tx *sql.Tx, i *model.Instance, rel, kind, desired string) (model.Operation, error) {
	now := time.Now().UTC()
	op := model.Operation{ID: randomID("op_"), Type: kind, InstanceID: i.ID, HostID: i.HostID, Generation: i.Generation, Status: "queued", Phase: "queued", CreatedAt: now}
	task, err := s.taskFor(tx, op, rel, desired)
	if err != nil {
		return op, err
	}
	managedStartup := task.Plan.RequiresManagedStartup()
	// The Host capability says whether it can take over retained data, which only
	// a new reuse needs. Claiming holds back Agents that ignore source chains.
	inheritance := kind == "install" && len(task.InheritDeploymentIDs) != 0
	if managedStartup || inheritance {
		host, err := scanJSON[model.Host](tx.QueryRow("SELECT body FROM hosts WHERE id=?", i.HostID))
		if err != nil {
			return op, err
		}
		if managedStartup && !host.ManagedStartupSupported {
			return op, issue(409, "AGENT_UPGRADE_REQUIRED", "The target Host must report support for managed application startup.")
		}
		if inheritance && !host.DataInheritanceSupported {
			return op, issue(409, "AGENT_UPGRADE_REQUIRED", "The target Host must report support for data inheritance. Upgrade its Agent, or check the Agent log for why it cannot move data.")
		}
	}
	if kind == "install" || kind == "apply_config" {
		// Reserve room for the longest operation type using the full
		// release and for a deployment generation with more digits.
		task.Type = "apply_config"
		task.Deployment.Generation = math.MaxInt64
	}
	if _, ok := encodeTask(task); !ok {
		return op, deploymentTooLarge()
	}
	i.DesiredState = desired
	i.OperationID = op.ID
	i.UpdatedAt = now
	if _, err := tx.Exec("INSERT INTO operations VALUES(?,?,?,?,?,?,?)", op.ID, i.ID, i.HostID, rel, desired, op.Status, encode(op)); err != nil {
		return op, err
	}
	if _, err := tx.Exec("UPDATE instances SET body=? WHERE id=?", encode(i), i.ID); err != nil {
		return op, err
	}
	return op, saveEvent(tx, op, "queued", "Waiting for the assigned Agent.")
}

func saveEvent(tx *sql.Tx, op model.Operation, phase, message string) error {
	event := model.OperationEvent{Generation: op.Generation, Phase: phase, Message: message, Failure: op.Failure, At: time.Now().UTC()}
	_, err := tx.Exec("INSERT INTO events VALUES(?,?,?) ON CONFLICT(operation_id,phase) DO NOTHING", op.ID, phase, encode(event))
	return err
}

const currentReleaseID = `json_extract(CAST(i.body AS TEXT),'$.currentReleaseId')`

const pendingReleaseID = `CASE WHEN o.status IN ('queued','running') AND o.release_id<>` + currentReleaseID + ` THEN o.release_id END`

const releaseBindingsJSON = `SELECT json_group_array(json_set(binding.value,'$.service',service.key)
	ORDER BY json_extract(binding.value,'$.published'), json_extract(binding.value,'$.protocol'), service.key)
	FROM releases r` + releaseBindings + ` WHERE r.id=`

const instanceView = `SELECT i.body, COALESCE(o.status,''),
	CASE WHEN json_type(CAST(i.body AS TEXT),'$.ports') IS NULL THEN (` + releaseBindingsJSON + currentReleaseID + `) END,
	(` + releaseBindingsJSON + pendingReleaseID + `)
	FROM instances i
	LEFT JOIN operations o ON o.id=json_extract(CAST(i.body AS TEXT),'$.operationId')`

func scanInstanceView(row scanner) (model.Instance, error) {
	var i model.Instance
	var body, ports, pendingPorts []byte
	var status string
	if err := row.Scan(&body, &status, &ports, &pendingPorts); err != nil {
		return i, err
	}
	if err := decode(body, &i); err != nil {
		return i, err
	}
	if ports != nil {
		if err := decode(ports, &i.Ports); err != nil {
			return i, err
		}
	}
	if len(i.Ports) == 0 {
		i.Ports = nil
	}
	if err := decode(pendingPorts, &i.PendingPorts); err != nil {
		return i, err
	}
	i.OperationStatus = status
	return i, nil
}

func (s *Server) listInstances(w http.ResponseWriter, r *http.Request) error {
	rows, err := s.store.db.QueryContext(r.Context(), instanceView+" WHERE i.retired=0 ORDER BY i.id")
	instances, err := collectRows(rows, err, scanInstanceView)
	if err != nil {
		return err
	}
	reply(w, 200, instances)
	return nil
}

func (s *Server) getInstance(w http.ResponseWriter, r *http.Request) error {
	i, err := scanInstanceView(s.store.db.QueryRowContext(r.Context(), instanceView+" WHERE i.id=?", r.PathValue("id")))
	if err != nil {
		return err
	}
	// Release IDs are immutable. The current Catalog may point to a different
	// commit or no longer contain this source at all.
	source, err := scanJSON[*packageSource](s.store.db.QueryRowContext(r.Context(),
		`SELECT COALESCE(json_extract(CAST(body AS TEXT),'$.source'),'null') FROM releases WHERE id=? AND instance_id=?`,
		i.CurrentReleaseID, i.ID))
	if err != nil {
		return err
	}
	reply(w, 200, struct {
		model.Instance
		Source *packageSource `json:"source,omitempty"`
	}{i, source})
	return nil
}

func (s *Server) action(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Action string `json:"action"`
	}
	if err := readJSON(w, r, &body, 16384); err != nil {
		return err
	}
	switch body.Action {
	case "start", "stop", "restart":
		return s.mutate(w, r, body.Action, 0, nil)
	default:
		return issue(422, "INVALID_ACTION", "Choose start, stop, or restart.")
	}
}

func (s *Server) uninstall(w http.ResponseWriter, r *http.Request) error {
	if r.URL.Query().Has("purge") {
		return issue(422, "INVALID_ACTION", "Uninstall always retains stored data.")
	}
	return s.mutate(w, r, "uninstall", 0, nil)
}

func (s *Server) configure(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Config           map[string]any `json:"config"`
		ExpectedRevision int64          `json:"expectedRevision"`
	}
	if err := readJSON(w, r, &body, 1<<20); err != nil {
		return err
	}
	if len(body.Config) == 0 || body.ExpectedRevision < 1 {
		return issue(422, "INVALID_CONFIG_REQUEST", "Provide changed fields and a positive expectedRevision.")
	}
	return s.mutate(w, r, "apply_config", body.ExpectedRevision, body.Config)
}

func (s *Server) mutate(w http.ResponseWriter, r *http.Request, kind string, revision int64, patch map[string]any) error {
	var op model.Operation
	// Serialize generation changes with terminal registration and attachment.
	s.terminals.mu.Lock()
	err := s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		var retired bool
		var raw []byte
		id := r.PathValue("id")
		err := tx.QueryRow("SELECT retired,body FROM instances WHERE id=?", id).Scan(&retired, &raw)
		if err != nil {
			return err
		}
		var i model.Instance
		if err := decode(raw, &i); err != nil {
			return err
		}
		var active string
		err = tx.QueryRow("SELECT id FROM operations WHERE instance_id=? AND status IN ('queued','running')", id).Scan(&active)
		if err == nil {
			return issue(409, "OPERATION_IN_PROGRESS", "Wait for the current instance operation to finish.")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if retired || (i.DesiredState == "uninstalled" && kind != "uninstall") {
			return issue(409, "INSTANCE_UNINSTALLED", "The instance is uninstalled or marked for uninstall.")
		}
		if kind == "apply_config" && revision != i.Revision {
			return issue(409, "REVISION_CONFLICT", "Reload the instance before saving changes.")
		}
		releaseID := i.CurrentReleaseID
		desired := i.DesiredState
		switch kind {
		case "start":
			desired = "running"
		case "stop":
			desired = "stopped"
		case "restart":
			if desired != "running" {
				return issue(409, "INSTANCE_STOPPED", "Start the instance before restarting it.")
			}
		case "uninstall":
			desired = "uninstalled"
		case "apply_config":
			rel, err := s.changedConfig(tx, i, patch)
			if err != nil {
				return err
			}
			if err := checkHostPorts(tx, i.HostID, i.ID, rel.Plan); err != nil {
				return err
			}
			releaseID = rel.ID
		}
		i.Generation++
		if _, err := tx.Exec("UPDATE deployments SET generation=? WHERE instance_id=?", i.Generation, id); err != nil {
			return err
		}
		op, err = s.enqueue(tx, &i, releaseID, kind, desired)
		return err
	})
	if err == nil {
		for _, session := range s.terminals.sessions {
			if session.request.Deployment.InstanceID == op.InstanceID {
				session.cancel(terminalReason("deployment_changed"))
			}
		}
	}
	s.terminals.mu.Unlock()
	if err != nil {
		return err
	}
	accepted(w, op)
	return nil
}

func (s *Server) changedConfig(tx *sql.Tx, i model.Instance, patch map[string]any) (release, error) {
	prior, err := scanJSON[release](tx.QueryRow("SELECT body FROM releases WHERE instance_id=? AND id=?", i.ID, i.CurrentReleaseID))
	if err != nil {
		return release{}, err
	}
	p, err := apppackage.ParseSnapshot(prior.AppYAML, prior.ComposeYAML)
	if err != nil {
		return release{}, err
	}
	values := map[string]any{}
	for key, value := range prior.Config {
		values[key] = value
	}
	for key, ref := range prior.Plan.SecretRefs {
		value, err := s.store.secret(tx, i.ID, ref)
		if err != nil {
			return release{}, err
		}
		values[key] = value
	}
	for _, field := range p.Manifest.Spec.Config {
		if _, ok := patch[field.Key]; ok && field.Immutable {
			return release{}, issue(422, "IMMUTABLE_CONFIG", "The field "+field.Key+" cannot be modified.")
		}
	}
	for key, value := range patch {
		values[key] = value
	}
	return s.prepareRelease(tx, p, prior.Source, i.ID, i.Revision+1, values, &prior)
}

func (s *Server) listOperations(w http.ResponseWriter, r *http.Request) error {
	id := strings.TrimSpace(r.URL.Query().Get("instanceId"))
	ops, err := collectJSON[model.Operation](s.store.db.QueryContext(r.Context(),
		"SELECT body FROM operations WHERE (?='' OR instance_id=?) ORDER BY rowid DESC LIMIT 100", id, id))
	if err != nil {
		return err
	}
	reply(w, 200, ops)
	return nil
}

func (s *Server) getOperation(w http.ResponseWriter, r *http.Request) error {
	op, err := scanJSON[model.Operation](s.store.db.QueryRowContext(r.Context(), "SELECT body FROM operations WHERE id=?", r.PathValue("id")))
	if err != nil {
		return err
	}
	reply(w, 200, op)
	return nil
}
