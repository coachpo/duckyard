package apppackage

import (
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const APIVersion = "homelab.dev/v1"

var (
	idPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	semverPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
	keyPattern    = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	memoryPattern = regexp.MustCompile(`^([1-9][0-9]*)(B|Ki|Mi|Gi|Ti)?$`)
	iconPattern   = regexp.MustCompile(`^[a-zA-Z0-9_-]+\.(svg|png|jpg|webp)$`)
)

type Manifest struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       Spec     `json:"spec"`
}

type Metadata struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
	Icon        string `json:"icon,omitempty"`
}

type Spec struct {
	Runtime     Runtime       `json:"runtime"`
	Config      []ConfigField `json:"config,omitempty"`
	Ingress     *Ingress      `json:"ingress,omitempty"`
	Health      *Health       `json:"health,omitempty"`
	Storage     []Storage     `json:"storage,omitempty"`
	Resources   *Resources    `json:"resources,omitempty"`
	Permissions *Permissions  `json:"permissions,omitempty"`
}

type Runtime struct {
	Type string `json:"type"`
	File string `json:"file"`
}

type ConfigField struct {
	Key       string   `json:"key"`
	Label     string   `json:"label"`
	Type      string   `json:"type"`
	Default   any      `json:"default,omitempty"`
	Required  bool     `json:"required,omitempty"`
	Immutable bool     `json:"immutable,omitempty"`
	Options   []string `json:"options,omitempty"`
}

func (f ConfigField) Sensitive() bool {
	return f.Type == "password" || f.Type == "secret"
}

type Ingress struct {
	Enabled           bool   `json:"enabled"`
	Service           string `json:"service"`
	Port              int    `json:"port"`
	Protocol          string `json:"protocol"`
	HostnameConfigKey string `json:"hostnameConfigKey,omitempty"`
}

type Health struct {
	Type            string `json:"type"`
	Service         string `json:"service,omitempty"`
	Port            int    `json:"port,omitempty"`
	Path            string `json:"path"`
	IntervalSeconds int    `json:"intervalSeconds,omitempty"`
	TimeoutSeconds  int    `json:"timeoutSeconds,omitempty"`
}

type Storage struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	MountPath string `json:"mountPath"`
	Backup    bool   `json:"backup,omitempty"`
}

type Resources struct {
	MemoryLimit string  `json:"memoryLimit,omitempty"`
	CPULimit    float64 `json:"cpuLimit,omitempty"`
}

type Permissions struct {
	HostNetwork bool     `json:"hostNetwork"`
	Privileged  bool     `json:"privileged"`
	HostPaths   []string `json:"hostPaths,omitempty"`
}

func validSemver(value string) bool {
	if !semverPattern.MatchString(value) {
		return false
	}
	core, _, _ := strings.Cut(value, "+")
	_, preRelease, _ := strings.Cut(core, "-")
	for _, id := range strings.Split(preRelease, ".") {
		if len(id) > 1 && id[0] == '0' && strings.Trim(id, "0123456789") == "" {
			return false
		}
	}
	return true
}

func validKey(key string) bool {
	return keyPattern.MatchString(key) && !strings.HasPrefix(key, "HOMELAB_")
}

func cleanAbsolute(value string) bool {
	return path.IsAbs(value) && path.Clean(value) == value &&
		!strings.ContainsAny(value, "\\:\r\n\x00") && utf8.ValidString(value)
}

func validProbePath(value string) bool {
	return strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//") &&
		!strings.ContainsAny(value, "\\?#\r\n\x00")
}

const maxPort = 65535

func validPort(port int) bool {
	return port >= 1 && port <= maxPort
}

func parseMemory(value string) (int64, error) {
	if value == "" {
		return 0, nil
	}
	parts := memoryPattern.FindStringSubmatch(value)
	if parts == nil {
		return 0, fmt.Errorf("memoryLimit must be positive bytes or an IEC size, such as 128Mi")
	}
	size, err := strconv.ParseInt(parts[1], 10, 64)
	scale := map[string]uint{"": 0, "B": 0, "Ki": 10, "Mi": 20, "Gi": 30, "Ti": 40}[parts[2]]
	if err != nil || size > math.MaxInt64>>scale {
		return 0, fmt.Errorf("memoryLimit exceeds the supported range")
	}
	size <<= scale
	if !validMemoryLimit(size) {
		return 0, fmt.Errorf("memoryLimit must be at least 6 MiB")
	}
	return size, nil
}

