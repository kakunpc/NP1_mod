package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fullFixture(t *testing.T) (manifest, map[string][]byte) {
	t.Helper()
	m := testManifest()
	data := map[string][]byte{
		"bin/ncc":                              []byte("new executable"),
		"experimental/libncc-driverec-hook.so": []byte("recording hook"),
		"experimental/ncc-recorder-injector":   []byte("recording helper"),
		"vpn/bin/tailscale":                    []byte("tailscale"),
		"vpn/bin/tailscaled":                   []byte("tailscaled"),
		"plate/plate-engine":                   []byte("plate engine"),
		"plate/libonnxruntime.so.1.30.0":       []byte("runtime"),
		"plate/models/plate-model.json":        []byte("{}"),
		"tools/verify.sh":                      []byte("#!/bin/sh\n"),
		"tools/update-install.sh":              []byte("#!/bin/sh\n"),
	}
	for _, unit := range fullUnits {
		data["systemd/"+unit] = []byte("[Service]\n")
	}
	detector := digest([]byte("installed detector"))
	data["plate/models/model-manifest.json"] = []byte(`{"files":{"detector.tflite":"` + detector + `"}}`)
	m.BinarySHA = digest(data["bin/ncc"])
	m.Hook, m.Injector = digest(data["experimental/libncc-driverec-hook.so"]), digest(data["experimental/ncc-recorder-injector"])
	m.Full = &fullManifest{AssetSHA: digest([]byte("package")), AssetSize: 50, Detector: detector}
	for path, payload := range data {
		m.Full.Files = append(m.Full.Files, fullFile{Path: path, Size: int64(len(payload)), SHA: digest(payload)})
	}
	return m, data
}

func TestFullManifestUsesLegacyEnvelopeAndValidatesContents(t *testing.T) {
	m, data := fullFixture(t)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifyManifest(raw, ed25519.Sign(key, raw), pub)
	if err != nil || verified.Schema != 1 || verified.MinUpdater != 1 || verified.Full == nil {
		t.Fatalf("full update must be signed with the legacy-readable envelope: %v", err)
	}
	for _, disallowed := range []string{"tools/../private", "systemd/app-@DriveRec.service", "state/recordings.json", "../../etc/passwd"} {
		if fullPathAllowed(disallowed) {
			t.Fatalf("accepted non-owner update destination %s", disallowed)
		}
	}
	if !m.Full.retainsDetector() {
		t.Fatal("expected the detector to be reused from the installed package")
	}
	withDetector := m
	full := *m.Full
	full.Files = append(append([]fullFile(nil), m.Full.Files...), fullFile{Path: retainedDetector, Size: 18, SHA: m.Full.Detector})
	withDetector.Full = &full
	if !validFullManifest(withDetector) || full.retainsDetector() {
		t.Fatal("a signed replacement detector should be installable")
	}
	full.Files[len(full.Files)-1].SHA = digest([]byte("different detector"))
	if validFullManifest(withDetector) {
		t.Fatal("accepted a detector that does not match the signed model contract")
	}
	var packed bytes.Buffer
	writer := zip.NewWriter(&packed)
	for name, payload := range data {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(packed.Bytes()), int64(packed.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fullMembers(z, m.Full); err != nil {
		t.Fatal(err)
	}
	m.Full.Files[0].SHA = digest([]byte("different"))
	if _, err := fullMembers(z, m.Full); err == nil {
		t.Fatal("accepted corrupt signed file content")
	}
}

func TestFullRecoveryRestoresBinaryUpdaterAndUnit(t *testing.T) {
	d := newTestDevice(t)
	units := t.TempDir()
	fake := filepath.Join(t.TempDir(), "systemctl")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nif test \"$1\" = show; then echo inactive; fi\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(fake)+":"+os.Getenv("PATH"))
	m, _ := fullFixture(t)
	current := d.binary()
	updater := filepath.Join(d.base, "bin/ncc-updater")
	unit := filepath.Join(units, "np1-control.service")
	previous := d.file("previous.ncc")
	files := map[string]string{current: "bridge", previous: "original application", updater: "original updater", unit: "original unit"}
	for name, value := range files {
		if err := os.WriteFile(name, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := durableJSON(d.file("state.json"), state{Settings: settings{Mode: modeCheck}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.saveFullBackup(context.Background(), m, previous, units); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{current, updater, unit, d.platePath("plate-engine")} {
		if err := durableFile(name, 0644, func(w io.Writer) error { _, err := w.Write([]byte("interrupted")); return err }); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.restoreFull(context.Background(), units, false); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{current: files[previous], updater: files[updater], unit: files[unit]} {
		if got, err := os.ReadFile(name); err != nil || string(got) != want {
			t.Fatalf("previous file not restored: %s %v", name, err)
		}
	}
	if _, err := os.Lstat(d.platePath("plate-engine")); !os.IsNotExist(err) {
		t.Fatal("new file still present after recovery")
	}
}

func TestFullUnitKeepsOwnerServiceIdentity(t *testing.T) {
	standard := []byte("[Service]\nUser=ncc\nGroup=ncc\nExecStart=/run/np1-control/ncc --mode server\nAmbientCapabilities=CAP_NET_BIND_SERVICE\nCapabilityBoundingSet=CAP_NET_BIND_SERVICE\n")
	owner := string(fullUnitContents(standard, "np1-control.service", "61001", true))
	if !strings.Contains(owner, "/tools/run-owner-web.py 61001") || !strings.Contains(owner, "User=root\nGroup=root") || strings.Contains(owner, "AmbientCapabilities=") {
		t.Fatalf("owner Web unit identity changed: %s", owner)
	}
	if got := fullUnitContents(standard, "np1-control.service", "61001", false); !bytes.Equal(got, standard) {
		t.Fatalf("standard Web unit changed: %s", got)
	}
}
