package apppackage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Plan struct {
	Compose    Composition       `json:"compose"`
	Storage    []Storage         `json:"storage,omitempty"`
	Health     *Probe            `json:"health,omitempty"`
	SecretRefs map[string]string `json:"secretRefs,omitempty"`
}

type Composition struct {
	Services map[string]Service       `json:"services"`
	Networks map[string]Network       `json:"networks,omitempty"`
	Configs  map[string]ReleaseConfig `json:"configs,omitempty"`
}

type Service struct {
	Image       string              `json:"image"`
	Restart     string              `json:"restart"`
	Init        bool                `json:"init,omitempty"`
	Environment map[string]EnvValue `json:"environment,omitempty"`
	Command     []string            `json:"command,omitzero"`
	Entrypoint  []string            `json:"entrypoint,omitzero"`
	Ports       []Port              `json:"ports,omitempty"`
	Mounts      []Mount             `json:"mounts,omitempty"`
	Networks    []string            `json:"networks,omitempty"`
	DependsOn   Dependencies        `json:"dependsOn,omitempty"`
	Healthcheck *Healthcheck        `json:"healthcheck,omitempty"`
	Configs     []ConfigMount       `json:"configs,omitempty"`
	MemoryBytes int64               `json:"memoryBytes,omitempty"`
	CPULimit    float64             `json:"cpuLimit,omitempty"`
}

type EnvValue struct {
	Literal   *string `json:"literal,omitempty"`
	SecretKey string  `json:"secretKey,omitempty"`
}

type Port struct {
	Host      string `json:"host"`
	Published int    `json:"published"`
	Target    int    `json:"target"`
	Protocol  string `json:"protocol"`
}

type Mount struct {
	StorageID string `json:"storageId"`
	Target    string `json:"target"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

type Probe struct {
	Service         string `json:"service"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Path            string `json:"path"`
	IntervalSeconds int    `json:"intervalSeconds"`
	TimeoutSeconds  int    `json:"timeoutSeconds"`
}

func (p Plan) ServiceNames() []string {
	return serviceNames(p.Compose.Services)
}

// HasStartupDependencies reports whether execution must manage job completion or readiness.
func (p Plan) HasStartupDependencies() bool {
	for _, service := range p.Compose.Services {
		if service.Init || service.DependsOn.hasReadinessCondition() {
			return true
		}
	}
	return false
}

func requiresManagedStartup(init bool, dependencies Dependencies, entrypoint []string, check *Healthcheck) bool {
	return init || dependencies.hasReadinessCondition() || entrypoint != nil || (check != nil && check.Disable)
}

// RequiresManagedStartup reports whether an Agent needs the extended package contract.
func (p Plan) RequiresManagedStartup() bool {
	if len(p.Compose.Configs) != 0 {
		return true
	}
	for _, service := range p.Compose.Services {
		if requiresManagedStartup(service.Init, service.DependsOn, service.Entrypoint, service.Healthcheck) {
			return true
		}
	}
	return false
}

