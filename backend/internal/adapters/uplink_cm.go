package adapters

import (
	"context"
	"errors"
	"os/exec"
	"time"

	"github.com/np1-control-center/ncc/internal/modem"
)

type cellularManager struct {
	cancel   context.CancelFunc
	done     <-chan struct{}
	attempts int
	next     time.Time
	pid      int
	revision int
}

func (m *cellularManager) stop() {
	if m.cancel != nil {
		m.cancel()
		<-m.done
	}
	*m = cellularManager{}
}

func appliedProfile1(v apnFile) bool {
	return v.Revision > 0 && v.AppliedRevision != nil && *v.AppliedRevision == v.Revision && v.AppliedAt != nil && !v.AppliedAt.IsZero() &&
		len(v.Profiles) == 2 && v.Profiles[0].Enabled && !v.Profiles[1].Enabled
}

// Only a supervisor-initiated fallback owns an automatic cellular session.
// An owner-disabled STA, a Wi-Fi probe and setup are not fallback signals.
func wantsCellularCM(mode string, staOn, setup bool, state UplinkState) bool {
	return !staOn && !setup && (mode == UplinkModeCellular ||
		mode == UplinkModeAuto && state.AutoOffAt != nil && state.ProbeUntil == nil)
}

// The supervisor already holds the uplink lock. Keep the APN read lock
// through Start so an editor transaction cannot race the decision.
func (m *cellularManager) tick(ctx context.Context, wanted bool, now time.Time) {
	if !wanted || !APNFieldReady() {
		m.stop()
		return
	}
	unlock, err := apnEditorLock(APNDirectory, false, false)
	if errors.Is(err, errAPNApplyBusy) {
		return
	}
	if err != nil {
		m.stop()
		return
	}
	defer unlock()
	v, err := apnSettings.load()
	if err != nil || !appliedProfile1(v) {
		m.stop()
		return
	}
	m.run(ctx, v.Revision, now, modem.StartProfile1CM)
}

func (m *cellularManager) run(ctx context.Context, revision int, now time.Time, start func(context.Context) (*exec.Cmd, error)) {
	if m.revision != revision {
		m.stop()
		m.revision = revision
	}
	if m.cancel != nil {
		select {
		case <-m.done:
			m.cancel()
			m.cancel = nil
		default:
			// A late stock start takes precedence. Never signal another PID.
			if other, err := modem.OtherCMRunning(ctx, m.pid); err == nil && other {
				m.stop()
			}
			return
		}
	}
	if m.attempts >= 4 || now.Before(m.next) || ctx.Err() != nil {
		return
	}
	child, cancel := context.WithCancel(ctx)
	cmd, err := start(child)
	if err == nil && cmd == nil { // A verified stock CM already owns the connection.
		cancel()
		m.next = now.Add(time.Minute)
		return
	}
	m.next = now.Add(30 * time.Second << m.attempts)
	m.attempts++
	if err != nil {
		cancel()
		return
	}
	m.pid = cmd.Process.Pid
	done := make(chan struct{})
	m.cancel, m.done = cancel, done
	go func() { _ = cmd.Wait(); close(done) }()
}
