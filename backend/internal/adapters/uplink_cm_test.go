package adapters

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestCellularEligibility(t *testing.T) {
	v := apnDefaults()
	now := time.Now()
	rev := 1
	v.Revision = 1
	v.Profiles[0].Enabled = true
	if appliedProfile1(v) {
		t.Fatal("saved only")
	}
	v.AppliedRevision, v.AppliedAt = &rev, &now
	if !appliedProfile1(v) {
		t.Fatal("applied rejected")
	}
	v.Profiles[1].Enabled = true
	if appliedProfile1(v) {
		t.Fatal("profile2")
	}
	v.Profiles[1].Enabled = false
	v.Revision++
	if appliedProfile1(v) {
		t.Fatal("stale")
	}
}

func TestCellularAttempts(t *testing.T) {
	var m cellularManager
	ctx := t.Context()
	now := time.Now()
	calls := 0
	fail := func(context.Context) (*exec.Cmd, error) { calls++; return nil, errors.New("blocked") }
	m.run(ctx, 1, now, fail)
	m.run(ctx, 1, now.Add(time.Second), fail)
	if calls != 1 {
		t.Fatal("backoff")
	}
	for i := 1; i <= 8; i++ {
		m.run(ctx, 1, now.Add(time.Duration(i)*time.Hour), fail)
	}
	if calls != 4 {
		t.Fatal(calls)
	}
	m.run(ctx, 2, now, fail)
	if calls != 5 {
		t.Fatal("revision reset")
	}
}

func TestCMChild(t *testing.T) {
	if os.Getenv("NCC_TEST_CM") == "1" {
		time.Sleep(time.Minute)
		return
	}
	var m cellularManager
	defer m.stop()
	calls := 0
	start := func(ctx context.Context) (*exec.Cmd, error) {
		calls++
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCMChild$")
		cmd.Env = append(os.Environ(), "NCC_TEST_CM=1")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, nil
	}
	now := time.Now()
	m.run(t.Context(), 1, now, start)
	m.run(t.Context(), 1, now.Add(time.Hour), start)
	if calls != 1 {
		t.Fatal("duplicate child")
	}
	done := m.done
	m.tick(t.Context(), wantsCellularCM(UplinkModeWiFi, false, false, UplinkState{}), now)
	select {
	case <-done:
	default:
		t.Fatal("child not reaped")
	}
}

func TestCMStockOwnerDoesNotConsumeAttempts(t *testing.T) {
	var m cellularManager
	now := time.Now()
	stock := func(context.Context) (*exec.Cmd, error) { return nil, nil }
	for i := range 6 {
		m.run(t.Context(), 1, now.Add(time.Duration(i)*time.Minute), stock)
	}
	if m.attempts != 0 || m.cancel != nil {
		t.Fatal("stock owner treated as a child or failure")
	}
}

func TestCMFollowsAutomaticFallbackAndWiFiProbe(t *testing.T) {
	now := time.Now()
	in := UplinkInputs{Now: now, STAOn: true, Enabled: true}
	_, _, state := DecideUplink(in, UplinkState{})
	in.Now = now.Add(uplinkOffAfter + time.Second)
	action, _, state := DecideUplink(in, state)
	if action != UplinkOff || !wantsCellularCM(UplinkModeAuto, false, false, state) {
		t.Fatal("Wi-Fi failure did not select CM")
	}
	if wantsCellularCM(UplinkModeAuto, true, false, state) ||
		wantsCellularCM(UplinkModeAuto, false, true, state) ||
		wantsCellularCM(UplinkModeAuto, false, false, UplinkState{}) ||
		wantsCellularCM(UplinkModeWiFi, false, false, state) ||
		!wantsCellularCM(UplinkModeCellular, false, false, UplinkState{}) {
		t.Fatal("invalid CM selection")
	}
	in.STAOn = false
	in.Now = in.Now.Add(uplinkProbeEvery + time.Second)
	action, _, state = DecideUplink(in, state)
	if action != UplinkOn || wantsCellularCM(UplinkModeAuto, false, false, state) {
		t.Fatal("CM during Wi-Fi probe")
	}
	in.STAOn = true
	in.Now = in.Now.Add(uplinkProbeWindow + time.Second)
	action, _, state = DecideUplink(in, state)
	if action != UplinkOff || !wantsCellularCM(UplinkModeAuto, false, false, state) {
		t.Fatal("CM did not resume after failed probe")
	}
}
