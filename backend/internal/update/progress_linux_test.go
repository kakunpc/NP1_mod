package update

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProgressRateETAAndStageReset(t *testing.T) {
	var samples []Progress
	ctx := withProgress(context.Background(), "1.1.0", func(p Progress) { samples = append(samples, p) })
	tr := job(ctx)
	now := time.Unix(1000, 0)
	tr.start = now
	tr.now = func() time.Time { return now }
	var out bytes.Buffer
	writer := tr.download(&out, "archive", 1000, "sd")
	send := func(n int) {
		if _, err := writer.Write(make([]byte, n)); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Millisecond * 500)
	send(50)
	if len(samples) != 1 {
		t.Fatal("published inside throttle window")
	}
	now = now.Add(time.Millisecond * 500)
	send(50)
	if tr.last.Remaining != 0 {
		t.Fatal("ETA reported before warmup")
	}
	now = now.Add(time.Second)
	send(100)
	p := tr.last
	if p.Done != 200 || p.Total != 1000 || p.Rate != 100 || p.Remaining != 8 || p.Stage != "archive" || p.Storage != "sd" || p.Elapsed != 2 {
		t.Fatal(p)
	}
	if stale := p.current(now.Add(11 * time.Second)); stale.Rate != 0 || stale.Remaining != 0 || stale.Elapsed != 13 || stale.Done != 200 {
		t.Fatal(stale)
	}
	if p.Rate != 100 {
		t.Fatal("reader modified live progress")
	}
	send(800)
	if tr.last.Done != 1000 || tr.last.Remaining != 0 || out.Len() != 1000 {
		t.Fatal(tr.last)
	}
	tr.begin("installing", "files", 5, "")
	if tr.last.Done != 0 || tr.last.Rate != 0 || tr.last.Storage != "" || tr.last.Elapsed != 2 {
		t.Fatal(tr.last)
	}
	now = now.Add(2 * time.Second)
	tr.count(2)
	if tr.last.Remaining != 3 || tr.last.Rate != 0 {
		t.Fatal(tr.last)
	}
	tr.stage("health")
	if tr.last.Unit != "" || tr.last.Total != 0 || tr.last.Remaining != 0 {
		t.Fatal(tr.last)
	}
}

func TestProgressSnapshotAfterReconnect(t *testing.T) {
	f := filepath.Join(t.TempDir(), "progress.json")
	now := time.Now()
	p := Progress{Version: "1.1.0", Stage: "archive", Total: 50, Done: 20, Sampled: now, Rate: 10, Remaining: 3}
	if err := durableJSON(f, p); err != nil {
		t.Fatal(err)
	}
	if got := readProgress(f, p.Version, now); got == nil || got.Done != 20 || got.Remaining != 3 {
		t.Fatal(got)
	}
	if readProgress(f, "1.0.0", now) != nil {
		t.Fatal("stale version was reused")
	}
	if err := os.WriteFile(f, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if readProgress(f, p.Version, now) != nil {
		t.Fatal("malformed file was accepted")
	}
	d := daemon{dev: newTestDevice(t), phase: "downloading", progress: &p}
	if got := d.statusLocked().Progress; got == nil || got.Done != 20 {
		t.Fatal(got)
	}
	d.phase = ""
	body, err := json.Marshal(d.statusLocked())
	if err != nil || bytes.Contains(body, []byte("progress")) {
		t.Fatal(string(body), err)
	}
}

func TestFullProgressHandoffAndEstimate(t *testing.T) {
	var p Progress
	tr := job(withProgress(context.Background(), "1.1.0", func(next Progress) { p = next }))
	now := time.Unix(5000, 0)
	tr.start = now
	tr.now = func() time.Time { return now }
	path := filepath.Join(t.TempDir(), "start.json")
	for _, in := range []jobStart{{"1.0.0", now.Add(-time.Second)}, {"1.1.0", now.Add(-time.Hour)}, {"1.1.0", now.Add(time.Second)}} {
		if err := durableJSON(path, in); err != nil {
			t.Fatal(err)
		}
		tr.resumeClock(path)
		if !tr.start.Equal(now) {
			t.Fatal("reused an unrelated clock")
		}
	}
	if err := durableJSON(path, jobStart{"1.1.0", now.Add(-5 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	tr.resumeClock(path)
	tr.applySeconds = 60
	tr.begin("archive", "bytes", 100, "sd")
	if p.EstimatedRemaining != 0 || p.Elapsed != 5 {
		t.Fatal(p)
	}
	now = now.Add(2 * time.Second)
	tr.count(20)
	if p.Remaining != 8 || p.EstimatedRemaining != 68 || p.Elapsed != 7 {
		t.Fatal(p)
	}
	if p.current(now.Add(11*time.Second)).EstimatedRemaining != 0 {
		t.Fatal("stale estimate")
	}
	tr.count(100)
	if p.Remaining != 0 || p.EstimatedRemaining != 60 {
		t.Fatal(p)
	}
	tr.downloaded = now
	now = now.Add(15 * time.Second)
	tr.stage("self-test")
	if p.current(now.Add(2*time.Second)).EstimatedRemaining != 43 {
		t.Fatal(p)
	}
	tr.stage("rollback")
	if p.EstimatedRemaining != 0 {
		t.Fatal(p)
	}
	now = now.Add(time.Minute)
	tr.stage("health")
	if p.EstimatedRemaining != 0 {
		t.Fatal("expired estimate")
	}
}
