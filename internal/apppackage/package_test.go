package apppackage

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const baseApp = `apiVersion: homelab.dev/v1
kind: App
metadata:
  id: records
  name: Records
  version: 1.0.0
spec:
  runtime:
    type: docker-compose
    file: compose.yaml
  config:
    - key: API_TOKEN
      label: API token
      required: true
      type: secret
    - key: HOST_PORT
      label: Published port
      type: integer
      default: 8081
  health:
    type: http
    path: /health
  storage:
    - id: records
      type: directory
      mountPath: /records
      backup: true
`

const baseCompose = `services:
  web:
    image: api.example/records:1.0.0
    environment:
      API_TOKEN: '${API_TOKEN}'
    ports: ['${HOST_PORT}:80']
    volumes: ['${HOMELAB_STORAGE_RECORDS}:/records']
`

func TestWhoamiCatalogPackage(t *testing.T) {
	catalog, err := Load("../../catalog")
	if err != nil {
		t.Fatal(err)
	}
	var p *Package
	for _, app := range catalog {
		if app.Manifest.Metadata.ID == "whoami" {
			p = app
			break
		}
	}
	if p == nil {
		t.Fatal("no whoami in catalog")
	}
	plan, err := p.Prepare(map[string]any{
		"BIND_ADDRESS": "0.0.0.0",
		"HOST_PORT":    json.Number("9081"),
		"APP_PORT":     json.Number("9080"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Health == nil || plan.Health.Port != 9081 || plan.Health.Host != "127.0.0.1" {
		t.Fatalf("health should follow the selected port, got %+v", plan.Health)
	}
	service := plan.Compose.Services["web"]
	if service.Ports[0].Host != "0.0.0.0" || service.Ports[0].Target != 9080 || !strings.Contains(service.Image, "@sha256:") {
		t.Fatal("expected an externally published port with a configurable target and a digest-pinned image")
	}
	if _, err := p.Prepare(map[string]any{"HOST_PORT": 70000}); err == nil {
		t.Fatal("a port outside the TCP range was accepted")
	}
}

func TestSecretsAndStorageAreOnlyMaterializedOnDeployment(t *testing.T) {
	p, err := Parse([]byte(baseApp), []byte(baseCompose))
	if err != nil {
		t.Fatal(err)
	}
	app, compose := p.Source()
	p, err = ParseSnapshot(app, compose)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "test-${HOST_PORT}-$$"
	plan, err := p.Prepare(map[string]any{"API_TOKEN": secret})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(secret)) || plan.SecretRefs["API_TOKEN"] == "" {
		t.Fatal("plan must carry a reference for the secret")
	}

	dir := t.TempDir()
	if _, err := Materialize(plan, nil, dir, true); err == nil {
		t.Fatal("accepted an unresolved secret")
	}
	rendered, err := Materialize(plan, map[string]string{"API_TOKEN": secret}, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	var doc composeDocument
	if err := json.Unmarshal(rendered, &doc); err != nil {
		t.Fatal(err)
	}
	service := doc.Services["web"]
	if got := service.Environment["API_TOKEN"]; got != "test-$${HOST_PORT}-$$$$" {
		t.Fatal("Compose must receive the secret as an escaped literal")
	}
	mount := service.Volumes[0]
	expected := filepath.Join(dir, "data", "records")
	if mount.Type != "bind" || mount.Source != expected || mount.Target != "/records" || mount.Bind.CreateHostPath {
		t.Fatalf("incorrect regulated bind mount: %+v", mount)
	}
	if info, err := os.Stat(expected); err != nil || !info.IsDir() {
		t.Fatalf("storage directory not created: %v", err)
	}
}

func TestComposeRejectsUncontrolledDefinitions(t *testing.T) {
	tests := map[string]string{
		"privileged":     "    privileged: true\n",
		"host network":   "    network_mode: host\n",
		"Docker devices": "    devices: [/dev/kvm]\n",
		"environment":    "    env_file: /etc/shadow\n",
		"build":          "    build: .\n",
		"extends":        "    extends: {file: outside.yaml, service: hidden}\n",
		"case variant":   "    Image: api.example/records:1.0.0\n",
	}
	for name, field := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(baseApp), []byte(baseCompose+field)); err == nil {
				t.Fatal("accepted an unsupported Compose field")
			}
		})
	}
	replacements := map[string][2]string{
		"socket mount":      {"${HOMELAB_STORAGE_RECORDS}:/records", "/var/run/docker.sock:/records"},
		"wrong mount point": {"${HOMELAB_STORAGE_RECORDS}:/records", "${HOMELAB_STORAGE_RECORDS}:/data"},
		"undeclared config": {"${API_TOKEN}", "${HOME}"},
		"shell expression":  {"${API_TOKEN}", "${API_TOKEN:-fallback}"},
		"floating image":    {":1.0.0", ":latest"},
		"missing TCP port":  {":80']", ":80/udp']"},
		"custom YAML tag":   {"services:", "services: !include"},
		"YAML alias":        {"'${API_TOKEN}'", "&value '${API_TOKEN}'"},
		"YAML duplicate":    {"'${API_TOKEN}'", "'${API_TOKEN}'\n      API_TOKEN: repeated"},
	}
	for name, pair := range replacements {
		t.Run(name, func(t *testing.T) {
			source := strings.Replace(baseCompose, pair[0], pair[1], 1)
			if _, err := Parse([]byte(baseApp), []byte(source)); err == nil {
				t.Fatal("accepted an unsupported template")
			}
		})
	}
}

