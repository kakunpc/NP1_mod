package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/np1-control-center/ncc/internal/config"
)

// One trust anchor per NP1. Only the public certificate is downloadable.
// The server key and leaf are ephemeral; the root survives a restart.
type deviceRoot struct {
	DER, Key []byte
	ca       *x509.Certificate
	signer   *ecdsa.PrivateKey
}

func (r *deviceRoot) prepare() error {
	ca, err := x509.ParseCertificate(r.DER)
	if err != nil {
		return err
	}
	key, err := x509.ParseECPrivateKey(r.Key)
	if err != nil {
		return err
	}
	if !ca.IsCA || !ca.MaxPathLenZero || ca.CheckSignatureFrom(ca) != nil || !key.PublicKey.Equal(ca.PublicKey) {
		return errors.New("invalid device root")
	}
	r.ca, r.signer = ca, key
	return nil
}

func localSerial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	return n.Add(n, big.NewInt(1)), nil
}

func newDeviceRoot(now time.Time) (*deviceRoot, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := localSerial()
	if err != nil {
		return nil, err
	}
	ca := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "NP1CC Local " + serial.Text(16)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(5, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
	}
	r := new(deviceRoot)
	if r.DER, err = x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key); err != nil {
		return nil, err
	}
	if r.Key, err = x509.MarshalECPrivateKey(key); err != nil {
		return nil, err
	}
	if err = r.prepare(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *deviceRoot) fingerprint() string {
	if r == nil {
		return ""
	}
	sum := sha256.Sum256(r.DER)
	return hex.EncodeToString(sum[:])
}

type managementSANs struct {
	ips   []netip.Addr
	names []string
}

// Only configured HTTPS listeners and verified local MagicDNS names can
// supply identities. Never sign a name or address supplied by a client.
func (s *Server) managementSANs(addresses map[string]bool) managementSANs {
	var out managementSANs
	_, port, _ := net.SplitHostPort(s.cfg.Listen)
	for addr := range addresses {
		host, p, err := net.SplitHostPort(addr)
		if err != nil || p != port {
			continue
		}
		ip, err := netip.ParseAddr(host)
		if err == nil && ip.IsGlobalUnicast() {
			out.ips = append(out.ips, ip.Unmap())
		}
	}
	slices.SortFunc(out.ips, netip.Addr.Compare)
	out.ips = slices.Compact(out.ips)
	s.tailnet.mu.RLock()
	defer s.tailnet.mu.RUnlock()
	for name := range s.tailnet.names {
		if !strings.HasSuffix(name, ".ts.net") || len(name) > 253 {
			continue
		}
		parts := strings.Split(name, ".")
		for _, part := range parts {
			if !validLabel(part) {
				return out
			}
		}
		out.names = []string{name, parts[0]}
	}
	return out
}

func (r *deviceRoot) issue(sans managementSANs, now time.Time) (*tls.Certificate, error) {
	if r == nil || len(sans.ips) == 0 || now.Before(r.ca.NotBefore) || !now.Before(r.ca.NotAfter) {
		return nil, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := localSerial()
	if err != nil {
		return nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "NP1 Control Center"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: sans.names,
	}
	if leaf.NotAfter.After(r.ca.NotAfter) {
		leaf.NotAfter = r.ca.NotAfter
	}
	for _, ip := range sans.ips {
		leaf.IPAddresses = append(leaf.IPAddresses, ip.AsSlice())
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, r.ca, &key.PublicKey, r.signer)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, nil
}

type localHTTPS struct {
	mu          sync.RWMutex
	path        string
	unavailable bool
	root        *deviceRoot
	sans        managementSANs
	pair        *tls.Certificate
}

func (m *localHTTPS) init(dir string) {
	m.path = filepath.Join(dir, "device-https.json")
	data, err := os.ReadFile(m.path)
	if os.IsNotExist(err) {
		return
	}
	var root *deviceRoot
	if err != nil || json.Unmarshal(data, &root) != nil || (root != nil && root.prepare() != nil) {
		m.unavailable = true
		return
	}
	m.root = root
}

// Reconcile on the listener timer, outside TLS handshakes. Keep the same
// leaf for all clients until the SAN set changes or renewal is due.
func (m *localHTTPS) reconcile(sans managementSANs, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.root == nil {
		return nil
	}
	if m.pair != nil && slices.Equal(m.sans.ips, sans.ips) && slices.Equal(m.sans.names, sans.names) {
		leaf := m.pair.Leaf
		if !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter) && (leaf.NotAfter.Equal(m.root.ca.NotAfter) || now.Add(30*24*time.Hour).Before(leaf.NotAfter)) {
			return nil
		}
	}
	pair, err := m.root.issue(sans, now)
	if err != nil {
		return err
	}
	m.pair, m.sans = pair, sans
	return nil
}