func validMemoryLimit(size int64) bool {
	return size == 0 || size >= 6<<20
}

func validCPULimit(limit float64) bool {
	const (
		periodMicros   = 100_000 // Docker's default CFS period.
		minQuotaMicros = 1_000   // The smallest quota accepted by Linux.
		minCPUs        = float64(minQuotaMicros) / periodMicros
		maxNanoCPUs    = math.MaxInt64 / periodMicros
	)
	// Docker multiplies NanoCPUs by the period before calculating the quota.
	return limit == 0 || (limit >= minCPUs && limit*1e9 < float64(maxNanoCPUs+1))
}

func (m Manifest) validate() error {
	if m.APIVersion != APIVersion || m.Kind != "App" {
		return fmt.Errorf("apiVersion must be %s and kind must be App", APIVersion)
	}
	if !idPattern.MatchString(m.Metadata.ID) || strings.TrimSpace(m.Metadata.Name) == "" || !validSemver(m.Metadata.Version) {
		return fmt.Errorf("metadata requires a valid id, name and SemVer version")
	}
	if m.Metadata.Icon != "" && !iconPattern.MatchString(m.Metadata.Icon) {
		return fmt.Errorf("metadata.icon must be a relative image filename")
	}
	if m.Spec.Runtime.Type != "docker-compose" || m.Spec.Runtime.File != "compose.yaml" {
		return fmt.Errorf("runtime must use docker-compose and compose.yaml")
	}
	if p := m.Spec.Permissions; p != nil && (p.Privileged || p.HostNetwork || len(p.HostPaths) != 0) {
		return fmt.Errorf("privileged runtime permissions are disabled")
	}
	if r := m.Spec.Resources; r != nil {
		if _, err := parseMemory(r.MemoryLimit); err != nil {
			return err
		}
		if !validCPULimit(r.CPULimit) {
			return fmt.Errorf("cpuLimit is outside the supported Linux CPU quota range")
		}
	}
	fields := make(map[string]ConfigField, len(m.Spec.Config))
	for _, f := range m.Spec.Config {
		if !validKey(f.Key) || strings.TrimSpace(f.Label) == "" {
			return fmt.Errorf("config field requires a valid key and label")
		}
		if _, exists := fields[f.Key]; exists {
			return fmt.Errorf("duplicate config key %s", f.Key)
		}
		if err := f.validate(); err != nil {
			return err
		}
		fields[f.Key] = f
	}
	if err := validateStorage(m.Spec.Storage); err != nil {
		return err
	}
	if i := m.Spec.Ingress; i != nil {
		if !idPattern.MatchString(i.Service) || !validPort(i.Port) || (i.Protocol != "http" && i.Protocol != "https") {
			return fmt.Errorf("ingress requires a service, port and HTTP protocol")
		}
		if i.HostnameConfigKey != "" {
			f, declared := fields[i.HostnameConfigKey]
			if !declared || (f.Type != "string" && f.Type != "enum") {
				return fmt.Errorf("ingress.hostnameConfigKey must reference a string or enum field")
			}
		}
	}
	if h := m.Spec.Health; h != nil {
		if h.Type != "http" || !validProbePath(h.Path) || (h.Port != 0 && !validPort(h.Port)) ||
			(h.Service != "" && !idPattern.MatchString(h.Service)) {
			return fmt.Errorf("health requires an HTTP path and a valid optional service and port")
		}
		interval, timeout := h.timings()
		if !validProbeTimings(interval, timeout) {
			return fmt.Errorf("health interval must be 1–3600 seconds with a positive timeout no longer than the interval")
		}
	}
	return nil
}

func validateStorage(storages []Storage) error {
	ids := make(map[string]bool, len(storages))
	for _, s := range storages {
		if !idPattern.MatchString(s.ID) || s.Type != "directory" || !validMountTarget(s.MountPath) {
			return fmt.Errorf("storage requires a valid id, directory type and absolute container mountPath")
		}
		if ids[s.ID] {
			return fmt.Errorf("duplicate storage id %s", s.ID)
		}
		ids[s.ID] = true
	}
	return nil
}

