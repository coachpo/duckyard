package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"duckyard/internal/model"
)

const agentAPI = "/api/v1/agent"

type identity struct {
	HostID      string `json:"hostId"`
	Certificate string `json:"certificate"`
}

type controller struct {
	base   *url.URL
	client *http.Client
}

type responseError struct {
	status     int
	resolution string
}

func (e responseError) Error() string {
	message := fmt.Sprintf("Controller returned HTTP %d", e.status)
	if e.resolution != "" {
		message += ". " + e.resolution
	}
	return message
}

func enrollmentResolution(response *http.Response) string {
	if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusConflict {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/problem+json" {
		return ""
	}
	const maxProblemBytes = 16 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, maxProblemBytes+1))
	if err != nil || len(body) > maxProblemBytes {
		return ""
	}
	var problem struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(body, &problem); err != nil || problem.Status != response.StatusCode {
		return ""
	}
	switch {
	case problem.Status == http.StatusUnauthorized && problem.Code == "INVALID_ENROLLMENT_TOKEN":
		return "The enrollment token is invalid or expired. Generate a new token in Hosts and retry enrollment."
	case problem.Status == http.StatusConflict && problem.Code == "TOKEN_USED":
		return "This token is already bound to another Host identity. For that Host, retry with its original Agent state directory. To register a new Host, generate a new token in Hosts."
	default:
		return ""
	}
}

func (c controller) request(ctx context.Context, method, path string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base.String()+agentAPI+path, body)
	if err != nil {
		return 0, err
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		rejection := responseError{status: response.StatusCode}
		if path == "/enroll" {
			rejection.resolution = enrollmentResolution(response)
		}
		return response.StatusCode, rejection
	}
	if output != nil && response.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(io.LimitReader(response.Body, int64(model.MaxTaskBodyBytes))).Decode(output); err != nil {
			return response.StatusCode, err
		}
	}
	return response.StatusCode, nil
}

func newController(config Config) (controller, *http.Transport, error) {
	base, err := url.Parse(config.ServerURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
		base.ForceQuery || base.RawQuery != "" || base.Fragment != "" || (base.Path != "" && base.Path != "/") {
		return controller{}, nil, errors.New("server must be an HTTPS origin")
	}
	base.Path = ""
	caPEM, err := os.ReadFile(config.CAFile)
	if err != nil {
		return controller{}, nil, fmt.Errorf("load Controller CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return controller{}, nil, errors.New("Controller CA file must contain a PEM certificate")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	client := &http.Client{
		Timeout:   32 * time.Second,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return controller{base: base, client: client}, transport, nil
}

func loadOrCreateKey(root string) ([]byte, error) {
	path := filepath.Join(root, "agent-key.pem")
	key, err := readPrivate(path)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	generated, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(generated)
	if err != nil {
		return nil, err
	}
	key = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded})
	return key, writePrivate(path, key)
}

func pendingCSR(root, name string, key []byte) (string, error) {
	path := filepath.Join(root, "enrollment.csr")
	data, err := readPrivate(path)
	if err == nil {
		return string(data), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	block, _ := pem.Decode(key)
	if block == nil {
		return "", errors.New("invalid Agent private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: name}}, parsed)
	if err != nil {
		return "", err
	}
	data = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	return string(data), writePrivate(path, data)
}

func (c controller) enroll(ctx context.Context, config Config, key []byte) (identity, error) {
	path := filepath.Join(config.StateDir, "identity.json")
	data, err := readPrivate(path)
	var id identity
	if err == nil {
		err := json.Unmarshal(data, &id)
		return id, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	token := config.EnrollmentToken
	if config.EnrollmentTokenFile != "" {
		data, err = os.ReadFile(config.EnrollmentTokenFile)
		if err != nil {
			return id, err
		}
		token = strings.TrimSpace(string(data))
	}
	if token == "" {
		return id, errors.New("an enrollment token is required until this Agent is registered")
	}
	csr, err := pendingCSR(config.StateDir, config.Name, key)
	if err != nil {
		return id, err
	}
	request := struct {
		Token string `json:"token"`
		Name  string `json:"name"`
		CSR   string `json:"csr"`
	}{token, config.Name, csr}
	if _, err := c.request(ctx, http.MethodPost, "/enroll", request, &id); err != nil {
		return id, fmt.Errorf("enroll Agent: %w", err)
	}
	if id.HostID == "" {
		return id, errors.New("enrollment response did not contain a Host ID")
	}
	if _, err := tls.X509KeyPair([]byte(id.Certificate), key); err != nil {
		return id, fmt.Errorf("enrollment response contained an invalid certificate: %w", err)
	}
	return id, saveJSON(path, id)
}
