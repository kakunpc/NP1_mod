package update

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSpaceReusesOnlyMatchingDestinations(t *testing.T) {
	d := newTestDevice(t)
	image := []byte("test-image")
	f := fullFile{Path: "bin/ncc", Size: int64(len(image)), SHA: digest(image)}
	m := &fullManifest{Files: []fullFile{f}}
	if n := d.installBytes(m); n != updateReserve+2*f.Size {
		t.Fatal(n)
	}
	for i, dest := range d.fullDestinations(f.Path, unitDir) {
		if err := os.WriteFile(dest.path, image, dest.mode); err != nil {
			t.Fatal(err)
		}
		if n := d.installBytes(m); n != updateReserve+int64(1-i)*f.Size {
			t.Fatal(n)
		}
	}
	if err := os.Chmod(d.binary(), 0600); err != nil {
		t.Fatal(err)
	}
	if n := d.installBytes(m); n != updateReserve+f.Size {
		t.Fatal(n)
	}
	if err := os.Chmod(d.binary(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.binary(), []byte("other-data"), 0755); err != nil {
		t.Fatal(err)
	}
	if n := d.installBytes(m); n != updateReserve+f.Size {
		t.Fatal(n)
	}
}

func TestSpaceFailureIsScopedToOneUpdate(t *testing.T) {
	if requireSpace(100, 100) != nil {
		t.Fatal("exact fit rejected")
	}
	err := requireSpace(80<<20, 64<<20)
	if err == nil || !strings.Contains(err.Error(), "必要 80 MiB、空き 64 MiB、不足 16 MiB") {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "failure")
	recordSpaceFailure(path, "1.2.3", true, err)
	if e := readSpaceFailure(path, "1.2.3", true); e == nil || e.Error() != err.Error() {
		t.Fatal(e)
	}
	if readSpaceFailure(path, "1.2.4", true) != nil || readSpaceFailure(path, "1.2.3", false) != nil {
		t.Fatal("failure leaked to another attempt")
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if readSpaceFailure(path, "1.2.3", true) != nil {
		t.Fatal("bad report accepted")
	}
}

func TestSpaceFailureDuringArchiveWrite(t *testing.T) {
	for _, tc := range []struct {
		sd    bool
		cause error
		want  string
	}{
		{true, syscall.ENOSPC, "SDカードの空き容量"},
		{false, syscall.ENOSPC, "内部ストレージの空き容量"},
		{true, syscall.EIO, "通信と保存先"},
	} {
		path := filepath.Join(t.TempDir(), "result")
		recordSpaceFailure(path, "1.0.0", false, archiveFailure(tc.cause, tc.sd))
		got := readSpaceFailure(path, "1.0.0", false)
		if got == nil || !strings.Contains(got.Error(), tc.want) {
			t.Fatal(got)
		}
	}
}

func TestSDArchiveStaysOnCardAndVerifiesContents(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "recording")
	if err := os.WriteFile(marker, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if f, err := openSDArchive(dir, 10); err == nil {
		f.Close()
		t.Fatal("ordinary directory was treated as an SD mount")
	}
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	member, err := w.Create("bin/ncc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = member.Write([]byte("example")); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	d := newTestDevice(t)
	item := candidate{meta: manifest{Full: &fullManifest{AssetSize: int64(b.Len()), AssetSHA: digest(b.Bytes())}}}
	for _, mode := range []string{"success", "corrupt", "interrupted", "internal"} {
		t.Run(mode, func(t *testing.T) {
			var tmp *os.File
			if mode != "internal" {
				f, err := temporaryArchive(int(root.Fd()))
				if err != nil {
					t.Fatal(err)
				}
				tmp = f
			}
			fetch := func(_ context.Context, _ bool, _ string, _ int64, out io.Writer) error {
				if mode == "interrupted" {
					return errors.New("interrupted")
				}
				payload := bytes.Clone(b.Bytes())
				if mode == "corrupt" {
					payload[0] ^= 1
				}
				_, err := out.Write(payload)
				return err
			}
			z, err := d.fetchFullArchive(context.Background(), item, true, tmp, fetch)
			if mode == "corrupt" || mode == "interrupted" {
				if err == nil {
					t.Fatal("invalid download accepted")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if z.onSD != (mode != "internal") || len(z.File) != 1 {
					t.Fatal("wrong archive")
				}
				if err = writeFullMember(io.Discard, z.File[0], fullFile{Size: 7, SHA: digest([]byte("example"))}); err != nil {
					t.Fatal(err)
				}
				if err = z.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tmp != nil {
				if _, err := tmp.Stat(); err == nil {
					t.Fatal("SD file still open")
				}
				if _, err := os.Stat(d.file("candidate-full.zip")); !os.IsNotExist(err) {
					t.Fatal("unexpected internal copy")
				}
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
			if data, err := os.ReadFile(marker); err != nil || string(data) != "unchanged" {
				t.Fatal("recording modified")
			}
		})
	}
}

func TestCleanupAfterVerifiedFullUpdate(t *testing.T) {
	d := newTestDevice(t)
	for _, name := range []string{"previous.ncc", "candidate-full.zip", "state.json", "public.key", "repository"} {
		if err := os.WriteFile(d.file(name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(d.file("full-backup"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := d.commitFull(); err == nil {
		t.Fatal("unexpected missing marker")
	}
	if _, err := os.Stat(d.file("previous.ncc")); err != nil {
		t.Fatal("premature cleanup")
	}
	if err := os.WriteFile(d.file(fullMarker), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.commitFull(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"previous.ncc", "candidate-full.zip", fullMarker, "full-backup"} {
		if _, err := os.Stat(d.file(name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
	for _, name := range []string{"state.json", "public.key", "repository"} {
		if b, err := os.ReadFile(d.file(name)); err != nil || string(b) != name {
			t.Fatal(name, err)
		}
	}
}