func (p *Package) Prepare(input map[string]any) (Plan, error) {
	config, err := p.Normalize(input)
	if err != nil {
		return Plan{}, err
	}

	plan := Plan{
		Compose: Composition{
			Services: make(map[string]Service, len(p.compose.Services)),
			Networks: p.compose.Networks,
			Configs:  p.compose.Configs,
		},
		Storage:    p.Manifest.Spec.Storage,
		SecretRefs: make(map[string]string),
	}
	for _, f := range p.Manifest.Spec.Config {
		if _, exists := config[f.Key]; f.Sensitive() && exists {
			plan.SecretRefs[f.Key] = f.Key
		}
	}
	for name, source := range p.compose.Services {
		service, err := p.renderService(source, config, plan.SecretRefs)
		if err != nil {
			return Plan{}, fmt.Errorf("service %s: %w", name, err)
		}
		plan.Compose.Services[name] = service
	}
	if p.Manifest.Spec.Health != nil {
		probe, err := p.renderProbe(plan.Compose)
		if err != nil {
			return Plan{}, err
		}
		plan.Health = probe
	}
	if err := checkExpandedSize(plan, nil, "", false); err != nil {
		return Plan{}, err
	}
	if err := plan.validate(); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

func (p *Package) renderService(source serviceTemplate, config map[string]any, secretRefs map[string]string) (Service, error) {
	service := Service{
		Image:       source.Image,
		Restart:     source.Restart,
		Init:        source.Init,
		Networks:    source.Networks,
		DependsOn:   source.DependsOn,
		Healthcheck: source.Healthcheck,
		Configs:     source.Configs,
		Environment: make(map[string]EnvValue, len(source.Environment)),
	}
	if service.Restart == "" {
		service.Restart = "unless-stopped"
		if service.Init {
			service.Restart = "no"
		}
	}
	if service.Init && service.Healthcheck == nil {
		service.Healthcheck = &Healthcheck{Disable: true}
	}
	if limits := p.Manifest.Spec.Resources; limits != nil {
		service.MemoryBytes, _ = parseMemory(limits.MemoryLimit)
		service.CPULimit = limits.CPULimit
	}
	for key, value := range source.Environment {
		ref := reference(value)
		if _, exists := secretRefs[ref]; exists {
			service.Environment[key] = EnvValue{SecretKey: ref}
			continue
		}
		literal := expand(value, config)
		service.Environment[key] = EnvValue{Literal: &literal}
	}
	service.Command = mapArgs(source.Command, func(arg string) string { return expand(arg, config) })
	service.Entrypoint = mapArgs(source.Entrypoint, func(arg string) string { return expand(arg, config) })
	for _, port := range source.Ports {
		binding, err := p.parsePort(port, false)
		if err != nil {
			return Service{}, err
		}
		host := expand(binding.host, config)
		hostPort, hostErr := strconv.Atoi(expand(binding.published, config))
		targetPort, targetErr := strconv.Atoi(expand(binding.target, config))
		if hostErr != nil || targetErr != nil || !validHostBinding(host) || !validPort(hostPort) || !validPort(targetPort) {
			return Service{}, fmt.Errorf("published and target ports require valid configured values and a permitted host address")
		}
		service.Ports = append(service.Ports, Port{
			Host: host, Published: hostPort, Target: targetPort, Protocol: binding.protocol,
		})
	}
	for _, volume := range source.Volumes {
		mount, err := p.parseMount(volume)
		if err != nil {
			return Service{}, err
		}
		service.Mounts = append(service.Mounts, mount)
	}
	return service, nil
}

func mapArgs(args []string, transform func(string) string) []string {
	if args == nil {
		return nil
	}
	mapped := make([]string, len(args))
	for i, arg := range args {
		mapped[i] = transform(arg)
	}
	return mapped
}

func (p *Package) renderProbe(compose Composition) (*Probe, error) {
	serviceName, targetPort := p.probeSelector()
	config := p.Manifest.Spec.Health
	var probe *Probe
	interval, timeout := config.timings()
	for name, service := range compose.Services {
		if serviceName != "" && name != serviceName {
			continue
		}
		for _, port := range service.Ports {
			if port.Protocol != "tcp" || (targetPort != 0 && port.Target != targetPort) {
				continue
			}
			if probe != nil {
				return nil, fmt.Errorf("health requires a single published TCP port matching the selected service and target")
			}
			probe = &Probe{
				Service: name, Host: "127.0.0.1", Port: port.Published, Path: config.Path,
				IntervalSeconds: interval, TimeoutSeconds: timeout,
			}
		}
	}
	if probe == nil {
		return nil, fmt.Errorf("health has no matching published TCP port")
	}
	return probe, nil
}

func (p Plan) validate() error {
	if len(p.Compose.Services) == 0 {
		return fmt.Errorf("deployment has no services")
	}
	if err := validateStorage(p.Storage); err != nil {
		return err
	}
	storage := make(map[string]string, len(p.Storage))
	for _, s := range p.Storage {
		storage[s.ID] = s.MountPath
	}
	for key, ref := range p.SecretRefs {
		if !validKey(key) || ref == "" || !validText(ref) {
			return fmt.Errorf("deployment has an invalid secret reference")
		}
	}
	for name := range p.Compose.Networks {
		if !idPattern.MatchString(name) {
			return fmt.Errorf("deployment has an invalid network name")
		}
	}
	if err := validateReleaseConfigs(p.Compose.Configs); err != nil {
		return err
	}
	published := make(map[string]bool)
	storageUsed := make(map[string]bool)
	dependencies := make(map[string]dependencyNode, len(p.Compose.Services))
	for name, service := range p.Compose.Services {
		if !ValidServiceName(name) {
			return fmt.Errorf("deployment has an invalid service name")
		}
		if err := p.validateService(service, storage, storageUsed, published); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
		dependencies[name] = dependencyNode{service.Init, service.Healthcheck, service.DependsOn}
	}
	if err := validateDependencies(dependencies); err != nil {
		return err
	}
	if err := checkStorageUsed(p.Storage, storageUsed); err != nil {
		return err
	}
	if h := p.Health; h != nil {
		return p.validateProbe(*h)
	}
	return nil
}

func (p Plan) validateService(service Service, storage map[string]string, storageUsed, published map[string]bool) error {
	if !validImage(service.Image) || service.Restart == "" || !validRestart(service.Restart) {
		return fmt.Errorf("deployment has an invalid image or restart policy")
	}
	if err := validateInit(service.Init, service.Restart, len(service.Ports), service.Healthcheck); err != nil {
		return err
	}
	if !validMemoryLimit(service.MemoryBytes) || !validCPULimit(service.CPULimit) {
		return fmt.Errorf("deployment has invalid resource limits")
	}
	if err := validateHealthcheck(service.Healthcheck); err != nil {
		return err
	}
	if err := validateNetworks(service.Networks, p.Compose.Networks); err != nil {
		return err
	}
	for key, value := range service.Environment {
		if !envKeyPattern.MatchString(key) {
			return fmt.Errorf("deployment has an invalid environment variable name")
		}
		if value.SecretKey == "" && value.Literal != nil && validText(*value.Literal) {
			continue
		}
		if _, ok := p.SecretRefs[value.SecretKey]; !ok || value.Literal != nil {
			return fmt.Errorf("deployment has an invalid environment value")
		}
	}
	for _, args := range [][]string{service.Command, service.Entrypoint} {
		for _, arg := range args {
			if !validText(arg) {
				return fmt.Errorf("deployment has an invalid command or entrypoint argument")
			}
		}
	}
	for _, port := range service.Ports {
		if !validHostBinding(port.Host) || !validPort(port.Published) || !validPort(port.Target) ||
			(port.Protocol != "tcp" && port.Protocol != "udp") {
			return fmt.Errorf("deployment has an invalid published port")
		}
		// These are the only two supported bind addresses and they overlap.
		key := strconv.Itoa(port.Published) + "/" + port.Protocol
		if published[key] {
			return fmt.Errorf("deployment publishes port %s more than once", key)
		}
		published[key] = true
	}
	mounted := make(map[string]bool)
	for _, mount := range service.Mounts {
		target, exists := storage[mount.StorageID]
		if !exists || target != mount.Target || mounted[target] {
			return fmt.Errorf("deployment has a duplicate or undeclared storage mount")
		}
		mounted[target], storageUsed[mount.StorageID] = true, true
	}
	return validateConfigMounts(service.Configs, p.Compose.Configs, mounted)
}

func (p Plan) validateProbe(probe Probe) error {
	if probe.Host != "127.0.0.1" || !validProbePath(probe.Path) ||
		!validProbeTimings(probe.IntervalSeconds, probe.TimeoutSeconds) {
		return fmt.Errorf("deployment has an invalid HTTP health probe")
	}
	for _, port := range p.Compose.Services[probe.Service].Ports {
		if port.Protocol == "tcp" && port.Published == probe.Port {
			return nil
		}
	}
	return fmt.Errorf("deployment HTTP health probe does not match a published service port")
}

type composeDocument struct {
	Services map[string]composeService `json:"services"`
	Networks map[string]Network        `json:"networks,omitempty"`
}

type composeService struct {
	Image       string            `json:"image"`
	Restart     string            `json:"restart"`
	Environment map[string]string `json:"environment,omitempty"`
	Command     []string          `json:"command,omitzero"`
	Entrypoint  []string          `json:"entrypoint,omitzero"`
	Ports       []string          `json:"ports,omitempty"`
	Volumes     []composeBind     `json:"volumes,omitempty"`
	Networks    []string          `json:"networks,omitempty"`
	DependsOn   Dependencies      `json:"depends_on,omitempty"`
	Healthcheck *Healthcheck      `json:"healthcheck,omitempty"`
	MemoryBytes int64             `json:"mem_limit,omitempty"`
	CPULimit    float64           `json:"cpus,omitempty"`
	SecurityOpt []string          `json:"security_opt"`
}

type composeBind struct {
	Type     string     `json:"type"`
	Source   string     `json:"source"`
	Target   string     `json:"target"`
	ReadOnly bool       `json:"read_only,omitempty"`
	Bind     bindConfig `json:"bind"`
}

type bindConfig struct {
	CreateHostPath bool `json:"create_host_path"`
}

// ErrDeploymentStorage identifies a failure preparing host-local directories.
var ErrDeploymentStorage = errors.New("could not prepare deployment storage")

// Materialize renders Compose and prepares its bind sources. Only the first
// materialization may initialize missing data directories. Release configs
// can always be reconstructed from their immutable contents.
func Materialize(plan Plan, secretValues map[string]string, deploymentDir string, createStorage bool) ([]byte, error) {
	if !filepath.IsAbs(deploymentDir) || filepath.Clean(deploymentDir) != deploymentDir || deploymentDir == "/" {
		return nil, fmt.Errorf("deployment directory must be a clean absolute path")
	}
	definition, err := renderCompose(plan, secretValues, deploymentDir)
	if err != nil {
		return nil, err
	}
	if err := prepareStorageDirectories(deploymentDir, plan.Storage, createStorage); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDeploymentStorage, err)
	}
	if err := prepareReleaseConfigs(deploymentDir, plan.Compose.Configs, true); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDeploymentStorage, err)
	}
	return definition, nil
}