func TestMaterializeRejectsStorageSymlink(t *testing.T) {
	p, err := Parse([]byte(baseApp), []byte(baseCompose))
	if err != nil {
		t.Fatal(err)
	}
	secrets := map[string]string{"API_TOKEN": "arbitrary"}
	plan, err := p.Prepare(map[string]any{"API_TOKEN": secrets["API_TOKEN"]})
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for _, relPath := range []string{"data", "data/records"} {
		t.Run(relPath, func(t *testing.T) {
			dir := t.TempDir()
			link := filepath.Join(dir, relPath)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if _, err := Materialize(plan, secrets, dir, true); err == nil {
				t.Fatal("accepted symlink in bind path")
			}
		})
	}
}

func TestIntegerConfigurationPreservesExactValues(t *testing.T) {
	p, err := Parse([]byte(strings.Replace(baseApp, "default: 8081", "default: 8081\n    - key: EXACT\n      label: Exact integer\n      type: integer", 1)), []byte(baseCompose))
	if err != nil {
		t.Fatal(err)
	}
	for _, number := range []json.Number{"9223372036854775807", "92233720368547758070e-1"} {
		cfg, err := p.Normalize(map[string]any{"API_TOKEN": "test", "EXACT": number})
		if err != nil || cfg["EXACT"] != int64(9223372036854775807) {
			t.Fatalf("integer %s lost precision: %v", number, err)
		}
	}
	for _, number := range []json.Number{"1.0000000000000000001", "9223372036854775808", "1e1000000000"} {
		if _, err := p.Normalize(map[string]any{"API_TOKEN": "test", "EXACT": number}); err == nil {
			t.Fatalf("accepted out-of-range or fractional integer %s", number)
		}
	}
}

func TestStaticPortLayoutWithRequiredConfiguration(t *testing.T) {
	for _, test := range []struct {
		name, ports, want string
	}{
		{"literal duplicate", "'8081:80', '0.0.0.0:08081:81'", "publishes port"},
		{"variable duplicate", "'${HOST_PORT}:80', '0.0.0.0:${HOST_PORT}:81'", "publishes port"},
		{"ambiguous probe", "'8081:80', '8082:81'", "single published TCP port"},
	} {
		t.Run(test.name, func(t *testing.T) {
			compose := strings.Replace(baseCompose, "'${HOST_PORT}:80'", test.ports, 1)
			if _, err := Parse([]byte(baseApp), []byte(compose)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("package validation did not detect the static port problem: %v", err)
			}
		})
	}
}