func validMountTarget(target string) bool {
	if !cleanAbsolute(target) || target == "/" || strings.Contains(target, "$") {
		return false
	}
	for _, reserved := range []string{"/dev", "/proc", "/sys"} {
		if target == reserved || strings.HasPrefix(target, reserved+"/") {
			return false
		}
	}
	return true
}

func (h Health) timings() (int, int) {
	interval, timeout := h.IntervalSeconds, h.TimeoutSeconds
	if interval == 0 {
		interval = 30
	}
	if timeout == 0 {
		timeout = min(interval, 5)
	}
	return interval, timeout
}

func validProbeTimings(interval, timeout int) bool {
	return interval >= 1 && interval <= 3600 && timeout >= 1 && timeout <= interval
}

func (f ConfigField) validate() error {
	switch f.Type {
	case "string", "integer", "boolean", "enum", "password", "secret", "path":
	default:
		return fmt.Errorf("config %s has an unsupported type", f.Key)
	}
	if f.Type == "enum" {
		if len(f.Options) == 0 {
			return fmt.Errorf("config %s requires enum options", f.Key)
		}
		choices := make(map[string]bool, len(f.Options))
		for _, option := range f.Options {
			if !validText(option) || choices[option] {
				return fmt.Errorf("config %s has invalid or duplicate enum options", f.Key)
			}
			choices[option] = true
		}
	} else if len(f.Options) != 0 {
		return fmt.Errorf("config %s only supports options for enum fields", f.Key)
	}
	if f.Default != nil {
		if f.Sensitive() {
			return fmt.Errorf("config %s cannot have a secret default", f.Key)
		}
		if _, err := f.normalize(f.Default); err != nil {
			return err
		}
	}
	return nil
}

func validText(value string) bool {
	return !strings.ContainsRune(value, 0) && utf8.ValidString(value)
}

func (f ConfigField) normalize(value any) (any, error) {
	var valid bool
	switch f.Type {
	case "integer":
		number, ok := integer(value)
		if ok {
			return number, nil
		}
	case "boolean":
		_, valid = value.(bool)
	case "path":
		text, ok := value.(string)
		valid = ok && cleanAbsolute(text)
	case "enum":
		text, ok := value.(string)
		if ok {
			for _, option := range f.Options {
				if text == option {
					valid = true
					break
				}
			}
		}
	default:
		text, ok := value.(string)
		valid = ok && validText(text) && (!f.Required || text != "")
	}
	if !valid {
		return nil, fmt.Errorf("config %s requires a valid %s value", f.Key, f.Type)
	}
	return value, nil
}

func integer(value any) (int64, bool) {
	switch number := value.(type) {
	case json.Number:
		return exactJSONInteger(number)
	case int:
		return int64(number), true
	case int64:
		return number, true
	case float64:
		if number > -1<<53 && number < 1<<53 && math.Trunc(number) == number {
			return int64(number), true
		}
	}
	return 0, false
}

func exactJSONInteger(number json.Number) (int64, bool) {
	if n, err := number.Int64(); err == nil {
		return n, true
	}
	raw := number.String()
	if raw == "" || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) || !json.Valid([]byte(raw)) {
		return 0, false
	}
	text, negative := strings.CutPrefix(raw, "-")
	exponent := 0
	if e := strings.IndexAny(text, "eE"); e >= 0 {
		var err error
		exponent, err = strconv.Atoi(text[e+1:])
		if err != nil || exponent < -len(text) || exponent > len(text)+19 {
			return 0, false
		}
		text = text[:e]
	}
	whole, fraction, _ := strings.Cut(text, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return 0, true
	}
	scale := exponent - len(fraction)
	if scale < 0 {
		cut := len(digits) + scale
		if cut <= 0 || strings.Trim(digits[cut:], "0") != "" {
			return 0, false
		}
		digits, scale = digits[:cut], 0
	}
	if len(digits)+scale > 19 {
		return 0, false
	}
	text = digits + strings.Repeat("0", scale)
	if negative {
		text = "-" + text
	}
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil
}
