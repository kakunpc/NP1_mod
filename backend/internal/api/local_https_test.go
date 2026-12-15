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
	s := New(config.Config{StateDir: dir, NetworkTrust: true})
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
		body, _ := json.Marshal(map[string]any{"source": src, "destination": dest, "expectedSHA256": expected, "enabled": enabled})
		data := call(src, "", string(body), code)
		var status struct {
			SHA256          string
			Key, Root, Leaf []byte
		}
		if err := json.Unmarshal(data, &status); err != nil || status.Key != nil || status.Root != nil || status.Leaf != nil {
			t.Fatal("invalid status")
		}
		return status.SHA256
	}
	if !bytes.Contains(call(a, "", "", 200), []byte(`"sha256":""`)) {
		t.Fatal("a read must not enroll the client")
	}
	call("127.0.0.1", "", "", 409)
	call(b, "", `{"source":"192.0.2.10","destination":"192.0.2.1","expectedSHA256":"","enabled":true}`, 409)
	first := change(a, "", true, 200)
	second := change(b, "", true, 200)
	if len(first) != 64 || len(second) != 64 || first == second {
		t.Fatal("expected distinct roots")
	}
	change(a, "", true, 409)
	getRoot := func(src, fp string) *x509.Certificate {
		t.Helper()
		root, err := x509.ParseCertificate(call(src, "/root.cer?sha256="+fp, "", 200))
		if err != nil || !root.IsCA || root.CheckSignatureFrom(root) != nil {
			t.Fatal("invalid local root")
		}
		return root
	}
	ca := getRoot(a, first)
	call(b, "/root.cer?sha256="+first, "", 404)
	caB := getRoot(b, second)
	var reloaded localHTTPS
	reloaded.init(dir)
	route, _ := routeFor(a+":1234", dest+":443")
	if reloaded.lookup(route).fingerprint() != first {
		t.Fatal("root changed on restart")
	}
	fallback := new(tls.Certificate)
	cfg := s.managementTLS(fallback)
	selectPair := func(src, dst string) *tls.Certificate {
		t.Helper()
		c := certificateConn{nil, &net.TCPAddr{IP: net.ParseIP(src), Port: 54321}, &net.TCPAddr{IP: net.ParseIP(dst), Port: 443}}
		pair, err := cfg.GetCertificate(&tls.ClientHelloInfo{Conn: c})
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	if !cfg.SessionTicketsDisabled || selectPair("127.0.0.1", "127.0.0.1") != fallback || selectPair(a, "192.0.2.2") != fallback || selectPair("192.0.2.12", dest) != fallback {
		t.Fatal("unexpected certificate fallback")
	}
	for _, tc := range []struct {
		source, name string
		root         *x509.Certificate
	}{
		{a, dest, ca}, {b, dest, caB}, {a, "device.example.ts.net", ca}, {a, "device", ca},
	} {
		// Run a real handshake, including the no-SNI IP URL case.
		server, client := net.Pipe()
		c := certificateConn{server, &net.TCPAddr{IP: net.ParseIP(tc.source), Port: 30000}, &net.TCPAddr{IP: net.ParseIP(dest), Port: 443}}
		roots := x509.NewCertPool()
		roots.AddCert(tc.root)
		done := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		go func() { done <- tls.Server(c, cfg).HandshakeContext(ctx) }()
		err := tls.Client(client, &tls.Config{RootCAs: roots, ServerName: tc.name}).HandshakeContext(ctx)
		client.Close()
		server.Close()
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
	if selectPair(a, dest).Leaf.CheckSignatureFrom(caB) == nil || selectPair(a, dest).Leaf.VerifyHostname(a) == nil {
		t.Fatal("wrong root or SAN")
	}
	rotated := change(a, first, true, 200)
	if rotated == first || rotated == "" {
		t.Fatal("rotation failed")
	}
	call(a, "/root.cer?sha256="+first, "", 404)
	change(a, rotated, false, 200)
	if selectPair(a, dest) != fallback || selectPair(b, dest) == fallback {
		t.Fatal("stop affected another client")
	}
}

func TestLocalHTTPSInvalidStateAndExpiry(t *testing.T) {
	dir := t.TempDir()
	s := new(Server)
	s.https.init(dir)
	route, ok := routeFor("[::ffff:192.0.2.20]:8888", "192.0.2.1:443")
	if !ok || route.Source.String() != "192.0.2.20" {
		t.Fatal("IPv4 mapping")
	}
	p, err := newLocalCertificate(route.Destination, nil, time.Now().Add(-400*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	s.https.entries[route.id()] = p
	c := certificateConn{nil, &net.TCPAddr{IP: route.Source.AsSlice()}, &net.TCPAddr{IP: route.Destination.AsSlice()}}
	fallback := new(tls.Certificate)
	got, _ := s.managementTLS(fallback).GetCertificate(&tls.ClientHelloInfo{Conn: c})
	if got != fallback {
		t.Fatal("expired pair used")
	}
	if err = os.WriteFile(s.https.path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	s.https.init(dir)
	if s.https.entries != nil {
		t.Fatal("unreadable store should not be overwritten")
	}
}