func TestPackageValidatesPortDefaultsWithRequiredConfiguration(t *testing.T) {
	app := strings.Replace(baseApp, "  health:", `    - key: TARGET_PORT
      label: Container port
      type: integer
      default: 80
    - key: BIND_ADDRESS
      label: Bind address
      type: string
      default: 127.0.0.1
  health:`, 1)
	compose := strings.Replace(baseCompose, "${HOST_PORT}:80", "${BIND_ADDRESS}:${HOST_PORT}:${TARGET_PORT}", 1)
	if _, err := Parse([]byte(app), []byte(compose)); err != nil {
		t.Fatalf("valid defaults: %v", err)
	}
	for _, test := range []struct {
		name, old, replacement, field string
	}{
		{"published port", "default: 8081", "default: 70000", "HOST_PORT"},
		{"target port", "default: 80\n", "default: 0\n", "TARGET_PORT"},
		{"bind address", "default: 127.0.0.1", "default: localhost", "BIND_ADDRESS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := strings.Replace(app, test.old, test.replacement, 1)
			if _, err := Parse([]byte(invalid), []byte(compose)); err == nil || !strings.Contains(err.Error(), test.field) {
				t.Fatalf("invalid default for %s was not reported: %v", test.field, err)
			}
		})
	}
}

func TestEmptyPackageDocumentsRequireAnObject(t *testing.T) {
	for _, empty := range []string{"", "\n", "# to do\n"} {
		if _, err := Parse([]byte(empty), []byte(baseCompose)); err == nil || err.Error() != "app.yaml: a YAML object is required" {
			t.Errorf("app.yaml %q: %v", empty, err)
		}
		if _, err := Parse([]byte(baseApp), []byte(empty)); err == nil || err.Error() != "compose.yaml: a YAML object is required" {
			t.Errorf("compose.yaml %q: %v", empty, err)
		}
	}
}

func TestPackageRendersDefaultsDespiteRequiredSecret(t *testing.T) {
	// baseApp requires a secret, so no installation can omit configuration.
	app := strings.Replace(baseApp, "    path: /health\n", "    path: /health\n    port: 80\n", 1)
	app = strings.Replace(app, "  health:", `    - key: ADMIN_PORT
      label: Admin port
      type: integer
      default: 8082
    - key: FIRST_TARGET
      label: First target
      type: integer
      default: 80
    - key: SECOND_TARGET
      label: Second target
      type: integer
      default: 80
  health:`, 1)
	for _, test := range []struct {
		name, ports, defaults, want string
	}{
		{"valid defaults", "'${HOST_PORT}:80', '${ADMIN_PORT}:81'", "", ""},
		{"colliding port defaults", "'${HOST_PORT}:80', '${ADMIN_PORT}:81'", "8081", "publishes port 8081/tcp more than once"},
		{"ambiguous probe defaults", "'${HOST_PORT}:${FIRST_TARGET}', '${ADMIN_PORT}:${SECOND_TARGET}'", "", "single published TCP port"},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := app
			if test.defaults != "" {
				app = strings.Replace(app, "default: 8082", "default: "+test.defaults, 1)
			}
			compose := strings.Replace(baseCompose, "'${HOST_PORT}:80'", test.ports, 1)
			_, err := Parse([]byte(app), []byte(compose))
			if test.want == "" {
				if err != nil {
					t.Fatalf("valid defaults were rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "default configuration") || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("default configuration problem was not reported: %v", err)
			}
		})
	}
}

func TestPackageRejectsHostOptionsThatCannotBind(t *testing.T) {
	app := strings.Replace(baseApp, "  health:", `    - key: BIND_ADDRESS
      label: Bind address
      type: enum
      options: [127.0.0.1, 0.0.0.0]
      default: 127.0.0.1
  health:`, 1)
	compose := strings.Replace(baseCompose, "${HOST_PORT}:80", "${BIND_ADDRESS}:${HOST_PORT}:80", 1)
	if _, err := Parse([]byte(app), []byte(compose)); err != nil {
		t.Fatalf("valid host options: %v", err)
	}
	invalid := strings.Replace(app, "options: [127.0.0.1, 0.0.0.0]", "options: [127.0.0.1, 0.0.0.0, '::']", 1)
	if _, err := Parse([]byte(invalid), []byte(compose)); err == nil || !strings.Contains(err.Error(), "BIND_ADDRESS options") {
		t.Fatalf("an option that can never bind was accepted: %v", err)
	}
}

