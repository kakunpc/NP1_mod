package update

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"time"
)

type progressKey struct{}

// A tracker has one writer per job. Readers receive immutable snapshots.
type tracker struct {
	start, stageStart time.Time
	downloaded        time.Time
	applySeconds      int64
	last              Progress
	speed             float64
	publish           func(Progress)
	now               func() time.Time
}

func withProgress(ctx context.Context, version string, publish func(Progress)) context.Context {
	t := &tracker{start: time.Now(), now: time.Now, publish: publish}
	t.last.Version = version
	return context.WithValue(ctx, progressKey{}, t)
}

func job(ctx context.Context) *tracker {
	t, _ := ctx.Value(progressKey{}).(*tracker)
	return t
}

func publishFull(p Progress) {
	// Best effort only. Progress is in tmpfs and never part of the transaction.
	_ = durableFile(progressFile, 0644, func(w io.Writer) error { return json.NewEncoder(w).Encode(p) })
}

func (t *tracker) begin(stage, unit string, total int64, storage string) {
	if t == nil {
		return
	}
	now := t.now()
	t.stageStart = now
	t.speed = 0
	t.last = Progress{Version: t.last.Version, Stage: stage, Unit: unit, Total: total, Storage: storage, Sampled: now, Elapsed: int64(now.Sub(t.start) / time.Second)}
	t.report(now)
}

func (t *tracker) stage(name string) { t.begin(name, "", 0, "") }

func (t *tracker) count(done int64) {
	if t == nil || done <= t.last.Done || done > t.last.Total {
		return
	}
	now := t.now()
	dt := now.Sub(t.last.Sampled)
	if dt < time.Second && done < t.last.Total {
		return
	}
	if dt > 0 {
		rate := float64(done-t.last.Done) / dt.Seconds()
		if t.speed == 0 || dt > 10*time.Second {
			t.speed = rate
		} else {
			t.speed = 0.7*t.speed + 0.3*rate
		}
	}
	t.last.Done = done
	t.last.Sampled = now
	t.last.Elapsed = int64(now.Sub(t.start) / time.Second)
	t.last.Remaining = 0
	if t.speed > 0 && now.Sub(t.stageStart) >= 2*time.Second && done < t.last.Total {
		t.last.Remaining = int64(math.Ceil(float64(t.last.Total-done) / t.speed))
	}
	if t.last.Unit == "bytes" {
		t.last.Rate = int64(t.speed)
	}
	t.report(now)
}

// Carry the start across the handoff without making the update depend on telemetry.
const startFile = "/run/np1-control-update/start.json"

type jobStart struct {
	Version string
	At      time.Time
}

func (t *tracker) resumeClock(path string) {
	var start jobStart
	if readJSON(path, &start) == nil && start.Version == t.last.Version {
		if age := t.start.Sub(start.At); age >= 0 && age <= 9*time.Minute {
			t.start = t.start.Add(-age)
		}
	}
}

func (t *tracker) report(now time.Time) {
	p := t.last
	if t.applySeconds > 0 {
		if p.Stage == "archive" && (p.Remaining > 0 || p.Done == p.Total) {
			p.EstimatedRemaining = p.Remaining + t.applySeconds
		} else if !t.downloaded.IsZero() && p.Stage != "rollback" && p.Stage != "cleanup" {
			left := t.applySeconds - int64(now.Sub(t.downloaded)/time.Second)
			if left > p.Remaining {
				p.EstimatedRemaining = left
			}
		}
	}
	t.publish(p)
}

type progressWriter struct {
	io.Writer
	tracker *tracker
	done    int64
}

func (w *progressWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	w.done += int64(n)
	w.tracker.count(w.done)
	return n, err
}

func (t *tracker) download(out io.Writer, stage string, size int64, storage string) io.Writer {
	if t == nil {
		return out
	}
	t.begin(stage, "bytes", size, storage)
	return &progressWriter{Writer: out, tracker: t}
}
