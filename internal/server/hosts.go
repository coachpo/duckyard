package server

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"duckyard/internal/model"
)

func normalizeHostResources(resources model.Resources) model.Resources {
	if cpu := resources.CPUPercent; cpu != nil && (*cpu < 0 || *cpu > 100) {
		resources.CPUPercent = nil
	}
	return resources
}

func (s *Server) hostView(h model.Host) model.Host {
	h.ConnectionStatus = "offline"
	if h.LastSeen != nil && time.Since(*h.LastSeen) < s.offline {
		h.ConnectionStatus = "online"
	}
	h.Resources = normalizeHostResources(h.Resources)
	return h
}

func (s *Server) host(r *http.Request) (model.Host, error) {
	h, err := scanJSON[model.Host](s.store.db.QueryRowContext(r.Context(), "SELECT body FROM hosts WHERE id=?", r.PathValue("id")))
	return s.hostView(h), err
}

func (s *Server) listHosts(w http.ResponseWriter, r *http.Request) error {
	hosts, err := collectJSON[model.Host](s.store.db.QueryContext(r.Context(), "SELECT body FROM hosts ORDER BY rowid"))
	if err != nil {
		return err
	}
	for i, h := range hosts {
		hosts[i] = s.hostView(h)
	}
	reply(w, 200, hosts)
	return nil
}

func (s *Server) getHost(w http.ResponseWriter, r *http.Request) error {
	h, err := s.host(r)
	if err != nil {
		return err
	}
	reply(w, 200, h)
	return nil
}

func (s *Server) hostStats(w http.ResponseWriter, r *http.Request) error {
	h, err := s.host(r)
	if err != nil {
		return err
	}
	reply(w, 200, h.Resources)
	return nil
}

func (s *Server) systemStats(r *http.Request) (model.Resources, error) {
	hosts, err := collectJSON[model.Host](s.store.db.QueryContext(r.Context(), "SELECT body FROM hosts"))
	if err != nil {
		return model.Resources{}, err
	}
	var total model.Resources
	var cpuPercent float64
	var sampledCores int
	var memoryUsed uint64
	var memorySampled bool
	for _, h := range hosts {
		h = s.hostView(h)
		if h.ConnectionStatus != "online" {
			continue
		}
		m := h.Resources
		total.CPUCores += m.CPUCores
		if m.CPUPercent != nil && m.CPUCores > 0 {
			cpuPercent += *m.CPUPercent * float64(m.CPUCores)
			sampledCores += m.CPUCores
		}
		total.MemoryTotal += m.MemoryTotal
		if m.MemoryUsed != nil {
			memoryUsed += *m.MemoryUsed
			memorySampled = true
		}
		total.DiskTotal += m.DiskTotal
		total.DiskAvailable += m.DiskAvailable
	}
	if sampledCores > 0 {
		cpuPercent /= float64(sampledCores)
		total.CPUPercent = &cpuPercent
	}
	if memorySampled {
		total.MemoryUsed = &memoryUsed
	}
	return total, nil
}

func (s *Server) systemResources(w http.ResponseWriter, r *http.Request) error {
	total, err := s.systemStats(r)
	if err != nil {
		return err
	}
	reply(w, 200, total)
	return nil
}

func (s *Server) systemStatus(w http.ResponseWriter, r *http.Request) error {
	hosts, err := collectJSON[model.Host](s.store.db.QueryContext(r.Context(), "SELECT body FROM hosts"))
	if err != nil {
		return err
	}
	var online int
	for _, h := range hosts {
		if s.hostView(h).ConnectionStatus == "online" {
			online++
		}
	}
	reply(w, 200, map[string]any{"status": "ok", "hostCount": len(hosts), "onlineHostCount": online})
	return nil
}

func (s *Server) hostInstances(w http.ResponseWriter, r *http.Request) error {
	h, err := s.host(r)
	if err != nil {
		return err
	}
	rows, err := s.store.db.QueryContext(r.Context(), instanceView+
		" JOIN deployments d ON i.id=d.instance_id WHERE d.host_id=? AND i.retired=0 ORDER BY i.id", h.ID)
	items, err := collectRows(rows, err, scanInstanceView)
	if err != nil {
		return err
	}
	reply(w, 200, items)
	return nil
}

