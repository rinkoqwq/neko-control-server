// Package tlscert loads the HTTPS certificate for the control server.
// If cert.pem and key.pem are missing, it writes a self-signed certificate
// and reuses that file on later starts. Import replaces the files.
package tlscert

import (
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
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Status is what the settings page shows for remote access.
type Status struct {
	Enabled    bool     `json:"enabled"`
	SelfSigned bool     `json:"self_signed"`
	NotAfter   string   `json:"not_after,omitempty"`
	LocalURL   string   `json:"local_url"`
	LANURLs    []string `json:"lan_urls"`
}

// Manager serves one certificate and can swap it after an import.
type Manager struct {
	dir        string
	mu         sync.RWMutex
	cert       *tls.Certificate
	leaf       *x509.Certificate
	httpListen string
	tlsListen  string
}

// Open loads dir/cert.pem and dir/key.pem, or creates a self-signed pair.
func Open(dir string) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("tls directory: %w", err)
	}
	m := &Manager{dir: dir}
	certPEM, certErr := os.ReadFile(m.certPath())
	keyPEM, keyErr := os.ReadFile(m.keyPath())
	if errors.Is(certErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist) {
		log.Printf("[TLS] no certificate in %s, creating a self-signed one", dir)
		if err := m.generate(); err != nil {
			return nil, err
		}
		return m, nil
	}
	if certErr != nil {
		return nil, certErr
	}
	if keyErr != nil {
		return nil, keyErr
	}
	if err := m.store(certPEM, keyPEM); err != nil {
		return nil, fmt.Errorf("tls certificate: %w", err)
	}
	return m, nil
}

// SetListen records addresses used to build the URLs shown in settings.
func (m *Manager) SetListen(httpAddr, tlsAddr string) {
	m.mu.Lock()
	m.httpListen = httpAddr
	m.tlsListen = tlsAddr
	m.mu.Unlock()
}

// Import checks a PEM certificate and key, saves them, and serves them.
func (m *Manager) Import(certPEM, keyPEM []byte) error {
	if _, err := parsePair(certPEM, keyPEM); err != nil {
		return err
	}
	if err := os.WriteFile(m.keyPath(), keyPEM, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(m.certPath(), certPEM, 0o644); err != nil {
		return err
	}
	if err := m.store(certPEM, keyPEM); err != nil {
		return err
	}
	log.Printf("[TLS] imported certificate")
	return nil
}

// GetCertificate is the tls.Config hook used by the HTTPS server.
func (m *Manager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cert == nil {
		return nil, errors.New("tls certificate is not loaded")
	}
	return m.cert, nil
}

// Status reports the certificate and the addresses to open in a browser.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := Status{
		Enabled:  true,
		LocalURL: httpURL(m.httpListen),
		LANURLs:  lanURLs(m.tlsListen),
	}
	if m.leaf != nil {
		st.SelfSigned = m.leaf.CheckSignature(m.leaf.SignatureAlgorithm, m.leaf.RawTBSCertificate, m.leaf.Signature) == nil
		st.NotAfter = m.leaf.NotAfter.UTC().Format(time.RFC3339)
	}
	return st
}

// Register adds the settings routes for an enabled HTTPS listener.
func (m *Manager) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/tls/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, m.Status())
	})
	mux.HandleFunc("/api/tls/import", m.handleImport)
}

// RegisterDisabled serves status when HTTPS was started with an empty address.
func RegisterDisabled(mux *http.ServeMux, httpListen string) {
	mux.HandleFunc("/api/tls/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, Status{
			Enabled:  false,
			LocalURL: httpURL(httpListen),
			LANURLs:  []string{},
		})
	})
	mux.HandleFunc("/api/tls/import", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusConflict, "HTTPS is disabled")
	})
}

func (m *Manager) handleImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := r.ParseMultipartForm(256 << 10); err != nil {
		writeError(w, http.StatusBadRequest, "expected a certificate file and a key file")
		return
	}
	certPEM, err := readUpload(r, "cert")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	keyPEM, err := readUpload(r, "key")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := m.Import(certPEM, keyPEM); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, m.Status())
}

func (m *Manager) generate() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	if serial.Sign() == 0 {
		serial = big.NewInt(1)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "neko-control"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(2, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  append([]net.IP{net.ParseIP("127.0.0.1")}, lanIPv4()...),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(m.keyPath(), keyPEM, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(m.certPath(), certPEM, 0o644); err != nil {
		return err
	}
	return m.store(certPEM, keyPEM)
}

func (m *Manager) store(certPEM, keyPEM []byte) error {
	leaf, err := parsePair(certPEM, keyPEM)
	if err != nil {
		return err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.cert = &pair
	m.leaf = leaf
	m.mu.Unlock()
	return nil
}

func (m *Manager) certPath() string { return filepath.Join(m.dir, "cert.pem") }
func (m *Manager) keyPath() string  { return filepath.Join(m.dir, "key.pem") }

func parsePair(certPEM, keyPEM []byte) (*x509.Certificate, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("certificate and key do not match")
	}
	if len(pair.Certificate) == 0 {
		return nil, errors.New("no certificate")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if !now.Before(leaf.NotAfter) {
		return nil, fmt.Errorf("certificate expired on %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if now.Add(time.Hour).Before(leaf.NotBefore) {
		return nil, fmt.Errorf("certificate is not valid until %s", leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	return leaf, nil
}

func lanIPv4() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ips []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok || ipnet.IP.To4() == nil {
				continue
			}
			ip := ipnet.IP.To4()
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			ips = append(ips, ip)
		}
	}
	return ips
}

func lanURLs(tlsListen string) []string {
	host, port, err := net.SplitHostPort(tlsListen)
	if err != nil || port == "" || host == "127.0.0.1" || host == "localhost" {
		return []string{}
	}
	urls := make([]string, 0)
	for _, ip := range lanIPv4() {
		urls = append(urls, "https://"+net.JoinHostPort(ip.String(), port))
	}
	return urls
}

func httpURL(listen string) string {
	host := "127.0.0.1"
	port := "8080"
	if h, p, err := net.SplitHostPort(listen); err == nil {
		if p != "" {
			port = p
		}
		if h != "" && h != "0.0.0.0" && h != "::" {
			host = h
		}
	}
	return "http://" + net.JoinHostPort(host, port)
}

func readUpload(r *http.Request, field string) ([]byte, error) {
	f, _, err := r.FormFile(field)
	if err != nil {
		return nil, fmt.Errorf("missing %s file", field)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 256<<10))
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("%s file is empty", field)
	}
	return b, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
