package server

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

func TestConfigureReleaseFromExistingSnapshot(t *testing.T) {
	f := newFixture(t)
	host, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "snapshot-app", HostID: host, Config: map[string]any{"API_TOKEN": "test"}}
	f.request(f.client, true, "POST", "/instances", input, "", 202)
	task := extract[model.Task](t, f.request(agent, false, "GET", "/agent/operations/next", nil, "", 200))
	f.request(agent, false, "POST", "/agent/operations/"+task.OperationID+"/complete", model.TaskResult{
		Generation: task.Deployment.Generation, Success: true,
	}, "", 204)

	db := f.server.store.db
	prior, err := scanJSON[release](db.QueryRow("SELECT body FROM releases WHERE id=?", task.ReleaseID))
	if err != nil {
		t.Fatal(err)
	}
	var manifest apppackage.Manifest
	if err := decode(prior.AppYAML, &manifest); err != nil {
		t.Fatal(err)
	}
	encodeSnapshot := func() []byte {
		var out bytes.Buffer
		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(manifest); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	// Existing JSON snapshots could contain characters that require escapes in YAML.
	manifest.Metadata.Description = "old\u0085  snapshot\u0080"
	manifest.Metadata.Description += strings.Repeat("x", apppackage.MaxPackageFileBytes-len(encodeSnapshot()))
	prior.AppYAML = encodeSnapshot()
	if len(prior.AppYAML) != apppackage.MaxPackageFileBytes {
		t.Fatal("the old encoder did not produce a snapshot at the size limit")
	}
	if _, err := db.Exec("UPDATE releases SET body=? WHERE id=?", encode(prior), prior.ID); err != nil {
		t.Fatal(err)
	}

	f.request(f.client, true, "PATCH", "/instances/snapshot-app/config", map[string]any{
		"expectedRevision": 1, "config": map[string]any{"HOSTNAME": "new-name"},
	}, "", 202)
	updated := extract[model.Task](t, f.request(agent, false, "GET", "/agent/operations/next", nil, "", 200))
	next, err := scanJSON[release](db.QueryRow("SELECT body FROM releases WHERE id=?", updated.ReleaseID))
	if err != nil {
		t.Fatal(err)
	}
	var nextManifest apppackage.Manifest
	if err := decode(next.AppYAML, &nextManifest); err != nil {
		t.Fatal(err)
	}
	if nextManifest.Metadata.Description != manifest.Metadata.Description || len(next.AppYAML) != apppackage.MaxPackageFileBytes {
		t.Fatal("configuration update changed the saved package description or exceeded the size limit")
	}
}