func (s *Server) modifyHost(w http.ResponseWriter, r *http.Request) error {
	var b struct {
		Labels           map[string]string `json:"labels"`
		ManagementStatus string            `json:"managementStatus"`
	}
	if err := readJSON(w, r, &b, 16384); err != nil {
		return err
	}
	if b.ManagementStatus != "" && b.ManagementStatus != "active" && b.ManagementStatus != "maintenance" {
		return issue(422, "INVALID_MANAGEMENT_STATUS", "Choose active or maintenance.")
	}
	for k, v := range b.Labels {
		if strings.TrimSpace(k) == "" || len(k) > 64 || len(v) > 128 {
			return issue(422, "INVALID_HOST_LABEL", "Give each label a key up to 64 characters and a value up to 128 characters.")
		}
	}
	var h model.Host
	err := s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		var err error
		h, err = scanJSON[model.Host](tx.QueryRow("SELECT body FROM hosts WHERE id=?", r.PathValue("id")))
		if err != nil {
			return err
		}
		if b.Labels != nil {
			h.Labels = b.Labels
		}
		if b.ManagementStatus != "" {
			h.ManagementStatus = b.ManagementStatus
		}
		_, err = tx.Exec("UPDATE hosts SET body=? WHERE id=?", encode(h), h.ID)
		return err
	})
	if err != nil {
		return err
	}
	reply(w, 200, s.hostView(h))
	return nil
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) error {
	var b struct {
		Name string `json:"name"`
	}
	if err := readJSON(w, r, &b, 16384); err != nil {
		return err
	}
	b.Name = strings.TrimSpace(b.Name)
	if len(b.Name) > 128 {
		return issue(422, "INVALID_HOST_NAME", "Host name must use at most 128 bytes.")
	}
	token := randomID("enroll_")
	now := time.Now().UTC()
	expires := now.Add(15 * time.Minute)
	err := s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM enrollments WHERE expires<?", now.Unix()); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO enrollments(token_hash,name,expires) VALUES(?,?,?)", fingerprint([]byte(token)), b.Name, expires.Unix())
		return err
	})
	if err != nil {
		return err
	}
	reply(w, 201, map[string]any{"token": token, "expiresAt": expires})
	return nil
}

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) error {
	var b struct {
		Token string `json:"token"`
		Name  string `json:"name"`
		CSR   string `json:"csr"`
	}
	if err := readJSON(w, r, &b, 32768); err != nil {
		return err
	}
	key := fingerprint([]byte(b.Token))
	b.Name = strings.TrimSpace(b.Name)
	if len(b.Name) > 128 {
		return issue(422, "INVALID_HOST_NAME", "Host name must use at most 128 bytes.")
	}
	csr, err := parseCSR(b.CSR)
	if err != nil {
		return issue(422, "INVALID_CSR", err.Error())
	}
	csrHash := fingerprint(csr.RawSubjectPublicKeyInfo)
	var id, cert string
	err = s.store.transaction(r.Context(), func(tx *sql.Tx) error {
		var name string
		var previousHash sql.NullString
		var previousID, previousCert sql.NullString
		var expires int64
		err := tx.QueryRow("SELECT name,expires,csr_hash,host_id,certificate FROM enrollments WHERE token_hash=?", key).
			Scan(&name, &expires, &previousHash, &previousID, &previousCert)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && expires <= time.Now().Unix()) {
			return issue(401, "INVALID_ENROLLMENT_TOKEN", "The enrollment token is invalid or expired.")
		}
		if err != nil {
			return err
		}
		if previousHash.Valid {
			if previousHash.String != csrHash {
				return issue(409, "TOKEN_USED", "The enrollment token is already bound to another Host identity.")
			}
			id, cert = previousID.String, previousCert.String
			return nil
		}
		if name == "" {
			name = b.Name
		}
		if name == "" {
			return issue(422, "INVALID_HOST_NAME", "Provide a Host name when enrolling.")
		}
		id = randomID("host_")
		certificate, fp, err := s.ca.issueClient(id, csr)
		if err != nil {
			return err
		}
		cert = certificate
		h := model.Host{ID: id, Name: name, RuntimeStatus: "unknown", ConnectionStatus: "offline", ManagementStatus: "active", Labels: map[string]string{}}
		if _, err := tx.Exec("INSERT INTO hosts VALUES(?,?,?)", id, fp, encode(h)); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE enrollments SET csr_hash=?,host_id=?,certificate=? WHERE token_hash=?", csrHash, id, cert, key)
		return err
	})
	if err != nil {
		return err
	}
	reply(w, 201, map[string]string{"hostId": id, "certificate": cert})
	return nil
}
