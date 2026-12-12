package apppackage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackageRequiresValidPinnedDockerImage(t *testing.T) {
	sha256 := "sha256:" + strings.Repeat("a", 64)
	for _, test := range []struct {
		name, image string
		valid       bool
	}{
		{"repository separators", "registry.example/team__name/records--api:v1.0.0", true},
		{"short Docker Hub name", "alpine:3.22.0", true},
		{"digest", "registry.example/team/records@" + sha256, true},
		{"tag and digest", "registry.example/team/records:stable@" + sha256, true},
		{"repository too long", strings.Repeat("a", 256) + ":1.0.0", false},
		{"invalid registry", "bad..host/team/records:1.0.0", false},
		{"floating tag", "alpine:latest", false},
		{"unpinned", "alpine", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			compose := strings.Replace(baseCompose, "api.example/records:1.0.0", test.image, 1)
			_, err := Parse([]byte(baseApp), []byte(compose))
			if (err == nil) != test.valid {
				t.Fatalf("accepted = %v, want %v (error: %v)", err == nil, test.valid, err)
			}
		})
	}
}

func TestDockerHealthcheckDurationBounds(t *testing.T) {
	p, err := Parse([]byte(baseApp), []byte(baseCompose))
	if err != nil {
		t.Fatal(err)
	}
	secrets := map[string]string{"API_TOKEN": "test"}
	plan, err := p.Prepare(map[string]any{"API_TOKEN": secrets["API_TOKEN"]})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []struct {
		name string
		set  func(*Healthcheck, string)
	}{
		{"interval", func(check *Healthcheck, value string) { check.Interval = value }},
		{"timeout", func(check *Healthcheck, value string) { check.Timeout = value }},
		{"start_period", func(check *Healthcheck, value string) { check.StartPeriod = value }},
	} {
		for _, test := range []struct {
			duration string
			valid    bool
		}{
			{"999us", false},
			{"0s", true},
			{"1ms", true},
		} {
			t.Run(field.name+"/"+test.duration, func(t *testing.T) {
				compose := baseCompose + "    healthcheck:\n      test: [CMD, healthcheck]\n      " + field.name + ": " + test.duration + "\n"
				if _, err := Parse([]byte(baseApp), []byte(compose)); (err == nil) != test.valid {
					t.Errorf("package validation error = %v, expected valid = %t", err, test.valid)
				}
				check := &Healthcheck{Test: []string{"CMD", "healthcheck"}}
				field.set(check, test.duration)
				service := plan.Compose.Services["web"]
				service.Healthcheck = check
				plan.Compose.Services["web"] = service
				if err := ValidateMaterialization(plan, secrets); (err == nil) != test.valid {
					t.Errorf("materialization validation error = %v, expected valid = %t", err, test.valid)
				}
			})
		}
	}
}

const managedCompose = `services:
  web:
    image: api.example/records:1.0.0
    environment:
      TOKEN: '${API_TOKEN}'
    ports: ['${HOST_PORT}:80']
    volumes: ['${HOMELAB_STORAGE_RECORDS}:/records']
    depends_on:
      seed: {condition: service_completed_successfully}
      db: {condition: service_healthy}
  seed:
    image: alpine:3.22.0
    x-duckyard-init: true
    depends_on: [db]
    entrypoint: [sh, /etc/seed.sh]
    configs:
      - source: seed-script
        target: /etc/seed.sh
  db:
    image: postgres:16.1.0
    healthcheck:
      test: [CMD, pg_isready]
configs:
  seed-script:
    content: |
      printf '%s\n' "${EXAMPLE}"
`

