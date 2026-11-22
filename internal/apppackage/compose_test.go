package apppackage

import (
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