func TestSnapshotStillAcceptsExplicitOverrideOfStoredPortDefault(t *testing.T) {
	p, err := Parse([]byte(baseApp), []byte(baseCompose))
	if err != nil {
		t.Fatal(err)
	}
	app, compose := p.Source()
	app = bytes.Replace(app, []byte(`"default":8081`), []byte(`"default":70000`), 1)
	p, err = ParseSnapshot(app, compose)
	if err != nil {
		t.Fatalf("existing snapshot could not be reopened: %v", err)
	}
	plan, err := p.Prepare(map[string]any{"API_TOKEN": "test", "HOST_PORT": 8082})
	if err != nil {
		t.Fatal(err)
	}
	if port := plan.Compose.Services["web"].Ports[0].Published; port != 8082 {
		t.Errorf("published port = %d, want explicit override 8082", port)
	}
}

func TestVariablePortCollisionIsCheckedWhenPreparing(t *testing.T) {
	app := strings.Replace(baseApp, "  health:", `    - key: OTHER_PORT
      label: Secondary port
      type: integer
      required: true
  health:
    port: 80`, 1)
	compose := strings.Replace(baseCompose, "'${HOST_PORT}:80'", "'${HOST_PORT}:80', '${OTHER_PORT}:81'", 1)
	p, err := Parse([]byte(app), []byte(compose))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(map[string]any{"API_TOKEN": "test", "OTHER_PORT": 8081}); err == nil {
		t.Fatal("prepared a configuration with colliding published ports")
	}
	if _, err := p.Prepare(map[string]any{"API_TOKEN": "test", "OTHER_PORT": 8082}); err != nil {
		t.Fatal(err)
	}
}

