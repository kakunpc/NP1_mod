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
	"strings"
	"sync"
	"time"

	"github.com/np1-control-center/ncc/internal/config"
)

// Select by the actual TCP endpoints. Neither HTTP headers nor TLS names
// identify a client. The destination also scopes the server IP SAN.
type httpsRoute struct{ Source, Destination netip.Addr }

func routeFor(remote, local string) (httpsRoute, bool) {
	src, err1 := netip.ParseAddrPort(remote)
	dst, err2 := netip.ParseAddrPort(local)
	r := httpsRoute{src.Addr().Unmap(), dst.Addr().Unmap()}
	return r, err1 == nil && err2 == nil && r.Source.IsGlobalUnicast() && r.Destination.IsGlobalUnicast()
}
func (r httpsRoute) id() string { return r.Source.String() + "/" + r.Destination.String() }

type localCertificate struct {
	Root, Leaf, Key []byte
	pair            *tls.Certificate
}

func (p *localCertificate) prepare() error {
	ca, err := x509.ParseCertificate(p.Root)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(p.Leaf)
	if err != nil {
		return err
	}
	if err = leaf.CheckSignatureFrom(ca); err != nil {
		return err
	}
	key, err := x509.ParseECPrivateKey(p.Key)
	if err != nil {
		return err
	}
	if !key.PublicKey.Equal(leaf.PublicKey) {
		return errors.New("server key mismatch")
	}
	p.pair = &tls.Certificate{Certificate: [][]byte{p.Leaf}, PrivateKey: key, Leaf: leaf}
	return nil
}

// Each client gets its own self-signed root. Its signing key is used just
// once and never serialized. Persist only the server key and public certs.
func newLocalCertificate(dst netip.Addr, names []string, now time.Time) (*localCertificate, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	serial.Add(serial, big.NewInt(1))
	ca := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "NP1CC Local " + serial.Text(16)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "NP1 Control Center"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{dst.AsSlice()}, DNSNames: names,
	}
	p := new(localCertificate)
	if p.Root, err = x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey); err != nil {
		return nil, err
	}
	if p.Leaf, err = x509.CreateCertificate(rand.Reader, leaf, ca, &serverKey.PublicKey, caKey); err != nil {
		return nil, err
	}
	if p.Key, err = x509.MarshalECPrivateKey(serverKey); err != nil {
		return nil, err
	}
	if err := p.prepare(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *localCertificate) fingerprint() string {
	if p == nil {
		return ""
	}
	sum := sha256.Sum256(p.Root)
	return hex.EncodeToString(sum[:])
}

type localHTTPS struct {
	mu      sync.RWMutex
	path    string
	entries map[string]*localCertificate
}

func (m *localHTTPS) init(dir string) {
	m.path = filepath.Join(dir, "local-https.json")
	m.entries = make(map[string]*localCertificate)
	data, err := os.ReadFile(m.path)
	if os.IsNotExist(err) {
		return
	}
	var saved map[string]*localCertificate
	if err != nil || json.Unmarshal(data, &saved) != nil {
		m.entries = nil
		return
	}
	for id, p := range saved {
		if p == nil || p.prepare() != nil {
			m.entries = nil
			return
		}
		m.entries[id] = p
	}
}

func (m *localHTTPS) lookup(r httpsRoute) *localCertificate {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.entries[r.id()]
}

func (s *Server) managementTLS(fallback *tls.Certificate) *tls.Config {
	// Never resume a session selected on another address or before a rotation.
	return &tls.Config{MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			route, ok := routeFor(hello.Conn.RemoteAddr().String(), hello.Conn.LocalAddr().String())
			if ok {
				if p := s.https.lookup(route); p != nil {
					leaf := p.pair.Leaf
					now := time.Now()
					if !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter) && leaf.VerifyHostname(route.Destination.String()) == nil {
						return p.pair, nil
					}
				}
			}
			return fallback, nil
		}}
}

