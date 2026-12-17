package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
)

func testInternalArchive(t *testing.T, d device, c candidate, fetch downloadFunc) (*fullArchive, error) {
	t.Helper()
	dir, err := os.Open(d.file("."))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	part, err := d.partial(dir, false, c.meta.Full, 0)
	if err != nil {
		t.Fatal(err)
	}
	return d.fetchFullArchive(context.Background(), c, true, dir, part, false, fetch)
}

func deltaFixture(t *testing.T) (device, candidate, []byte) {
	t.Helper()
	d := newTestDevice(t)
	m, data := fullFixture(t)
	m.Version = handoffVersion
	old := []byte("supported source")
	if err := os.WriteFile(d.handoffSource(), old, 0755); err != nil {
		t.Fatal(err)
	}
	m.From = []string{digest(old)}
	delta := &deltaManifest{From: m.From}
	var body bytes.Buffer
	z := zip.NewWriter(&body)
	for i, f := range m.Full.Files {
		if f.Path == "plate/plate-engine" || f.Path == "bin/ncc" || f.Path == "vpn/bin/tailscale" {
			path := d.fullDestinations(f.Path, unitDir)[0].path
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data[f.Path], 0700); err != nil {
				t.Fatal(err)
			}
			delta.Reuse = append(delta.Reuse, i)
			continue
		}
		e, err := z.Create(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Write(data[f.Path]); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	delta.Size, delta.SHA = int64(body.Len()), digest(body.Bytes())
	m.Full.AssetSize = delta.Size + 100
	m.Full.Delta = delta
	return d, candidate{Version: m.Version, meta: m, fullURL: fullName, deltaURL: deltaName}, body.Bytes()
}

func TestSignedHandoffAndLocalReuse(t *testing.T) {
	d, c, data := deltaFixture(t)
	m := c.meta
	m.Handoff, m.Full = m.Full, nil
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(m manifest) (manifest, error) {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		var old struct{ Full, BridgeFull, Plate json.RawMessage }
		if err := json.Unmarshal(raw, &old); err != nil || old.Full != nil || old.BridgeFull != nil || old.Plate != nil {
			t.Fatal("unexpected legacy full mode")
		}
		return verifyManifest(raw, ed25519.Sign(key, raw), pub)
	}
	c.meta, err = verify(m)
	if err != nil || c.meta.Full == nil {
		t.Fatal(err)
	}
	for _, indices := range [][]int{{-1}, {999}, {1, 1}, nil} {
		bad := *m.Handoff
		delta := *bad.Delta
		delta.Reuse = indices
		bad.Delta = &delta
		badM := m
		badM.Handoff = &bad
		if _, err := verify(badM); err == nil {
			t.Fatal("accepted invalid reuse index")
		}
	}
	bad := m
	bad.Version = "0.9.4"
	if _, err := verify(bad); err == nil {
		t.Fatal("unexpected bridge version")
	}
	choice := d.selectArchive(c, d.handoffSource())
	if choice.fullURL != deltaName || choice.Size != int64(len(data)) || c.meta.Full.usingDelta {
		t.Fatal("invalid archive choice")
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	files, err := d.verifyArchive(reader, choice.meta.Full, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range choice.meta.Full.Delta.Reuse {
		spec := choice.meta.Full.Files[i]
		for _, dest := range d.fullDestinations(spec.Path, unitDir) {
			if err := d.installMember(dest, files[spec.Path], spec, "", false); err != nil || !matchesDestination(dest, spec) {
				t.Fatal(spec.Path, err)
			}
		}
	}
	if err := os.WriteFile(d.platePath("plate-engine"), []byte("corrupt"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := d.verifyArchive(reader, choice.meta.Full, nil); err == nil {
		t.Fatal("accepted changed base")
	}
	if d.selectArchive(c, d.handoffSource()).fullURL != fullName {
		t.Fatal("failed to fall back to full ZIP")
	}
}

func TestFullOnlySourceAndMissingDelta(t *testing.T) {
	d, c, _ := deltaFixture(t)
	updater := d.handoffSource()
	previous := d.file("previous.ncc")
	old := []byte("earlier application")
	c.meta.From = append(c.meta.From, digest(old))
	if err := os.WriteFile(previous, old, 0700); err != nil {
		t.Fatal(err)
	}
	// Even an identical deployment and a delta-capable updater do not
	// authorize a delta for this application.
	if d.handoffSource() != previous || !validFullManifest(c.meta) {
		t.Fatal("lost legacy source")
	}
	checkFull := func(c candidate, source string) {
		t.Helper()
		choice := d.selectArchive(c, source)
		if choice.fullURL != fullName || choice.Size != c.meta.Full.AssetSize || choice.meta.Full.usingDelta {
			t.Fatal("full fallback required")
		}
	}
	checkFull(c, d.handoffSource())
	c.deltaURL = ""
	checkFull(c, updater)
	delta := c.meta.Full.Delta
	for _, hashes := range [][]string{nil, {digest([]byte("unknown"))}, {delta.From[0], delta.From[0]}} {
		bad := *delta
		bad.From = hashes
		c.meta.Full.Delta = &bad
		if validFullManifest(c.meta) {
			t.Fatal("invalid delta source list accepted")
		}
	}
	c.meta.Full.Delta = nil
	if !validFullManifest(c.meta) {
		t.Fatal("full-only payload rejected")
	}
	checkFull(c, updater)
}

type rangeTransport func(*http.Request) (*http.Response, error)

func (r rangeTransport) RoundTrip(q *http.Request) (*http.Response, error) { return r(q) }

func TestArchiveResumeAndRangeValidation(t *testing.T) {
	for _, status := range []int{206, 200, 416, 503} {
		for _, wrong := range []bool{false, true} {
			d, c, data := deltaFixture(t)
			c = d.selectArchive(c, d.handoffSource())
			c.fullURL = "https://github.com/example/test/releases/download/v0.9.3/" + deltaName
			synctest.Test(t, func(t *testing.T) {
				var offsets []int64
				client := &http.Client{Transport: rangeTransport(func(req *http.Request) (*http.Response, error) {
					if req.Header.Get("Range") != "bytes=27-" {
						t.Fatal("missing offset")
					}
					r := &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(data[27:])), Header: http.Header{}}
					start := 27
					if wrong {
						start++
					}
					r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
					return r, nil
				})}
				fetch := func(ctx context.Context, _ bool, url string, limit int64, out io.Writer) error {
					off := ctx.Value(offsetKey{}).(int64)
					offsets = append(offsets, off)
					if len(offsets) == 1 {
						if _, err := out.Write(data[:27]); err != nil {
							t.Fatal(err)
						}
						return io.ErrUnexpectedEOF
					}
					if off == 0 {
						_, err := out.Write(data)
						return err
					}
					return downloadRange(ctx, client, url, limit, off, out)
				}
				z, err := testInternalArchive(t, d, c, fetch)
				if status == 503 || status == 206 && wrong {
					if !errors.Is(err, errArchiveTransfer) || z != nil {
						t.Fatalf("bad response accepted %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer z.Close()
				want := []int64{0, 27}
				if status != 206 {
					want = append(want, 0)
				}
				if !slices.Equal(offsets, want) {
					t.Fatalf("offsets %v", offsets)
				}
				if _, err := d.verifyArchive(z.Reader, c.meta.Full, nil); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestPartialAfterWorkerRestart(t *testing.T) {
	for _, card := range []bool{false, true} {
		for _, badPrefix := range []bool{false, true} {
			d, c, data := deltaFixture(t)
			c = d.selectArchive(c, d.handoffSource())
			directory := d.file(".")
			if card {
				directory = t.TempDir()
			}
			run := func(dev device, fetch downloadFunc) (*fullArchive, error) {
				dir, err := os.Open(directory)
				if err != nil {
					t.Fatal(err)
				}
				defer dir.Close()
				f, err := dev.partial(dir, card, c.meta.Full, 0)
				if err != nil {
					t.Fatal(err)
				}
				return dev.fetchFullArchive(context.Background(), c, true, dir, f, card, fetch)
			}
			synctest.Test(t, func(t *testing.T) {
				count := 0
				z, err := run(d, func(ctx context.Context, _ bool, _ string, _ int64, out io.Writer) error {
					count++
					if count == 1 {
						prefix := bytes.Clone(data[:123])
						if badPrefix {
							prefix[0] ^= 1
						}
						if _, err := out.Write(prefix); err != nil {
							t.Fatal(err)
						}
					}
					return io.ErrUnexpectedEOF
				})
				if z != nil || !errors.Is(err, errArchiveTransfer) || count != 5 {
					t.Fatal(err, count)
				}
			})
			if _, err := os.Stat(d.partialPath(card)); err != nil {
				t.Fatal("resume metadata missing", err)
			}
			restarted := device{base: d.base}
			z, err := run(restarted, func(ctx context.Context, _ bool, _ string, _ int64, out io.Writer) error {
				if ctx.Value(offsetKey{}) != int64(123) {
					t.Fatal("lost resume offset")
				}
				_, err := out.Write(data[123:])
				return err
			})
			if badPrefix {
				if z != nil || !errors.Is(err, errArchiveIntegrity) {
					t.Fatal("corrupt partial accepted", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				z.Close()
			}
			if _, err := os.Stat(d.partialPath(card)); !os.IsNotExist(err) {
				t.Fatal("stale resume marker")
			}
			if files, _ := filepath.Glob(filepath.Join(directory, ".np1cc-update-*.part")); len(files) != 0 {
				t.Fatal("stale partial")
			}
		}
	}
}

func TestPartialIdentityAndSpace(t *testing.T) {
	d, c, data := deltaFixture(t)
	c = d.selectArchive(c, d.handoffSource())
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if _, err := d.partial(dir, true, c.meta.Full, 1<<60); err == nil {
		t.Fatal("insufficient space accepted")
	}
	f, err := d.partial(dir, true, c.meta.Full, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data[:30]); err != nil {
		t.Fatal(err)
	}
	f.Close()
	c.meta.Full.AssetSHA = digest([]byte("different release"))
	next, err := d.partial(dir, true, c.meta.Full, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if st, err := next.Stat(); err != nil || st.Size() != 0 || next.Name() == f.Name() {
		t.Fatal("stale partial retained")
	}
	if _, err := os.Stat(filepath.Join(dir.Name(), f.Name())); !os.IsNotExist(err) {
		t.Fatal("orphan partial")
	}
}

func TestRecoverInterruptedHandoff(t *testing.T) {
	for _, previous := range []bool{false, true} {
		t.Run(fmt.Sprintf("previous=%t", previous), func(t *testing.T) {
			testRecoverInterruptedHandoff(t, previous)
		})
	}
}

func testRecoverInterruptedHandoff(t *testing.T, previous bool) {
	d, c, _ := deltaFixture(t)
	units := t.TempDir()
	fake := t.TempDir()
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(fake, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	updater := d.handoffSource()
	prev := []byte("old verified updater")
	if err := os.WriteFile(updater, prev, 0755); err != nil {
		t.Fatal(err)
	}
	app, version := prev, "0.9.1"
	if previous {
		app, version = []byte("separate previous application"), "0.8.7"
		if err := os.WriteFile(d.file("previous.ncc"), app, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := durableJSON(d.file("state.json"), state{Current: handoffVersion, Highest: handoffVersion, Settings: settings{Mode: modeCheck, Allow4G: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.saveBackupForVersion(c.meta, d.handoffSource(), units, nil, version); err != nil {
		t.Fatal(err)
	}
	for _, dest := range []string{updater, d.binary()} {
		if err := durableFile(dest, 0755, func(w io.Writer) error { _, err := w.Write([]byte("interrupted")); return err }); err != nil {
			t.Fatal(err)
		}
	}
	restarted := device{base: d.base}
	if err := restarted.restoreFull(context.Background(), units, false); err != nil {
		t.Fatal(err)
	}
	var s state
	if err := readJSON(d.file("state.json"), &s); err != nil || s.Current != version || s.Highest != version || !s.Settings.Allow4G || s.Result != "recovered" {
		t.Fatal(err, s)
	}
	for p, want := range map[string][]byte{updater: prev, d.binary(): app} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0755 || !fileMatches(p, digest(want), maxBinary) {
			t.Fatal("binary rollback failed")
		}
	}
}

func TestInterruptedTransferResumesOnlyOnNewBoot(t *testing.T) {
	s := state{ApplyBoot: "before", Result: "applying", Latest: &candidate{Version: "0.9.5"}, Current: "0.9.4"}
	if interruptedTransfer(s, "before") != "" || interruptedTransfer(s, "after") != "0.9.5" {
		t.Fatal("boot resume")
	}
	for _, result := range []string{"updated", "recovered", "error", "cancelled"} {
		s.Result = result
		if interruptedTransfer(s, "after") != "" {
			t.Fatal("repeated a completed or failed update")
		}
	}
	d := newTestDevice(t)
	previous := state{Current: "0.9.2", Highest: "0.9.2"}
	if !d.handoffReady(previous, handoffVersion) {
		t.Fatal("lost handoff after legacy commit")
	}
	if err := durableJSON(d.file("transaction.json"), transaction{}); err != nil {
		t.Fatal(err)
	}
	if d.handoffReady(previous, handoffVersion) {
		t.Fatal("overlapped legacy transaction")
	}
}