// ValidateMaterialization checks substituted Compose size before a task is
// stored. The Agent measures again with the actual local storage paths.
func ValidateMaterialization(plan Plan, secretValues map[string]string) error {
	_, err := renderCompose(plan, secretValues, "")
	return err
}

func renderCompose(plan Plan, secretValues map[string]string, deploymentDir string) ([]byte, error) {
	if err := checkExpandedSize(plan, secretValues, deploymentDir, true); err != nil {
		return nil, err
	}
	if err := plan.validate(); err != nil {
		return nil, err
	}
	for key := range plan.SecretRefs {
		if value, exists := secretValues[key]; !exists || !validText(value) {
			return nil, fmt.Errorf("deployment is missing a valid value for secret %s", key)
		}
	}
	doc := composeDocument{
		Services: make(map[string]composeService, len(plan.Compose.Services)),
		Networks: plan.Compose.Networks,
	}
	configPaths := make(map[string]string, len(plan.Compose.Configs))
	for name, config := range plan.Compose.Configs {
		configPaths[name] = composeLiteral(filepath.Join(deploymentDir, configDirectory, configDigest(config)))
	}
	for name, service := range plan.Compose.Services {
		doc.Services[name] = materializeService(service, configPaths, secretValues, deploymentDir)
	}
	definition, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	definition = escapeYAMLJSON(definition)
	if len(definition) > maxDeploymentBytes {
		return nil, ErrDeploymentTooLarge
	}
	return definition, nil
}