func (s *Server) certificateNames() []string {
	s.tailnet.mu.RLock()
	defer s.tailnet.mu.RUnlock()
	for name := range s.tailnet.names {
		if !strings.HasSuffix(name, ".ts.net") || len(name) > 253 {
			continue
		}
		parts := strings.Split(name, ".")
		for _, part := range parts {
			if !validLabel(part) {
				return nil
			}
		}
		return []string{name, parts[0]}
	}
	return nil
}

const maxLocalCertificates = 64

func (s *Server) localHTTPSHandler(w http.ResponseWriter, r *http.Request) {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	var route httpsRoute
	var ok bool
	if local != nil {
		route, ok = routeFor(r.RemoteAddr, local.String())
	}
	if !ok {
		fail(w, 409, "DIRECT_CONNECTION_REQUIRED", "NP1の管理IPから直接開いてください。ADB転送では従来の証明書を使います")
		return
	}
	m := &s.https
	var p *localCertificate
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
		var failure *certificateError
		p, failure = m.change(route, body, s.certificateNames())
		if failure != nil {
			fail(w, failure.status, failure.code, failure.reason)
			return
		}
	} else {
		m.mu.RLock()
		available := m.entries != nil
		p = m.entries[route.id()]
		m.mu.RUnlock()
		if !available {
			fail(w, 503, "CERTIFICATE_STORE", "証明書の保存データを確認してください")
			return
		}
	}
	if strings.HasSuffix(r.URL.Path, "/root.cer") {
		if p == nil || r.URL.Query().Get("sha256") != p.fingerprint() {
			fail(w, 404, "CERTIFICATE_CHANGED", "接続元と証明書を再確認してください")
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `inline; filename="np1cc-root.cer"`)
		_, _ = w.Write(p.Root)
		return
	}
	status := map[string]any{"source": route.Source.String(), "destination": route.Destination.String(), "sha256": p.fingerprint()}
	if p != nil {
		status["expires"] = p.pair.Leaf.NotAfter
		status["names"] = p.pair.Leaf.DNSNames
	}
	jsonOut(w, 200, status)
}

type localHTTPSChange struct {
	Source      string  `json:"source"`
	Destination string  `json:"destination"`
	Expected    *string `json:"expectedSHA256"`
	Enabled     *bool   `json:"enabled"`
}

type certificateError struct {
	status       int
	code, reason string
}

// Serialize changes and publish the new snapshot only after durable storage.
// Neither the request body nor response I/O holds the TLS selection lock.
func (m *localHTTPS) change(route httpsRoute, body localHTTPSChange, names []string) (*localCertificate, *certificateError) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		return nil, &certificateError{503, "CERTIFICATE_STORE", "証明書の保存データを確認してください"}
	}
	p := m.entries[route.id()]
	if body.Source != route.Source.String() || body.Destination != route.Destination.String() || *body.Expected != p.fingerprint() {
		return nil, &certificateError{409, "CERTIFICATE_CHANGED", "接続元または証明書が変わりました。再読み込みしてください"}
	}
	next := make(map[string]*localCertificate)
	now := time.Now()
	for id, v := range m.entries {
		if id != route.id() && now.Before(v.pair.Leaf.NotAfter) {
			next[id] = v
		}
	}
	p = nil
	if *body.Enabled {
		if len(next) >= maxLocalCertificates {
			return nil, &certificateError{409, "CERTIFICATE_LIMIT", "証明書の登録上限です"}
		}
		var err error
		p, err = newLocalCertificate(route.Destination, names, now)
		if err != nil {
			return nil, &certificateError{500, "CERTIFICATE_CREATE", "証明書を作成できません"}
		}
		next[route.id()] = p
	}
	if config.Atomic(m.path, next) != nil {
		return nil, &certificateError{500, "CERTIFICATE_SAVE", "証明書を保存できません"}
	}
	m.entries = next
	return p, nil
}