func TestManagedStartupSnapshotAndMaterialization(t *testing.T) {
	p, err := Parse([]byte(baseApp), []byte(managedCompose))
	if err != nil {
		t.Fatal(err)
	}
	app, compose := p.Source()
	p, err = ParseSnapshot(app, compose)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := p.Prepare(map[string]any{"API_TOKEN": "dummy-test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Plan
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.HasStartupDependencies() || !decoded.RequiresManagedStartup() {
		t.Fatal("managed startup capability was lost across the task boundary")
	}

	dir := t.TempDir()
	definition, err := Materialize(decoded, map[string]string{"API_TOKEN": "dummy-test-secret"}, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(definition), "x-duckyard-init") {
		t.Fatal("Duckyard job marker leaked into generated Compose")
	}
	var doc composeDocument
	if err := json.Unmarshal(definition, &doc); err != nil {
		t.Fatal(err)
	}
	job := doc.Services["seed"]
	if !decoded.Compose.Services["seed"].Init || job.Restart != "no" || job.Healthcheck == nil || !job.Healthcheck.Disable {
		t.Fatalf("initialization task was not materialized with one-shot runtime semantics: %+v", job)
	}
	if len(job.Entrypoint) != 2 || job.Entrypoint[1] != "/etc/seed.sh" || len(job.Volumes) != 1 {
		t.Fatalf("initialization task lost its config grant: %+v", job)
	}
	config := job.Volumes[0]
	if config.Type != "bind" || config.Target != "/etc/seed.sh" || !config.ReadOnly ||
		config.Bind.CreateHostPath || filepath.Dir(config.Source) != filepath.Join(dir, "configs") {
		t.Fatalf("release config was not materialized as a managed read-only bind: %+v", config)
	}
	content, err := os.ReadFile(config.Source)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(content); got != "printf '%s\\n' \"${EXAMPLE}\"\n" {
		t.Fatalf("release config changed during materialization: %q", got)
	}
	if err := decoded.ValidateStorageDirectories(dir); err != nil {
		t.Fatal(err)
	}
	web := doc.Services["web"]
	if len(web.Volumes) != 1 || len(job.Environment) != 0 || web.Environment["TOKEN"] != "dummy-test-secret" {
		t.Fatal("release config or secret was delivered outside its service grant")
	}
	if web.DependsOn["seed"].Condition != ServiceCompletedSuccessfully || web.DependsOn["db"].Condition != ServiceHealthy ||
		job.DependsOn["db"].Condition != ServiceStarted {
		t.Fatal("dependency conditions did not survive package and deployment serialization")
	}
	if !strings.Contains(string(raw), `"dependsOn":["db"]`) {
		t.Fatal("start-only dependency did not retain the legacy plan wire shape")
	}
}

func TestCatalogRequirementsMatchRenderedTasks(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		required    bool
	}{
		{"empty command", "    command: []\n", false},
		{"empty entrypoint", "    entrypoint: []\n", true},
		{"disabled healthcheck", "    healthcheck: {disable: true}\n", true},
		{"startup order", "    depends_on: [db]\n  db: {image: example/db:1.0.0}\n", false},
		{"wait for readiness", "    depends_on: {db: {condition: service_healthy}}\n  db: {image: example/db:1.0.0}\n", true},
		{"initialization", "  seed: {image: example/seed:1.0.0, x-duckyard-init: true}\n", true},
		{"release config", "    configs: [{source: file, target: /config}]\nconfigs: {file: {content: sample}}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Parse([]byte(baseApp), []byte(baseCompose+tc.extra))
			if err != nil {
				t.Fatal(err)
			}
			_, compose := p.Source()
			stored, err := SnapshotRequiresManagedStartup(compose)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := p.Prepare(map[string]any{"API_TOKEN": "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			if p.RequiresManagedStartup() != tc.required || stored != tc.required || plan.RequiresManagedStartup() != tc.required {
				t.Fatalf("managed startup: builtin=%t snapshot=%t task=%t, want %t",
					p.RequiresManagedStartup(), stored, plan.RequiresManagedStartup(), tc.required)
			}
		})
	}
}

func TestManagedConfigCannotBeReplacedWithHostSymlink(t *testing.T) {
	p, err := Parse([]byte(baseApp), []byte(managedCompose))
	if err != nil {
		t.Fatal(err)
	}
	secrets := map[string]string{"API_TOKEN": "a-placeholder"}
	plan, err := p.Prepare(map[string]any{"API_TOKEN": secrets["API_TOKEN"]})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := Materialize(plan, secrets, dir, true); err != nil {
		t.Fatal(err)
	}
	config := plan.Compose.Configs["seed-script"]
	source := filepath.Join(dir, configDirectory, configDigest(config))
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/var/run/docker.sock", source); err != nil {
		t.Fatal(err)
	}
	if err := plan.ValidateStorageDirectories(dir); err == nil {
		t.Fatal("cached deployment accepted a symlink as a config mount source")
	}
	if _, err := Materialize(plan, secrets, dir, true); err == nil {
		t.Fatal("new materialization accepted a symlink as a config mount source")
	}
}

