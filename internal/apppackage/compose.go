package apppackage

import (
	_ "crypto/sha256" // Register SHA-256 for Docker image digest validation.
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	imageref "github.com/distribution/reference"
)

type composeTemplate struct {
	Services map[string]serviceTemplate `json:"services"`
	Networks map[string]Network         `json:"networks,omitempty"`
	Configs  map[string]ReleaseConfig   `json:"configs,omitempty"`
}

type serviceTemplate struct {
	Image       string            `json:"image"`
	Restart     string            `json:"restart,omitempty"`
	Init        bool              `json:"x-duckyard-init,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	Command     []string          `json:"command,omitzero"`
	Entrypoint  []string          `json:"entrypoint,omitzero"`
	Ports       []string          `json:"ports,omitempty"`
	Volumes     []string          `json:"volumes,omitempty"`
	Networks    []string          `json:"networks,omitempty"`
	DependsOn   Dependencies      `json:"depends_on,omitempty"`
	Healthcheck *Healthcheck      `json:"healthcheck,omitempty"`
	Configs     []ConfigMount     `json:"configs,omitempty"`
}

type Network struct {
	Internal bool `json:"internal,omitempty"`
}

type Healthcheck struct {
	Test        []string `json:"test,omitempty"`
	Interval    string   `json:"interval,omitempty"`
	Timeout     string   `json:"timeout,omitempty"`
	Retries     int      `json:"retries,omitempty"`
	StartPeriod string   `json:"start_period,omitempty"`
	Disable     bool     `json:"disable,omitempty"`
}

type ReleaseConfig struct {
	Content string `json:"content"`
}

type ConfigMount struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

type portTemplate struct {
	host, published, target, protocol string
}

var durationPattern = regexp.MustCompile(`^([0-9]+(ms|us|ns|h|m|s))+$`)

func validImage(value string) bool {
	if len(value) > 512 {
		return false
	}
	ref, err := imageref.ParseNormalizedNamed(value)
	if err != nil {
		return false
	}
	if pinned, ok := ref.(imageref.Digested); ok {
		return pinned.Digest().Algorithm() == "sha256"
	}
	tagged, ok := ref.(imageref.Tagged)
	return ok && validSemver(strings.TrimPrefix(tagged.Tag(), "v"))
}

func validHostBinding(host string) bool {
	return host == "127.0.0.1" || host == "0.0.0.0"
}

// ValidServiceName checks the package contract for Compose service identifiers.
func ValidServiceName(name string) bool {
	return idPattern.MatchString(name)
}

func (p *Package) validateTemplate(checkPortDefaults bool) error {
	services := p.compose.Services
	if len(services) == 0 {
		return fmt.Errorf("at least one service is required")
	}
	for name := range p.compose.Networks {
		if !idPattern.MatchString(name) {
			return fmt.Errorf("invalid network name %q", name)
		}
	}
	if err := validateReleaseConfigs(p.compose.Configs); err != nil {
		return err
	}
	storageUsed := make(map[string]bool)
	dependencies := make(map[string]dependencyNode, len(services))
	for name, service := range services {
		if !ValidServiceName(name) {
			return fmt.Errorf("invalid service name %q", name)
		}
		if err := p.validateService(service, storageUsed); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
		dependencies[name] = dependencyNode{service.Init, service.Healthcheck, service.DependsOn}
	}
	if err := validateDependencies(dependencies); err != nil {
		return err
	}
	if err := checkStorageUsed(p.Manifest.Spec.Storage, storageUsed); err != nil {
		return err
	}
	if ingress := p.Manifest.Spec.Ingress; ingress != nil {
		service, exists := services[ingress.Service]
		if !exists || service.Init {
			return fmt.Errorf("ingress.service must reference a long-running service")
		}
	}
	if err := p.validatePortLayout(checkPortDefaults); err != nil {
		return err
	}

	// Defaults must render successfully whenever the package can install
	// without other input. Secrets only reach environment values, so a
	// placeholder for a required one cannot change ports or the probe.
	input := make(map[string]any)
	for _, field := range p.Manifest.Spec.Config {
		if !field.Required || field.Default != nil {
			continue
		}
		if !checkPortDefaults || !field.Sensitive() {
			return nil
		}
		input[field.Key] = "placeholder"
	}
	if _, err := p.Prepare(input); err != nil {
		return fmt.Errorf("default configuration: %w", err)
	}
	return nil
}

func (p *Package) validateService(service serviceTemplate, storageUsed map[string]bool) error {
	if !validImage(service.Image) {
		return fmt.Errorf("image must use an explicit version or SHA-256 digest")
	}
	if !validRestart(service.Restart) {
		return fmt.Errorf("restart must be no or unless-stopped")
	}
	if err := validateInit(service.Init, service.Restart, len(service.Ports), service.Healthcheck); err != nil {
		return err
	}
	if err := validateNetworks(service.Networks, p.compose.Networks); err != nil {
		return err
	}
	for key, value := range service.Environment {
		if !envKeyPattern.MatchString(key) {
			return fmt.Errorf("environment has an invalid variable name")
		}
		if _, err := p.checkReference(value); err != nil {
			return err
		}
	}
	for _, args := range [][]string{service.Command, service.Entrypoint} {
		for _, arg := range args {
			field, err := p.checkReference(arg)
			if err != nil {
				return err
			}
			if field.Sensitive() {
				return fmt.Errorf("command and entrypoint arguments cannot reference secrets")
			}
		}
	}
	if err := validateHealthcheck(service.Healthcheck); err != nil {
		return err
	}
	mounted := make(map[string]bool)
	for _, volume := range service.Volumes {
		mount, err := p.parseMount(volume)
		if err != nil {
			return err
		}
		if mounted[mount.Target] {
			return fmt.Errorf("duplicate mount target %s", mount.Target)
		}
		mounted[mount.Target], storageUsed[mount.StorageID] = true, true
	}
	return validateConfigMounts(service.Configs, p.compose.Configs, mounted)
}

func validRestart(policy string) bool {
	return policy == "" || policy == "no" || policy == "unless-stopped"
}

func validateNetworks(names []string, networks map[string]Network) error {
	seen := make(map[string]bool)
	for _, name := range names {
		if seen[name] {
			return fmt.Errorf("duplicate network %s", name)
		}
		seen[name] = true
		if _, exists := networks[name]; !exists && name != "default" {
			return fmt.Errorf("unknown network %s", name)
		}
	}
	return nil
}

func checkStorageUsed(storages []Storage, used map[string]bool) error {
	for _, storage := range storages {
		if !used[storage.ID] {
			return fmt.Errorf("storage %s has no Compose mount", storage.ID)
		}
	}
	return nil
}

func validateHealthcheck(check *Healthcheck) error {
	if check == nil {
		return nil
	}
	if check.Disable {
		if check.Test != nil || check.Interval != "" || check.Timeout != "" || check.StartPeriod != "" || check.Retries != 0 {
			return fmt.Errorf("a disabled healthcheck cannot declare a test or timings")
		}
		return nil
	}
	if len(check.Test) < 2 || check.Test[0] != "CMD" || check.Test[1] == "" {
		return fmt.Errorf("healthcheck.test requires CMD followed by an executable")
	}
	for _, arg := range check.Test {
		if !validText(arg) || strings.Contains(arg, "$") {
			return fmt.Errorf("healthcheck arguments must be literal")
		}
	}
	for _, duration := range []string{check.Interval, check.Timeout, check.StartPeriod} {
		if duration == "" {
			continue
		}
		value, err := time.ParseDuration(duration)
		if err != nil || !durationPattern.MatchString(duration) {
			return fmt.Errorf("healthcheck durations must use Compose time units")
		}
		if value != 0 && value < time.Millisecond {
			return fmt.Errorf("nonzero healthcheck durations must be at least 1ms")
		}
	}
	if check.Retries < 0 {
		return fmt.Errorf("healthcheck retries must be positive")
	}
	return nil
}

func validateInit(init bool, restart string, ports int, health *Healthcheck) error {
	if init && (restart == "unless-stopped" || ports != 0 || (health != nil && !health.Disable)) {
		return fmt.Errorf("initialization tasks cannot restart automatically, publish ports, or run healthchecks")
	}
	return nil
}

func validateReleaseConfigs(configs map[string]ReleaseConfig) error {
	for name, config := range configs {
		if !idPattern.MatchString(name) || !validText(config.Content) {
			return fmt.Errorf("release config requires a valid name and literal text")
		}
	}
	return nil
}

func validateConfigMounts(configs []ConfigMount, declared map[string]ReleaseConfig, mounted map[string]bool) error {
	if len(configs) == 0 {
		return nil
	}
	for _, config := range configs {
		if _, exists := declared[config.Source]; !exists {
			return fmt.Errorf("unknown release config %q", config.Source)
		}
		if !validMountTarget(config.Target) {
			return fmt.Errorf("release config %s requires an absolute container file target", config.Source)
		}
		if mounted[config.Target] {
			return fmt.Errorf("duplicate mount target %s", config.Target)
		}
		mounted[config.Target] = true
	}
	targets := slices.Sorted(maps.Keys(mounted))
	for _, config := range configs {
		prefix := config.Target + "/"
		next, _ := slices.BinarySearch(targets, prefix)
		if next < len(targets) && strings.HasPrefix(targets[next], prefix) {
			return fmt.Errorf("mount target %s is below release config file %s", targets[next], config.Target)
		}
	}
	return nil
}

func reference(value string) string {
	name, prefix := strings.CutPrefix(value, "${")
	name, suffix := strings.CutSuffix(name, "}")
	if !prefix || !suffix || !keyPattern.MatchString(name) {
		return ""
	}
	return name
}

func (p *Package) checkReference(value string) (ConfigField, error) {
	if !validText(value) {
		return ConfigField{}, fmt.Errorf("invalid text value")
	}
	if !strings.Contains(value, "$") {
		return ConfigField{}, nil
	}
	field, declared := p.fields[reference(value)]
	if !declared {
		return ConfigField{}, fmt.Errorf("variable must be an exact reference to a declared config field")
	}
	return field, nil
}

func (p *Package) parsePort(raw string, checkDefaults bool) (portTemplate, error) {
	address, protocol, hasProtocol := strings.Cut(raw, "/")
	if !hasProtocol {
		protocol = "tcp"
	}
	parts := strings.Split(address, ":")
	if (len(parts) != 2 && len(parts) != 3) || (protocol != "tcp" && protocol != "udp") {
		return portTemplate{}, fmt.Errorf("port must be [hostIP:]published:target[/tcp|udp]")
	}
	host := "127.0.0.1"
	if len(parts) == 3 {
		host, parts = parts[0], parts[1:]
	}
	binding := portTemplate{host: host, published: parts[0], target: parts[1], protocol: protocol}
	field, err := p.checkReference(host)
	if err != nil {
		return portTemplate{}, err
	}
	if (field.Key == "" && !validHostBinding(host)) ||
		(field.Key != "" && field.Type != "enum" && field.Type != "string") {
		return portTemplate{}, fmt.Errorf("port host IP must be 127.0.0.1, 0.0.0.0 or a string config reference")
	}
	if checkDefaults && field.Default != nil && !validHostBinding(field.Default.(string)) {
		return portTemplate{}, fmt.Errorf("config %s default must be 127.0.0.1 or 0.0.0.0", field.Key)
	}
	if checkDefaults && slices.ContainsFunc(field.Options, func(option string) bool { return !validHostBinding(option) }) {
		return portTemplate{}, fmt.Errorf("config %s options must be 127.0.0.1 or 0.0.0.0", field.Key)
	}
	for _, port := range parts {
		field, err := p.checkReference(port)
		if err != nil {
			return portTemplate{}, err
		}
		if field.Key == "" {
			val, err := strconv.Atoi(port)
			if err == nil && validPort(val) {
				continue
			}
		}
		if field.Type != "integer" {
			return portTemplate{}, fmt.Errorf("port must be in 1–65535 or reference an integer config field")
		}
		if checkDefaults && field.Default != nil {
			if value, _ := integer(field.Default); value < 1 || value > maxPort {
				return portTemplate{}, fmt.Errorf("config %s default must be a port in 1–65535", field.Key)
			}
		}
	}
	return binding, nil
}

func (p *Package) parseMount(raw string) (Mount, error) {
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return Mount{}, fmt.Errorf("storage mount requires a declared source, target and optional mode")
	}
	readOnly := len(parts) == 3 && parts[2] == "ro"
	if len(parts) == 3 && !readOnly && parts[2] != "rw" {
		return Mount{}, fmt.Errorf("storage mount mode must be ro or rw")
	}
	for _, storage := range p.Manifest.Spec.Storage {
		key := "HOMELAB_STORAGE_" + strings.ToUpper(strings.ReplaceAll(storage.ID, "-", "_"))
		legacyDataKey := storage.ID == "data" && reference(parts[0]) == "HOMELAB_DATA_DIR"
		if (reference(parts[0]) == key || legacyDataKey) && parts[1] == storage.MountPath {
			return Mount{StorageID: storage.ID, Target: storage.MountPath, ReadOnly: readOnly}, nil
		}
	}
	return Mount{}, fmt.Errorf("mount source and target must match a declared storage item")
}

func expand(value string, values map[string]any) string {
	if key := reference(value); key != "" {
		switch v := values[key].(type) {
		case nil:
			return ""
		case string:
			return v
		default:
			return fmt.Sprint(v)
		}
	}
	return value
}

func (p *Package) validatePortLayout(checkDefaults bool) error {
	var probeService string
	var probePort int
	hasProbe := p.Manifest.Spec.Health != nil
	if hasProbe {
		probeService, probePort = p.probeSelector()
	}
	type bindingKey struct {
		published, protocol string
	}
	published := make(map[bindingKey]bool)
	variableTargets := make(map[string]int)
	definiteProbes := 0
	for name, service := range p.compose.Services {
		for _, raw := range service.Ports {
			binding, err := p.parsePort(raw, checkDefaults)
			if err != nil {
				return fmt.Errorf("service %s: %w", name, err)
			}
			// Both supported listen addresses overlap. An identical expression
			// therefore collides for every valid configuration.
			port := binding.published
			if number, err := strconv.Atoi(port); err == nil {
				port = strconv.Itoa(number)
			}
			key := bindingKey{published: port, protocol: binding.protocol}
			if published[key] {
				return fmt.Errorf("deployment publishes port %s/%s more than once", port, binding.protocol)
			}
			published[key] = true

			if !hasProbe || binding.protocol != "tcp" || (probeService != "" && probeService != name) {
				continue
			}
			target, err := strconv.Atoi(binding.target)
			if probePort == 0 || (err == nil && target == probePort) {
				definiteProbes++
			} else if err != nil {
				variableTargets[binding.target]++
			}
		}
	}
	if !hasProbe || definiteProbes == 1 {
		return nil
	}
	if definiteProbes == 0 && len(variableTargets) == 0 {
		return fmt.Errorf("health requires a matching published TCP port")
	}
	if definiteProbes == 0 {
		// Matching a target variable also fixes every host port using it.
		// Existing snapshots remain readable; Prepare checks actual values.
		target := strconv.Itoa(probePort)
		conflicts := func(variable, protocol string) bool {
			return published[bindingKey{variable, protocol}] && published[bindingKey{target, protocol}]
		}
		blocked := false
		for variable, count := range variableTargets {
			if count != 1 {
				// Bindings sharing a target variable can only match together.
				continue
			}
			if checkDefaults && (conflicts(variable, "tcp") || conflicts(variable, "udp")) {
				blocked = true
				continue
			}
			return nil
		}
		if blocked {
			return fmt.Errorf("health requires a published TCP port targeting %d, but selecting it would publish host port %d twice for the same protocol", probePort, probePort)
		}
	}
	return fmt.Errorf("health requires a single published TCP port matching the selected service and target")
}

func (p *Package) probeSelector() (string, int) {
	health := p.Manifest.Spec.Health
	service, port := health.Service, health.Port
	if ingress := p.Manifest.Spec.Ingress; ingress != nil {
		if service == "" {
			service = ingress.Service
		}
		if port == 0 && service == ingress.Service {
			port = ingress.Port
		}
	}
	return service, port
}

func serviceNames[T any](services map[string]T) []string {
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
