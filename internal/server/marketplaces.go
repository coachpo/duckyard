package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"duckyard/internal/apppackage"
)

type packageSource struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	RepositoryURL string `json:"repositoryUrl,omitempty"`
	Ref           string `json:"ref,omitempty"`
	Commit        string `json:"commit,omitempty"`
}

var builtinSource = packageSource{ID: "builtin", Name: "Built-in"}

type marketplace struct {
	packageSource
	SyncedAt     time.Time `json:"syncedAt"`
	SyncError    string    `json:"syncError,omitempty"`
	SyncRevision int64     `json:"syncRevision"`
}

func (s *Server) listMarketplaces(w http.ResponseWriter, r *http.Request) error {
	items, err := collectJSON[marketplace](s.store.db.QueryContext(r.Context(), "SELECT body FROM marketplaces ORDER BY rowid"))
	if err != nil {
		return err
	}
	reply(w, 200, items)
	return nil
}

func (s *Server) addMarketplace(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		RepositoryURL string `json:"repositoryUrl"`
		Ref           string `json:"ref"`
	}
	if err := readJSON(w, r, &body, 8192); err != nil {
		return err
	}
	repositoryURL := strings.TrimSpace(body.RepositoryURL)
	ref := strings.TrimSpace(body.Ref)
	if _, ok := apppackage.RepositoryProtocol(repositoryURL); !ok {
		return issue(422, "INVALID_REPOSITORY_URL", "Use an HTTPS, SSH, user@host:path, or absolute file:/// Git repository address without a password, query, or fragment.")
	}

	m := marketplace{packageSource: packageSource{
		ID: randomID("mkt_"), RepositoryURL: repositoryURL, Ref: ref,
	}}
	snapshot, err := apppackage.FetchMarketplace(r.Context(), repositoryURL, ref, s.marketplaceGitConfig)
	if err != nil {
		return issue(422, "MARKETPLACE_IMPORT_FAILED", err.Error())
	}
	m.Name, m.Commit, m.Ref, m.SyncedAt = snapshot.Name, snapshot.Commit, snapshot.Ref, time.Now().UTC()
	err = s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO marketplaces(id,body) VALUES(?,?)", m.ID, encode(m)); err != nil {
			return err
		}
		return insertMarketplacePackages(tx, m.ID, snapshot.Packages)
	})
	if err != nil {
		return err
	}
	reply(w, 201, m)
	return nil
}

func (s *Server) syncMarketplace(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if _, busy := s.marketplaceSyncs.LoadOrStore(id, struct{}{}); busy {
		return issue(409, "MARKETPLACE_SYNC_IN_PROGRESS", "This Marketplace is already syncing.")
	}
	defer s.marketplaceSyncs.Delete(id)

	m, err := scanJSON[marketplace](s.store.db.QueryRowContext(r.Context(), "SELECT body FROM marketplaces WHERE id=?", id))
	if err != nil {
		return err
	}
	snapshot, syncErr := apppackage.FetchMarketplace(r.Context(), m.RepositoryURL, m.Ref, s.marketplaceGitConfig)
	// Syncs are serialized per source. Unlike syncedAt, the revision also
	// orders failures that leave the same successful snapshot in place.
	m.SyncRevision++
	if syncErr != nil {
		m.SyncError = syncErr.Error()
	} else {
		m.Name, m.Commit, m.Ref, m.SyncedAt, m.SyncError = snapshot.Name, snapshot.Commit, snapshot.Ref, time.Now().UTC(), ""
	}
	err = s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE marketplaces SET body=? WHERE id=?", encode(m), id)
		if err := requireMarketplace(result, err); err != nil {
			return err
		}
		if syncErr != nil {
			return nil
		}
		if _, err := tx.Exec("DELETE FROM marketplace_packages WHERE source_id=?", id); err != nil {
			return err
		}
		return insertMarketplacePackages(tx, id, snapshot.Packages)
	})
	if err != nil {
		return err
	}
	if syncErr != nil {
		problem := struct {
			*apiError
			Marketplace marketplace `json:"marketplace"`
		}{issue(422, "MARKETPLACE_SYNC_FAILED", m.SyncError), m}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(problem.Status)
		_, _ = w.Write(encode(problem))
		return nil
	}
	reply(w, 200, m)
	return nil
}