func materializeService(service Service, configPaths, secrets map[string]string, deploymentDir string) composeService {
	actual := composeService{
		Image: service.Image, Restart: service.Restart,
		Environment: make(map[string]string, len(service.Environment)),
		Networks:    service.Networks, DependsOn: service.DependsOn, Healthcheck: service.Healthcheck,
		Command: mapArgs(service.Command, composeLiteral), Entrypoint: mapArgs(service.Entrypoint, composeLiteral),
		MemoryBytes: service.MemoryBytes, CPULimit: service.CPULimit,
		SecurityOpt: []string{"no-new-privileges:true"},
	}
	for key, env := range service.Environment {
		if env.SecretKey != "" {
			actual.Environment[key] = composeLiteral(secrets[env.SecretKey])
		} else {
			actual.Environment[key] = composeLiteral(*env.Literal)
		}
	}
	for _, port := range service.Ports {
		actual.Ports = append(actual.Ports, fmt.Sprintf("%s:%d:%d/%s", port.Host, port.Published, port.Target, port.Protocol))
	}
	for _, mount := range service.Mounts {
		actual.Volumes = append(actual.Volumes, composeBind{
			Type: "bind", Source: composeLiteral(filepath.Join(deploymentDir, "data", mount.StorageID)),
			Target: mount.Target, ReadOnly: mount.ReadOnly,
		})
	}
	for _, config := range service.Configs {
		actual.Volumes = append(actual.Volumes, composeBind{
			Type: "bind", Source: configPaths[config.Source],
			Target: config.Target, ReadOnly: true,
		})
	}
	return actual
}

func composeLiteral(value string) string {
	return strings.ReplaceAll(value, "$", "$$")
}

// ValidateDataDirectories checks only the persistent bind sources. Unlike
// Release configs these cannot be reconstructed from the package.
func (p Plan) ValidateDataDirectories(deploymentDir string) error {
	return prepareStorageDirectories(deploymentDir, p.Storage, false)
}

// ValidateStorageDirectories checks managed bind sources before reusing a deployment definition.
func (p Plan) ValidateStorageDirectories(deploymentDir string) error {
	if err := p.ValidateDataDirectories(deploymentDir); err != nil {
		return err
	}
	return prepareReleaseConfigs(deploymentDir, p.Compose.Configs, false)
}

func prepareStorageDirectories(deploymentDir string, storage []Storage, create bool) error {
	if len(storage) == 0 {
		return nil
	}
	root, err := os.OpenRoot(deploymentDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := ensureDirectory(root, "data", 0o700, create); err != nil {
		return err
	}
	data, err := root.OpenRoot("data")
	if err != nil {
		return err
	}
	defer data.Close()
	for _, s := range storage {
		if err := ensureDirectory(data, s.ID, 0o755, create); err != nil {
			return err
		}
	}
	return nil
}

func ensureDirectory(root *os.Root, name string, mode os.FileMode, create bool) error {
	if create {
		if err := root.Mkdir(name, mode); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("deployment storage %s must be a real directory", name)
	}
	return nil
}