func (s *Server) managementTLS(fallback *tls.Certificate) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			// Leave the existing ADB loopback certificate and fingerprint intact.
			dst, err := netip.ParseAddrPort(hello.Conn.LocalAddr().String())
			if err != nil || dst.Addr().IsLoopback() {
				return fallback, nil
			}
			s.https.mu.RLock()
			pair := s.https.pair
			s.https.mu.RUnlock()
			now := time.Now()
			if pair != nil && !now.Before(pair.Leaf.NotBefore) && now.Before(pair.Leaf.NotAfter) && pair.Leaf.VerifyHostname(dst.Addr().Unmap().String()) == nil {
				return pair, nil
			}
			return fallback, nil
		}}
}

type localHTTPSChange struct {
	Expected *string `json:"expectedSHA256"`
	Enabled  *bool   `json:"enabled"`
}

var errRootChanged = errors.New("device root changed")

func (m *localHTTPS) change(expected string, enabled bool, sans managementSANs, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unavailable {
		return errors.New("cannot load device root")
	}
	if expected != m.root.fingerprint() {
		return errRootChanged
	}
	var root *deviceRoot
	if enabled {
		var err error
		root, err = newDeviceRoot(now)
		if err != nil {
			return err
		}
	}
	pair, err := root.issue(sans, now)
	if err != nil {
		return err
	}
	if err = config.Atomic(m.path, root); err != nil {
		return err
	}
	m.root, m.pair, m.sans = root, pair, sans
	return nil
}

func (s *Server) localHTTPSHandler(w http.ResponseWriter, r *http.Request) {
	m := &s.https
	if m.unavailable {
		fail(w, 503, "CERTIFICATE_STORE", "証明書の保存データを確認してください")
		return
	}
	if r.Method == http.MethodPut {
		var body localHTTPSChange
		session, ok := s.auth.Get(r)
		if !ok || session.Role != "admin" {
			fail(w, 403, "PERMISSION_DENIED", "管理者権限が必要です")
			return
		}
		if !decode(w, r, &body) {
			return
		}
		if body.Enabled == nil || body.Expected == nil {
			fail(w, 400, "INVALID_INPUT", "操作と証明書を確認してください")
			return
		}
		err := m.change(*body.Expected, *body.Enabled, s.managementSANs(managementAddresses(s.cfg)), time.Now())
		if errors.Is(err, errRootChanged) {
			fail(w, 409, "CERTIFICATE_CHANGED", "ルート証明書が変わりました。再読み込みしてください")
			return
		}
		if err != nil {
			fail(w, 500, "CERTIFICATE_SAVE", "証明書を作成・保存できません")
			return
		}
	}
	m.mu.RLock()
	root, pair, sans := m.root, m.pair, m.sans
	m.mu.RUnlock()
	if strings.HasSuffix(r.URL.Path, "/root.cer") {
		if root == nil || r.URL.Query().Get("sha256") != root.fingerprint() {
			fail(w, 404, "CERTIFICATE_CHANGED", "証明書を再確認してください")
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `inline; filename="np1cc-root.cer"`)
		_, _ = w.Write(root.DER)
		return
	}
	status := map[string]any{"sha256": root.fingerprint()}
	if root != nil {
		status["expires"] = root.ca.NotAfter
	}
	if pair != nil {
		status["serverExpires"] = pair.Leaf.NotAfter
		status["ips"] = sans.ips
		status["names"] = sans.names
	}
	jsonOut(w, 200, status)
}
