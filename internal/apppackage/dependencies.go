package apppackage

import (
	"encoding/json"
	"fmt"
)

const (
	ServiceStarted               = "service_started"
	ServiceHealthy               = "service_healthy"
	ServiceCompletedSuccessfully = "service_completed_successfully"
)

type Dependencies map[string]Dependency

type Dependency struct {
	Condition string `json:"condition"`
}

func (d *Dependencies) UnmarshalJSON(data []byte) error {
	type mapping Dependencies
	if len(data) == 0 || data[0] != '[' {
		return decodeJSONDocument(data, (*mapping)(d))
	}
	var names []string
	if err := decodeJSONDocument(data, &names); err != nil {
		return err
	}
	deps := make(Dependencies, len(names))
	for _, name := range names {
		if _, exists := deps[name]; exists {
			return fmt.Errorf("duplicate dependency %s", name)
		}
		deps[name] = Dependency{Condition: ServiceStarted}
	}
	*d = deps
	return nil
}

func (d Dependencies) MarshalJSON() ([]byte, error) {
	// Existing Releases and Agent journals use the short form for start order.
	if !d.hasReadinessCondition() {
		return json.Marshal(serviceNames(d))
	}
	type mapping Dependencies
	return json.Marshal(mapping(d))
}

func (d Dependencies) hasReadinessCondition() bool {
	for _, dependency := range d {
		if dependency.Condition != ServiceStarted {
			return true
		}
	}
	return false
}

type dependencyNode struct {
	init        bool
	healthcheck *Healthcheck
	dependsOn   Dependencies
}

func validateDependencies(graph map[string]dependencyNode) error {
	visiting := make(map[string]bool)
	visited := make(map[string]bool)
	var walk func(string) error
	walk = func(name string) error {
		if visited[name] {
			return nil
		}
		if visiting[name] {
			return fmt.Errorf("cyclic service dependency involving %s", name)
		}
		visiting[name] = true
		for target, dependency := range graph[name].dependsOn {
			node, exists := graph[target]
			if !exists {
				return fmt.Errorf("service %s depends on unknown service %s", name, target)
			}
			if err := dependency.validate(node); err != nil {
				return fmt.Errorf("service %s dependency on %s: %w", name, target, err)
			}
			if err := walk(target); err != nil {
				return err
			}
		}
		delete(visiting, name)
		visited[name] = true
		return nil
	}
	longRunning := false
	for name, node := range graph {
		longRunning = longRunning || !node.init
		if err := walk(name); err != nil {
			return err
		}
	}
	if !longRunning {
		return fmt.Errorf("at least one long-running service is required")
	}
	return nil
}

func (d Dependency) validate(node dependencyNode) error {
	switch d.Condition {
	case ServiceStarted, ServiceHealthy:
		if node.init {
			return fmt.Errorf("initialization tasks require service_completed_successfully")
		}
		if d.Condition == ServiceHealthy && node.healthcheck != nil && node.healthcheck.Disable {
			return fmt.Errorf("service_healthy cannot target a disabled healthcheck")
		}
	case ServiceCompletedSuccessfully:
		if !node.init {
			return fmt.Errorf("service_completed_successfully requires an initialization task")
		}
	default:
		return fmt.Errorf("invalid dependency condition %q", d.Condition)
	}
	return nil
}
