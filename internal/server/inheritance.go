package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"duckyard/internal/model"
)

func inheritanceChainCTE(seed string) string {
	return `inheritance_chain(root_id,deployment_id,depth) AS (` + seed + `
		UNION ALL
		SELECT c.root_id, i.source_deployment_id, c.depth+1
		FROM inheritance_chain c JOIN inherited_data i ON i.deployment_id=c.deployment_id
	)`
}

const declaredStorageReleases = `
	FROM inheritance_chain c
	JOIN deployments d ON d.id=c.deployment_id
	JOIN releases r ON r.instance_id=d.instance_id
	WHERE json_array_length(CAST(r.body AS TEXT),'$.plan.storage')>0`

func validateInheritanceSource(tx *sql.Tx, instanceID, hostID, packageID string) (string, error) {
	var id, sourceHost, sourcePackage string
	var retired bool
	err := tx.QueryRow(`SELECT d.id, d.host_id, json_extract(CAST(i.body AS TEXT),'$.packageId'), i.retired
		FROM instances i JOIN deployments d ON d.instance_id=i.id WHERE i.id=?`, instanceID).
		Scan(&id, &sourceHost, &sourcePackage, &retired)
	if errors.Is(err, sql.ErrNoRows) {
		return "", issue(404, "INHERIT_SOURCE_NOT_FOUND", "The source instance does not exist.")
	}
	if err != nil {
		return "", err
	}
	if !retired {
		return "", issue(409, "INHERIT_SOURCE_ACTIVE", "Uninstall the source instance before inheriting its data.")
	}
	if sourceHost != hostID {
		return "", issue(422, "INHERIT_HOST_MISMATCH", "Choose a source instance on the target Host.")
	}
	if sourcePackage != packageID {
		return "", issue(422, "INHERIT_PACKAGE_MISMATCH", "Choose a source instance of the same package.")
	}
	var successor string
	err = tx.QueryRow(`SELECT d.instance_id FROM inherited_data i JOIN deployments d ON d.id=i.deployment_id
		WHERE i.source_deployment_id=?`, id).Scan(&successor)
	if err == nil {
		return "", issue(409, "INHERIT_SOURCE_CLAIMED", fmt.Sprintf("Instance %s already claimed this source's data.", successor))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var hasStorage bool
	err = tx.QueryRow(`WITH RECURSIVE `+inheritanceChainCTE("VALUES(?1,?1,0)")+
		` SELECT EXISTS (SELECT 1`+declaredStorageReleases+`)`, id).Scan(&hasStorage)
	if err != nil {
		return "", err
	}
	if !hasStorage {
		return "", issue(422, "INHERIT_SOURCE_NO_DATA", "The source and its predecessors have no declared storage.")
	}
	return id, nil
}

func inheritanceSourceDeployments(tx *sql.Tx, deploymentID string) ([]string, error) {
	rows, err := tx.Query(`WITH RECURSIVE `+inheritanceChainCTE("VALUES(?1,?1,0)")+
		` SELECT deployment_id FROM inheritance_chain WHERE depth>0 ORDER BY depth`, deploymentID)
	return collectRows(rows, err, func(row scanner) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
}

type retainedDataSource struct {
	InstanceID     string    `json:"instanceId"`
	DeploymentID   string    `json:"deploymentId"`
	PackageVersion string    `json:"packageVersion"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

func (s *Server) hostRetainedData(w http.ResponseWriter, r *http.Request) error {
	h, err := s.host(r)
	if err != nil {
		return err
	}
	rows, err := s.store.db.QueryContext(r.Context(), `WITH RECURSIVE retained AS (
		SELECT d.id AS deployment_id, i.id AS instance_id, i.body
		FROM deployments d JOIN instances i ON i.id=d.instance_id
		WHERE d.host_id=? AND i.retired=1 AND json_extract(CAST(i.body AS TEXT),'$.packageId')=?
		AND NOT EXISTS (SELECT 1 FROM inherited_data WHERE source_deployment_id=d.id)
	), `+inheritanceChainCTE("SELECT deployment_id, deployment_id, 0 FROM retained")+`
	SELECT body FROM retained
	WHERE deployment_id IN (SELECT c.root_id`+declaredStorageReleases+`)
	ORDER BY instance_id`, h.ID, r.URL.Query().Get("packageId"))
	sources, err := collectRows(rows, err, func(row scanner) (retainedDataSource, error) {
		i, err := scanJSON[model.Instance](row)
		return retainedDataSource{
			InstanceID: i.ID, DeploymentID: i.DeploymentID, PackageVersion: i.PackageVersion, UpdatedAt: i.UpdatedAt,
		}, err
	})
	if err != nil {
		return err
	}
	reply(w, 200, sources)
	return nil
}