func TestProbeTargetVariablesMustAllowOneMatchingPort(t *testing.T) {
	app := strings.Replace(baseApp, "  health:", `    - key: TARGET_PORT
      label: Target port
      type: integer
      required: true
  health:
    service: web
    port: 80`, 1)
	for _, test := range []struct {
		name, additionalPort string
		configuredTarget     int
	}{
		{name: "shared target"},
		{name: "independent literal", additionalPort: ", '9083:80'", configuredTarget: 9083},
		{name: "independent variable", additionalPort: ", '9084:${HOST_PORT}'", configuredTarget: 9084},
	} {
		t.Run(test.name, func(t *testing.T) {
			ports := "'9081:${TARGET_PORT}', '9082:${TARGET_PORT}'" + test.additionalPort
			compose := strings.Replace(baseCompose, "'${HOST_PORT}:80'", ports, 1)
			p, err := Parse([]byte(app), []byte(compose))
			if test.configuredTarget == 0 {
				if err == nil || !strings.Contains(err.Error(), "single published TCP port") {
					t.Fatalf("package validation failed to detect a shared target: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			plan, err := p.Prepare(map[string]any{"API_TOKEN": "test", "TARGET_PORT": 81, "HOST_PORT": 80})
			if err != nil {
				t.Fatal(err)
			}
			if plan.Health == nil || plan.Health.Port != test.configuredTarget {
				t.Fatalf("probe did not select the independent binding: %+v", plan.Health)
			}
		})
	}
}

func TestProbeSelectionRequiresAUsablePublishedPort(t *testing.T) {
	app := strings.Replace(baseApp, "  health:", `    - key: WEB_PORT
      label: Web port
      type: integer
      required: true
  health:
    service: web
    port: 80`, 1)
	for _, tc := range []struct {
		name, ports string
		input, want int
	}{
		{"probe would collide", "'0080:81', '${WEB_PORT}:${WEB_PORT}'", 0, 0},
		{"another binding would collide", "'80:81/udp', '${WEB_PORT}:82/udp', '9090:${WEB_PORT}'", 0, 0},
		{"different protocols", "'80:81/udp', '${WEB_PORT}:${WEB_PORT}'", 80, 80},
		{"independent target", "'80:81', '${WEB_PORT}:${WEB_PORT}', '9090:${HOST_PORT}'", 8082, 9090},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compose := strings.Replace(baseCompose, "'${HOST_PORT}:80'", tc.ports, 1)
			p, err := Parse([]byte(app), []byte(compose))
			if tc.want == 0 {
				if err == nil || !strings.Contains(err.Error(), "published TCP port") || !strings.Contains(err.Error(), "host port 80") {
					t.Fatalf("missing forced port conflict diagnosis: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			plan, err := p.Prepare(map[string]any{"API_TOKEN": "test", "WEB_PORT": tc.input, "HOST_PORT": 80})
			if err != nil || plan.Health == nil || plan.Health.Port != tc.want {
				t.Fatalf("probe = %+v, %v; want port %d", plan.Health, err, tc.want)
			}
		})
	}
	t.Run("a stored catalog snapshot is still readable", func(t *testing.T) {
		compose := strings.Replace(baseCompose, "'${HOST_PORT}:80'", "'8080:81', '${WEB_PORT}:${WEB_PORT}'", 1)
		p, err := Parse([]byte(app), []byte(compose))
		if err != nil {
			t.Fatal(err)
		}
		manifest, snapshot := p.Source()
		snapshot = bytes.Replace(snapshot, []byte("8080:81"), []byte("0080:81"), 1)
		stored, err := ParseSnapshot(manifest, snapshot)
		if err != nil {
			t.Fatalf("could not read existing package: %v", err)
		}
		for _, port := range []int{80, 81} {
			if _, err := stored.Prepare(map[string]any{"API_TOKEN": "test", "WEB_PORT": port}); err == nil {
				t.Fatalf("stored snapshot allowed invalid deployment on %d", port)
			}
		}
	})
}

func TestEmptyCommandSurvivesPackageAndTaskRoundTrips(t *testing.T) {
	for _, test := range []struct {
		name    string
		command string
	}{
		{name: "explicit empty", command: "    command: []\n"},
		{name: "omitted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			compose := strings.Replace(baseCompose, "    environment:", test.command+"    environment:", 1)
			p, err := Parse([]byte(baseApp), []byte(compose))
			if err != nil {
				t.Fatal(err)
			}
			appSource, composeSource := p.Source()
			p, err = ParseSnapshot(appSource, composeSource)
			if err != nil {
				t.Fatal(err)
			}
			secrets := map[string]string{"API_TOKEN": "test"}
			plan, err := p.Prepare(map[string]any{"API_TOKEN": secrets["API_TOKEN"]})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			var received Plan
			if err := json.Unmarshal(raw, &received); err != nil {
				t.Fatal(err)
			}
			rendered, err := Materialize(received, secrets, t.TempDir(), true)
			if err != nil {
				t.Fatal(err)
			}
			var doc composeDocument
			if err := json.Unmarshal(rendered, &doc); err != nil {
				t.Fatal(err)
			}
			got := doc.Services["web"].Command
			if (got != nil) != (test.command != "") || len(got) != 0 {
				t.Fatalf("rendered command = %#v", got)
			}
		})
	}
}

func TestContainerPathConfigAcceptsRoot(t *testing.T) {
	app := strings.Replace(baseApp, "  health:", `    - key: ROOT_PATH
      label: Root path
      type: path
      default: /
  health:`, 1)
	compose := strings.Replace(baseCompose, "    ports:", "      ROOT_PATH: '${ROOT_PATH}'\n    ports:", 1)
	p, err := Parse([]byte(app), []byte(compose))
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []map[string]any{
		{"API_TOKEN": "test"},
		{"API_TOKEN": "test", "ROOT_PATH": "/"},
	} {
		plan, err := p.Prepare(input)
		if err != nil {
			t.Fatal(err)
		}
		if path := plan.Compose.Services["web"].Environment["ROOT_PATH"].Literal; path == nil || *path != "/" {
			t.Fatalf("root path was not rendered: %v", path)
		}
	}
	app = strings.Replace(app, "mountPath: /records", "mountPath: /", 1)
	compose = strings.Replace(compose, "${HOMELAB_STORAGE_RECORDS}:/records", "${HOMELAB_STORAGE_RECORDS}:/", 1)
	if _, err := Parse([]byte(app), []byte(compose)); err == nil {
		t.Fatal("accepted a storage mount of the container root")
	}
}

func TestYAMLOutputsPreserveStringValues(t *testing.T) {
	const sourceText = `"left\x7f\x80\x85  \x9f\ufffe\uffffright"`
	const text = "left\x7f\u0080\u0085  \u009f\ufffe\uffffright"
	app := strings.Replace(baseApp, "  health:", "    - key: NOTE\n      label: Note\n      type: string\n      default: "+sourceText+"\n  health:", 1)
	compose := strings.Replace(baseCompose, "    ports:", "      NOTE: '${NOTE}'\n      LITERAL: "+sourceText+"\n    ports:", 1)
	p, err := Parse([]byte(app), []byte(compose))
	if err != nil {
		t.Fatal(err)
	}
	t.Run("release snapshot", func(t *testing.T) {
		app, compose := p.Source()
		snapshot, err := ParseSnapshot(app, compose)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := snapshot.Prepare(map[string]any{"API_TOKEN": text})
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"NOTE", "LITERAL"} {
			value := plan.Compose.Services["web"].Environment[key].Literal
			if value == nil || *value != text {
				t.Errorf("%s did not survive the package round trip", key)
			}
		}
	})
	t.Run("materialized Compose", func(t *testing.T) {
		plan, err := p.Prepare(map[string]any{"API_TOKEN": text})
		if err != nil {
			t.Fatal(err)
		}
		definition, err := Materialize(plan, map[string]string{"API_TOKEN": text}, t.TempDir(), true)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Services map[string]struct{ Environment map[string]string }
		}
		if err := yaml.Unmarshal(definition, &doc); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"NOTE", "LITERAL", "API_TOKEN"} {
			if got := doc.Services["web"].Environment[key]; got != text {
				t.Errorf("%s = %q, want %q", key, got, text)
			}
		}
	})
}

