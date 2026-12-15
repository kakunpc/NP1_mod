package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func plateFixture(t *testing.T) (device, *plateManifest, []byte) {
	t.Helper()
	d := newTestDevice(t)
	if err := os.MkdirAll(d.platePath("models/notices"), 0755); err != nil {
		t.Fatal(err)
	}
	p := &plateManifest{Requires: map[string]string{"models/detector.tflite": digest([]byte("existing detector"))}}
	if err := os.WriteFile(d.platePath("models/detector.tflite"), []byte("existing detector"), 0644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, name := range []string{"models/plate-model.json", "models/ocr-r5.tflite", "plate-engine"} {
		data := []byte("fixture for " + name)
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(data); err != nil {
			t.Fatal(err)
		}
		p.Files = append(p.Files, plateFile{Path: name, Size: int64(len(data)), SHA: digest(data)})
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	p.AssetSHA, p.AssetSize = digest(archive.Bytes()), int64(archive.Len())
	return d, p, archive.Bytes()
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func TestPlateUpdateManifestAndArchive(t *testing.T) {
	d, p, archive := plateFixture(t)
	key, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m := testManifest()
	m.Schema, m.MinUpdater, m.Plate = 2, 2, p
	check := func(want bool) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifyManifest(raw, ed25519.Sign(private, raw), key); (err == nil) != want {
			t.Fatalf("manifest verification: got %v, want acceptance %v", err, want)
		}
	}
	check(true)
	m.Schema = 1
	check(false)
	m.Schema = 2
	oldPath := p.Files[1].Path
	for _, name := range []string{"../ncc", "models/detector.tflite", p.Files[0].Path} {
		p.Files[1].Path = name
		check(false)
	}
	p.Files[1].Path = oldPath

	fetch := func(_ context.Context, wifi bool, url string, size int64, out io.Writer) error {
		if !wifi || url != "plate" || size != p.AssetSize {
			t.Fatal("plate download lost its network constraints")
		}
		_, err := out.Write(archive)
		return err
	}
	if err := d.stagePlate(context.Background(), fetch, true, candidate{meta: m, plateURL: "plate"}); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := extractPlate(d.file("candidate-plate.zip"), stage, p); err != nil {
		t.Fatal(err)
	}
	if err := d.switchPlate(context.Background(), m, false, stage); err != nil {
		t.Fatal(err)
	}
	for _, file := range p.Files {
		if actual, err := fileHash(d.platePath(file.Path), file.Size); err != nil || actual != file.SHA {
			t.Fatalf("plate update did not install %s: %v", file.Path, err)
		}
	}
	p.Files[1].SHA = digest([]byte("corrupt"))
	if err := extractPlate(d.file("candidate-plate.zip"), t.TempDir(), p); err == nil {
		t.Fatal("accepted an archive entry with the wrong signed hash")
	}
}

func TestInterruptedPlateUpdateRestoresInstalledFiles(t *testing.T) {
	d, p, _ := plateFixture(t)
	backup := d.file("previous-plate")
	if err := os.MkdirAll(filepath.Join(backup, "models"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	old := []byte("previous")
	new := []byte("partial update")
	write(d.file("previous.ncc"), old)
	write(d.binary(), new)
	write(filepath.Join(backup, p.Files[0].Path), old)
	write(d.platePath(p.Files[0].Path), new)
	write(d.platePath(p.Files[1].Path), new)
	txn := transaction{PreviousSHA: digest(old), CandidateSHA: digest(new), Plate: &plateTransaction{
		Previous: map[string]plateBackup{p.Files[0].Path: {SHA: digest(old), Mode: 0644}, p.Files[1].Path: {}},
	}}
	if err := durableJSON(d.file("transaction.json"), txn); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := d.recover(context.Background(), false); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{d.binary(), d.platePath(p.Files[0].Path)} {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, old) {
			t.Fatalf("previous file not restored: %v", err)
		}
	}
	if _, err := os.Lstat(d.platePath(p.Files[1].Path)); !os.IsNotExist(err) {
		t.Fatalf("file introduced by interrupted update still present: %v", err)
	}
	if err := d.checkPlateRequirements(p); err != nil {
		t.Fatal("existing detector changed:", err)
	}
}
