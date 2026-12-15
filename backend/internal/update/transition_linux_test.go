package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSignedSuccessorKey(t *testing.T) {
	m, _ := fullFixture(t)
	currentPublic, current, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nextPublic, next, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m.Full.Transition = &fullTransition{Key: &keyTransition{
		Next:  hex.EncodeToString(nextPublic),
		Proof: hex.EncodeToString(ed25519.Sign(next, keyTransitionMessage(m.Version, currentPublic, nextPublic))),
	}}
	verify := func() error {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		_, err = verifyManifest(raw, ed25519.Sign(current, raw), currentPublic)
		return err
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	m.Version = "0.8.8"
	if err := verify(); err == nil {
		t.Fatal("accepted a key proof for a different release")
	}
}

func TestFullManifestDoesNotIgnoreUnknownMigrationFields(t *testing.T) {
	fixtures := []string{`{"transition":{"unitActivation":true}}`, `{"laterFormat":true}`}
	for _, raw := range fixtures {
		var m fullManifest
		if json.Unmarshal([]byte(raw), &m) == nil {
			t.Fatalf("accepted unknown full-update requirement %s", raw)
		}
	}
}

func TestMigrationAndKeyAreRestoredTogether(t *testing.T) {
	d := newTestDevice(t)
	config := filepath.Join(d.base, "config")
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	backup := d.file("full-backup")
	if err := os.Mkdir(backup, 0700); err != nil {
		t.Fatal(err)
	}
	oldConfig := []byte(`{"schemaVersion":1,"oldSetting":true,"unrelated":9007199254740993}`)
	oldKey := []byte(digest([]byte("old key")) + "\n")
	configure := filepath.Join(config, "config.json")
	for name, data := range map[string][]byte{configure: oldConfig, d.file("public.key"): oldKey} {
		if err := os.WriteFile(name, data, 0640); err != nil {
			t.Fatal(err)
		}
	}
	if err := durableJSON(filepath.Join(backup, "state.json"), state{Settings: settings{Mode: modeCheck}}); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(t.TempDir(), "systemctl")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(fake)+":"+os.Getenv("PATH"))
	plan := &fullTransition{Data: []dataTransition{{Path: "config/config.json", From: 1, To: 2, Operations: []dataOperation{
		{Kind: "rename", Field: "oldSetting", To: "newSetting"},
		{Kind: "default", Field: "additional", Value: json.RawMessage(`false`)},
	}}}, Key: &keyTransition{Next: digest([]byte("new key"))}}
	txn := fullTransaction{Version: "0.8.8", Candidate: digest([]byte("candidate"))}
	if err := d.applyTransition(context.Background(), "", plan, &txn); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(configure)
	if err != nil || !bytes.Contains(updated, []byte(`"schemaVersion": 2`)) || !bytes.Contains(updated, []byte(`"unrelated": 9007199254740993`)) {
		t.Fatalf("migration did not preserve unrelated data: %s %v", updated, err)
	}
	if err := d.restoreFull(context.Background(), t.TempDir(), false); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]byte{configure: oldConfig, d.file("public.key"): oldKey} {
		got, err := os.ReadFile(name)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("rollback did not restore %s: %v", name, err)
		}
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != 0640 {
			t.Fatalf("rollback did not restore access mode: %v", err)
		}
	}
}

func TestDataMigrationRejectsUnscopedPathsAndCollisions(t *testing.T) {
	for _, name := range []string{"config/../updates/public.key", "state/x/../../config/a.json", "private/led/config.json", "/etc/systemd/system/a.json"} {
		if managedDataPath(name) {
			t.Fatalf("accepted non-owned migration target %s", name)
		}
	}
	plan := dataTransition{From: 1, To: 2, Operations: []dataOperation{{Kind: "rename", Field: "a", To: "b"}}}
	if _, err := migrateJSON([]byte(`{"schemaVersion":1,"a":1,"b":2}`), plan); err == nil {
		t.Fatal("existing setting overwritten")
	}
	if _, err := migrateJSON([]byte(`{"schemaVersion":3,"a":1}`), plan); err == nil {
		t.Fatal("unexpected schema migrated")
	}
}

func TestCandidateVersionedDataConverter(t *testing.T) {
	var out bytes.Buffer
	if err := ConvertData("json-version-v1", 0, 1, strings.NewReader(`{"enabled":true}`), &out); err != nil ||
		!strings.Contains(out.String(), `"schemaVersion": 1`) {
		t.Fatalf("conversion: %s, %v", out.String(), err)
	}
	if err := ConvertData("missing", 0, 1, strings.NewReader(`{}`), &out); err == nil {
		t.Fatal("unknown converter accepted")
	}
}

func TestRecorderUpdateWaitsForAnotherBoot(t *testing.T) {
	d := newTestDevice(t)
	m, _ := fullFixture(t)
	active := []string{"np1-control.service", "np1-control-update.service", "np1-control-native.service"}
	if err := d.queueFullForBoot(candidate{Version: m.Version}, active); err != nil {
		t.Fatal(err)
	}
	if err := d.bootFull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.file(fullBootPlan)); err != nil {
		t.Fatal("same-boot recovery unexpectedly consumed the update")
	}
	if !validBootUnits(active) || validBootUnits(append(active, "app-@DriveRec.service")) {
		t.Fatal("unexpected scope for boot-time service verification")
	}
}