func TestReleaseConfigFileCannotContainAnotherMount(t *testing.T) {
	for _, test := range []struct {
		name, directory string
		files           []string
		valid           bool
	}{
		{"directory below config file", "/records/data", []string{"/records"}, false},
		{"config file below another config file", "/records", []string{"/etc/settings", "/etc/settings/child"}, false},
		{"config file below another config file in reverse order", "/records", []string{"/etc/settings/child", "/etc/settings"}, false},
		{"config file within managed directory", "/records", []string{"/records/settings"}, true},
		{"config files with similar names", "/records", []string{"/etc/settings", "/etc/settings-extra"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const volume = "    volumes: ['${HOMELAB_STORAGE_RECORDS}:/records']\n"
			mounts := strings.Replace(volume, ":/records", ":"+test.directory, 1) + "    configs:\n"
			for _, path := range test.files {
				mounts += "      - {source: seed-script, target: " + path + "}\n"
			}
			app := strings.Replace(baseApp, "mountPath: /records", "mountPath: "+test.directory, 1)
			compose := strings.Replace(managedCompose, volume, mounts, 1)
			if _, err := Parse([]byte(app), []byte(compose)); (err == nil) != test.valid {
				t.Errorf("package validation error = %v, expected valid = %t", err, test.valid)
			}

			p, err := Parse([]byte(baseApp), []byte(managedCompose))
			if err != nil {
				t.Fatal(err)
			}
			const token = "dummy-test-secret"
			plan, err := p.Prepare(map[string]any{"API_TOKEN": token})
			if err != nil {
				t.Fatal(err)
			}
			plan.Storage[0].MountPath = test.directory
			web := plan.Compose.Services["web"]
			web.Mounts[0].Target = test.directory
			for _, path := range test.files {
				web.Configs = append(web.Configs, ConfigMount{Source: "seed-script", Target: path})
			}
			plan.Compose.Services["web"] = web
			if err := ValidateMaterialization(plan, map[string]string{"API_TOKEN": token}); (err == nil) != test.valid {
				t.Errorf("materialization validation error = %v, expected valid = %t", err, test.valid)
			}
		})
	}
}

func TestManagedStartupRejectsUnsafeOrInvalidDefinitions(t *testing.T) {
	for _, test := range []struct {
		name, old, replacement string
	}{
		{"undeclared config", "source: seed-script", "source: missing"},
		{"host file source", "content: |\n      printf '%s\\n' \"${EXAMPLE}\"", "file: /etc/shadow"},
		{"config mount option", "target: /etc/seed.sh", "target: /etc/seed.sh\n        mode: 0666"},
		{"relative config target", "target: /etc/seed.sh", "target: etc/seed.sh"},
		{"control path", "target: /etc/seed.sh", "target: /proc/sys/kernel/hostname"},
		{"path traversal", "target: /etc/seed.sh", "target: /etc/../seed.sh"},
		{"job restart", "x-duckyard-init: true", "x-duckyard-init: true\n    restart: unless-stopped"},
		{"job published port", "x-duckyard-init: true", "x-duckyard-init: true\n    ports: ['8083:83']"},
		{"job healthcheck", "x-duckyard-init: true", "x-duckyard-init: true\n    healthcheck: {test: [CMD, 'true']}"},
		{"wait for daemon exit", "db: {condition: service_healthy}", "db: {condition: service_completed_successfully}"},
		{"wait for job start", "seed: {condition: service_completed_successfully}", "seed: {condition: service_started}"},
		{"wait for absent service", "db: {condition: service_healthy}", "absent: {condition: service_healthy}"},
		{"cycle", "depends_on: [db]", "depends_on: [web]"},
		{"disabled healthcheck dependency", "test: [CMD, pg_isready]", "disable: true"},
		{"secret in entrypoint", "entrypoint: [sh, /etc/seed.sh]", "entrypoint: [sh, '${API_TOKEN}']"},
	} {
		t.Run(test.name, func(t *testing.T) {
			compose := strings.Replace(managedCompose, test.old, test.replacement, 1)
			if compose == managedCompose {
				t.Fatal("test did not change its fixture")
			}
			if _, err := Parse([]byte(baseApp), []byte(compose)); err == nil {
				t.Fatal("accepted an invalid package")
			}
		})
	}
}