func insertMarketplacePackages(tx *sql.Tx, id string, packages []*apppackage.Package) error {
	for _, p := range packages {
		meta := p.Manifest.Metadata
		app, compose := p.Source()
		if _, err := tx.Exec("INSERT INTO marketplace_packages(source_id,app_id,version,app,compose) VALUES(?,?,?,?,?)",
			id, meta.ID, meta.Version, app, compose); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) removeMarketplace(w http.ResponseWriter, r *http.Request) error {
	result, err := s.store.db.ExecContext(r.Context(), "DELETE FROM marketplaces WHERE id=?", r.PathValue("id"))
	if err := requireMarketplace(result, err); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func requireMarketplace(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return sql.ErrNoRows
	}
	return err
}

type catalogApp struct {
	apppackage.Manifest
	Source                 packageSource `json:"source"`
	RequiresManagedStartup bool          `json:"requiresManagedStartup"`
}

func (s *Server) listApps(w http.ResponseWriter, r *http.Request) error {
	apps := make([]catalogApp, 0, len(s.apps))
	for _, p := range s.apps {
		apps = append(apps, catalogApp{p.Manifest, builtinSource, p.RequiresManagedStartup()})
	}
	rows, err := s.store.db.QueryContext(r.Context(), `
		SELECT m.body, p.app, p.compose FROM marketplace_packages p JOIN marketplaces m ON m.id=p.source_id
		ORDER BY m.rowid, p.app_id, p.version`)
	external, err := collectRows(rows, err, scanCatalogApp)
	if err != nil {
		return err
	}
	reply(w, 200, append(apps, external...))
	return nil
}

func scanCatalogApp(row scanner) (catalogApp, error) {
	var app catalogApp
	var source, manifest, compose []byte
	if err := row.Scan(&source, &manifest, &compose); err != nil {
		return app, err
	}
	if err := decode(source, &app.Source); err != nil {
		return app, err
	}
	if err := decode(manifest, &app.Manifest); err != nil {
		return app, err
	}
	var err error
	app.RequiresManagedStartup, err = apppackage.SnapshotRequiresManagedStartup(compose)
	return app, err
}

type catalogQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Server) findApp(ctx context.Context, db catalogQuery, sourceID, id, version, expectedCommit string) (*apppackage.Package, packageSource, error) {
	if sourceID == "" || sourceID == builtinSource.ID {
		if expectedCommit != "" {
			return nil, packageSource{}, issue(422, "INVALID_EXPECTED_SOURCE_COMMIT", "The built-in Catalog does not have a Git commit.")
		}
		var found *apppackage.Package
		for _, p := range s.apps {
			if p.Manifest.Metadata.ID == id && (version == "" || p.Manifest.Metadata.Version == version) {
				if found != nil {
					return nil, packageSource{}, versionRequired()
				}
				found = p
			}
		}
		if found == nil {
			return nil, packageSource{}, appNotFound()
		}
		return found, builtinSource, nil
	}
	if version == "" {
		return nil, packageSource{}, versionRequired()
	}
	var rawSource, app, compose []byte
	err := db.QueryRowContext(ctx, `
		SELECT m.body, p.app, p.compose FROM marketplaces m
		LEFT JOIN marketplace_packages p ON p.source_id=m.id AND p.app_id=? AND p.version=?
		WHERE m.id=?`, id, version, sourceID).Scan(&rawSource, &app, &compose)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, packageSource{}, appNotFound()
	}
	if err != nil {
		return nil, packageSource{}, err
	}
	var source packageSource
	if err := decode(rawSource, &source); err != nil {
		return nil, packageSource{}, err
	}
	if expectedCommit != "" && source.Commit != expectedCommit {
		return nil, packageSource{}, issue(409, "CATALOG_SNAPSHOT_CHANGED", "The Git source has changed. Review the current Catalog package before installing.")
	}
	if app == nil {
		return nil, packageSource{}, appNotFound()
	}
	p, err := apppackage.ParseSnapshot(app, compose)
	return p, source, err
}

func versionRequired() error {
	return issue(400, "VERSION_REQUIRED", "Choose a package version.")
}

func appNotFound() error {
	return issue(404, "APP_NOT_FOUND", "The requested package version is not in the Catalog.")
}

func (s *Server) app(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	p, source, err := s.findApp(r.Context(), s.store.db, q.Get("sourceId"), r.PathValue("id"), q.Get("version"), "")
	if err != nil {
		return err
	}
	reply(w, 200, catalogApp{p.Manifest, source, p.RequiresManagedStartup()})
	return nil
}