func TestYAMLDefaultUsesExactIntegerValue(t *testing.T) {
	for _, test := range []struct {
		lexeme string
		want   int64
	}{
		{lexeme: "9_223_372_036_854_775_807.0", want: 9223372036854775807},
		{lexeme: "+08081.0", want: 8081},
		{lexeme: "8.081e+3", want: 8081},
		{lexeme: "1.0000000000000000001"},
		{lexeme: "!!float 9_007_199_254_740_993", want: 9007199254740993},
		{lexeme: "!!float 09007199254740993", want: 9007199254740993},
		{lexeme: "!!float 0x20_0000_0000_0001", want: 9007199254740993},
		{lexeme: "!!float 0b1001", want: 9},
		{lexeme: "!!float 010", want: 8},
		{lexeme: "!!float 0o10", want: 8},
		{lexeme: "!!float 1.0000000000000000001"},
	} {
		t.Run(test.lexeme, func(t *testing.T) {
			app := strings.Replace(baseApp, "  health:", "    - key: EXACT\n      label: Exact integer\n      type: integer\n      default: "+test.lexeme+"\n  health:", 1)
			p, err := Parse([]byte(app), []byte(baseCompose))
			if test.want == 0 {
				if err == nil {
					t.Fatal("fractional YAML value was accepted as an integer")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := p.Normalize(map[string]any{"API_TOKEN": "test"})
			if err != nil || cfg["EXACT"] != test.want {
				t.Fatalf("integer default = %v, err = %v", cfg["EXACT"], err)
			}
		})
	}
}

func TestResourceLimitRequiresFiniteNumber(t *testing.T) {
	app := baseApp + "  resources:\n    cpuLimit: .inf\n"
	if _, err := Parse([]byte(app), []byte(baseCompose)); err == nil || !strings.Contains(err.Error(), "must be finite") {
		t.Fatalf("invalid CPU limit error = %v", err)
	}
}

func TestDeploymentResourceLimits(t *testing.T) {
	secrets := map[string]string{"API_TOKEN": "test"}
	for _, test := range []struct {
		name, setting string
		memory        int64
		cpu           float64
		valid         bool
	}{
		{name: "memory below Linux minimum", setting: "memoryLimit: 6291455B", memory: 6291455},
		{name: "CPU rounds to zero", setting: "cpuLimit: 1e-10", cpu: 1e-10},
		{name: "one NanoCPU has no Linux quota", setting: "cpuLimit: 1e-9", cpu: 1e-9},
		{name: "CPU quota below Linux minimum", setting: "cpuLimit: 0.00999", cpu: 0.00999},
		{name: "CPU overflows NanoCPUs", setting: "cpuLimit: 1e10", cpu: 1e10},
		{name: "NanoCPUs overflow quota conversion", setting: "cpuLimit: 100000", cpu: 100000},
		{name: "memory at Linux minimum", setting: "memoryLimit: 6Mi", memory: 6291456, valid: true},
		{name: "CPU at minimum Linux quota", setting: "cpuLimit: 0.01", cpu: 0.01, valid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Run("manifest", func(t *testing.T) {
				app := baseApp + "  resources:\n    " + test.setting + "\n"
				if _, err := Parse([]byte(app), []byte(baseCompose)); (err == nil) != test.valid {
					t.Fatalf("package validation error = %v, expected valid = %t", err, test.valid)
				}
			})
			t.Run("materialization", func(t *testing.T) {
				p, err := Parse([]byte(baseApp), []byte(baseCompose))
				if err != nil {
					t.Fatal(err)
				}
				plan, err := p.Prepare(map[string]any{"API_TOKEN": secrets["API_TOKEN"]})
				if err != nil {
					t.Fatal(err)
				}
				service := plan.Compose.Services["web"]
				service.MemoryBytes, service.CPULimit = test.memory, test.cpu
				plan.Compose.Services["web"] = service
				if err := ValidateMaterialization(plan, secrets); (err == nil) != test.valid {
					t.Fatalf("materialization validation error = %v, expected valid = %t", err, test.valid)
				}
			})
		})
	}
}

func TestDeploymentSizeAfterConfigurationExpansion(t *testing.T) {
	app := strings.Replace(baseApp, "  health:", "    - key: NOTE\n      label: Note\n      type: string\n  health:", 1)
	compose := strings.Replace(baseCompose, "    ports:", `      SETTING_A: '${NOTE}'
      SETTING_B: '${NOTE}'
      SECRET_A: '${API_TOKEN}'
      SECRET_B: '${API_TOKEN}'
      SECRET_C: '${API_TOKEN}'
      SECRET_D: '${API_TOKEN}'
      SECRET_E: '${API_TOKEN}'
    ports:`, 1)
	p, err := Parse([]byte(app), []byte(compose))
	if err != nil {
		t.Fatal(err)
	}
	note := strings.Repeat("<", 768<<10)
	if _, err := p.Prepare(map[string]any{"API_TOKEN": "test", "NOTE": note}); !errors.Is(err, ErrDeploymentTooLarge) {
		t.Fatalf("expanded Plan size error = %v", err)
	}
	for _, test := range []struct {
		name, secret string
	}{
		{name: "Compose interpolation", secret: strings.Repeat("$", 768<<10)},
		{name: "YAML escapes", secret: strings.Repeat("\u0085", 384<<10)},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, err := p.Prepare(map[string]any{"API_TOKEN": test.secret})
			if err != nil {
				t.Fatal(err)
			}
			secrets := map[string]string{"API_TOKEN": test.secret}
			if err := ValidateMaterialization(plan, secrets); !errors.Is(err, ErrDeploymentTooLarge) {
				t.Fatalf("expanded Compose size error = %v", err)
			}
			dir := t.TempDir()
			if _, err := Materialize(plan, secrets, dir, true); !errors.Is(err, ErrDeploymentTooLarge) {
				t.Fatalf("materialized Compose size error = %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "data")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("size check must precede storage creation, got %v", err)
			}
		})
	}
}
