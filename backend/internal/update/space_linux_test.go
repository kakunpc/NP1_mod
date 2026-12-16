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
	"testing/synctest"
	"time"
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
	if f, err := openSDDirectory(dir); err == nil {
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
				f, err := d.partial(root, true, item.meta.Full, 0)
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
			var z *fullArchive
			var err error
			if tmp != nil {
				z, err = d.fetchFullArchive(context.Background(), item, true, root, tmp, true, fetch)
			} else {
				z, err = testInternalArchive(t, d, item, fetch)
			}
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

func TestFullArchiveTransferDeadline(t *testing.T) {
	var payload bytes.Buffer
	z := zip.NewWriter(&payload)
	w, err := z.Create("example")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	data := payload.Bytes()
	item := candidate{meta: manifest{Full: &fullManifest{AssetSize: int64(len(data)), AssetSHA: digest(data)}}}
	for _, tc := range []struct {
		name, kind, message string
		minutes             int
	}{
		{"slow but active", "", "", 16},
		{"stalled", "download-idle", "2分間", 3},
		{"over budget", "download-timeout", "60分", 61},
		{"connection error", "download", "通信状態", 0},
		{"bad hash", "archive-integrity", "ハッシュ", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDevice(t)
			path := filepath.Join(t.TempDir(), "failure")
			synctest.Test(t, func(t *testing.T) {
				fetch := func(ctx context.Context, _ bool, _ string, _ int64, out io.Writer) error {
					if tc.kind == "download" {
						return io.ErrUnexpectedEOF
					}
					if tc.kind == "archive-integrity" {
						_, err := out.Write(make([]byte, len(data)))
						return err
					}
					for i := 0; i < tc.minutes; i++ {
						time.Sleep(time.Minute)
						if ctx.Err() != nil {
							return ctx.Err()
						}
						if tc.kind != "download-idle" {
							if _, err := out.Write(data[i : i+1]); err != nil {
								return err
							}
						}
					}
					_, err := out.Write(data[tc.minutes:])
					return err
				}
				got, err := testInternalArchive(t, d, item, fetch)
				if tc.kind == "" {
					if err != nil {
						t.Fatal(err)
					}
					got.Close()
					return
				}
				if got != nil || err == nil {
					t.Fatal("failed transfer accepted")
				}
				recordSpaceFailure(path, "1.2.3", false, archiveFailure(err, false))
				e := readSpaceFailure(path, "1.2.3", false)
				if e == nil || e.Kind != tc.kind || !strings.Contains(e.Error(), tc.message) {
					t.Fatalf("report: %+v cause: %v", e, err)
				}
				if _, err := os.Stat(d.file("candidate-full.zip")); !os.IsNotExist(err) {
					t.Fatal("left partial download")
				}
			})
		})
	}
}
