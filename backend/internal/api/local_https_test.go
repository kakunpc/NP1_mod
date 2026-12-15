package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/np1-control-center/ncc/internal/config"
)

type certificateConn struct {
	net.Conn
	src, dst *net.TCPAddr
}

func (c certificateConn) LocalAddr() net.Addr  { return c.dst }
func (c certificateConn) RemoteAddr() net.Addr { return c.src }

func TestLocalHTTPS(t *testing.T) {
	dir := t.TempDir()
	s := New(config.Config{StateDir: dir, NetworkTrust: true, Listen: "192.0.2.1:443"})
	defer s.Close()
	s.tailnet.set("device.example.ts.net.")
	const a = "192.0.2.10"
	const b = "192.0.2.11"
	const dest = "192.0.2.1"
	const endpoint = "http://192.0.2.1/api/v1/settings/https"
	rr := httptest.NewRecorder()
	session, _ := s.auth.Bootstrap(rr, httptest.NewRequest("GET", endpoint, nil))
	call := func(src, path, body string, code int) []byte {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "PUT"
		}
		r := httptest.NewRequest(method, endpoint+path, strings.NewReader(body))
		r.RemoteAddr = src + ":12345"
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(dest), Port: 80}))
		r.Header.Set("X-Forwarded-For", a)
		r.Header.Set("Origin", "http://192.0.2.1")
		r.Header.Set("X-Request-ID", "test")
		r.AddCookie(rr.Result().Cookies()[0])
		r.Header.Set("X-CSRF-Token", session.CSRF)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("unexpected response: %d, want %d", w.Code, code)
		}
		return w.Body.Bytes()
	}
	change := func(src, expected string, enabled bool, code int) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"expectedSHA256": expected, "enabled": enabled})
		data := call(src, "", string(body), code)
		var status struct {
			SHA256               string
			Key, Root, Leaf, DER []byte
		}
		if err := json.Unmarshal(data, &status); err != nil || status.Key != nil || status.DER != nil || status.Root != nil || status.Leaf != nil {
			t.Fatal("invalid status")
		}
		return status.SHA256
	}
	if !bytes.Contains(call(a, "", "", 200), []byte(`"sha256":""`)) {
		t.Fatal("read enrolled device")
	}
	call(b, "", `{"source":"192.0.2.10","destination":"192.0.2.1","expectedSHA256":"","enabled":true}`, 400)
	first := change(a, "", true, 200)
	if len(first) != 64 {
		t.Fatal("missing root")
	}
	change(b, "", true, 409)
	if !bytes.Equal(call(a, "", "", 200), call(b, "", "", 200)) {
		t.Fatal("client-specific status")
	}
	rootPath := "/root.cer?sha256=" + first
	ca, err := x509.ParseCertificate(call(b, rootPath, "", 200))
	if err != nil || !ca.IsCA || ca.CheckSignatureFrom(ca) != nil {
		t.Fatal("invalid local root")
	}
	if !bytes.Equal(ca.Raw, call("127.0.0.1", rootPath, "", 200)) {
		t.Fatal("root differs over ADB")
	}
	const other = "198.51.100.1"
	addresses := map[string]bool{dest + ":443": true, other + ":443": true, "127.0.0.1:443": true, "203.0.113.1:80": true}
	now := time.Now()
	refresh := func(at time.Time) {
		t.Helper()
		if err := s.https.reconcile(s.managementSANs(addresses), at); err != nil {
			t.Fatal(err)
		}
	}
	refresh(now)
	pair := s.https.pair
	refresh(now.Add(time.Minute))
	if pair == nil || pair != s.https.pair {
		t.Fatal("unnecessary issuance")
	}
	for _, bad := range []string{a, b, "127.0.0.1", "203.0.113.1", "unknown.example"} {
		if pair.Leaf.VerifyHostname(bad) == nil {
			t.Fatal("unexpected SAN", bad)
		}
	}
	fallback := new(tls.Certificate)
	cfg := s.managementTLS(fallback)
	selectPair := func(src, dst string) *tls.Certificate {
		t.Helper()
		c := certificateConn{nil, &net.TCPAddr{IP: net.ParseIP(src), Port: 54321}, &net.TCPAddr{IP: net.ParseIP(dst), Port: 443}}
		cert, err := cfg.GetCertificate(&tls.ClientHelloInfo{Conn: c})
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	if selectPair(a, "127.0.0.1") != fallback || selectPair(a, "192.0.2.2") != fallback {
		t.Fatal("unexpected fallback")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for _, tc := range []struct{ src, dst, name string }{
		{a, dest, dest}, {b, dest, dest}, {a, other, other}, {b, other, "device.example.ts.net"}, {b, other, "device"},
	} {
		server, client := net.Pipe()
		c := certificateConn{server, &net.TCPAddr{IP: net.ParseIP(tc.src), Port: 30000}, &net.TCPAddr{IP: net.ParseIP(tc.dst), Port: 443}}
		done := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		go func() { done <- tls.Server(c, cfg).HandshakeContext(ctx) }()
		conn := tls.Client(client, &tls.Config{RootCAs: roots, ServerName: tc.name})
		err := conn.HandshakeContext(ctx)
		serverErr := <-done
		client.Close()
		server.Close()
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if serverErr != nil {
			t.Fatal(serverErr)
		}
		if !conn.ConnectionState().PeerCertificates[0].Equal(pair.Leaf) {
			t.Fatal("clients received different leaves")
		}
	}
	delete(addresses, other+":443")
	addresses["203.0.113.2:443"] = true
	s.tailnet.set("renamed.example.ts.net.")
	refresh(now.Add(time.Hour))
	updated := s.https.pair
	if updated == pair || updated.Leaf.VerifyHostname(other) == nil || updated.Leaf.VerifyHostname("device.example.ts.net") == nil {
		t.Fatal("stale SANs")
	}
	verify := func(cert *tls.Certificate, at time.Time) {
		t.Helper()
		for _, name := range []string{dest, "203.0.113.2", "renamed.example.ts.net", "renamed"} {
			if _, err := cert.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, CurrentTime: at}); err != nil {
				t.Fatal(err)
			}
		}
	}
	verify(updated, now.Add(time.Hour))
	later := now.Add(350 * 24 * time.Hour)
	refresh(later)
	if updated == s.https.pair {
		t.Fatal("automatic renewal did not run")
	}
	verify(s.https.pair, later)
	var reloaded localHTTPS
	reloaded.init(dir)
	if reloaded.root.fingerprint() != first {
		t.Fatal("root changed on restart")
	}
	if err := reloaded.reconcile(s.managementSANs(addresses), later); err != nil {
		t.Fatal(err)
	}
	verify(reloaded.pair, later)
	refresh(now.AddDate(6, 0, 0))
	if selectPair(b, dest) != fallback || s.https.root.fingerprint() != first {
		t.Fatal("expired root silently replaced or used")
	}
	rotated := change(b, first, true, 200)
	if rotated == first || rotated == "" {
		t.Fatal("rotation failed")
	}
	call(a, rootPath, "", 404)
	change(a, first, false, 409)
	change(a, rotated, false, 200)
	if selectPair(a, dest) != fallback || selectPair(b, dest) != fallback {
		t.Fatal("stop did not affect all clients")
	}
	var stopped localHTTPS
	stopped.init(dir)
	if stopped.unavailable || stopped.root != nil {
		t.Fatal("stop not persisted")
	}
}

func TestLocalHTTPSInvalidState(t *testing.T) {
	dir := t.TempDir()
	var m localHTTPS
	m.init(dir)
	if err := os.WriteFile(m.path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	m.init(dir)
	if err := m.change("", true, managementSANs{}, time.Now()); err == nil {
		t.Fatal("overwrote unreadable root")
	}
}
