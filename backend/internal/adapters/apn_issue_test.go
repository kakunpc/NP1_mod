package adapters

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/np1-control-center/ncc/internal/modem"
)

func TestIssueFieldReceipt(t *testing.T) {
	dir := privateTempDir(t)
	path := filepath.Join(dir, "field-ready.json")
	now := time.Now().UTC()
	yes := true
	trial := modem.NativeAPNSameProfileTrial{ObservedAt: now, Source: "stock-npmcom-owner-profile1", Status: "applied", BackupSaved: true, Attempted: true, Accepted: true, ManagementSettled: true, Profile2Omitted: true, SavedFieldsMatched: &yes, Profile2StillAbsent: &yes, RouteRecoveryStatus: "preserved"}
	issue := func(v modem.NativeAPNSameProfileTrial, err error) error {
		raw, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		return issueFieldReceipt(dir, raw, now, func() error { return err })
	}
	for _, change := range []func(*modem.NativeAPNSameProfileTrial){
		func(v *modem.NativeAPNSameProfileTrial) { v.Profile2StillAbsent = nil },
		func(v *modem.NativeAPNSameProfileTrial) { v.SavedFieldsMatched = new(bool) },
		func(v *modem.NativeAPNSameProfileTrial) { v.RecoveryRequired = true },
		func(v *modem.NativeAPNSameProfileTrial) { v.RouteRecoveryStatus = "blocked" },
		func(v *modem.NativeAPNSameProfileTrial) { v.Status = "unknown" },
		func(v *modem.NativeAPNSameProfileTrial) { v.ObservedAt = now.Add(-3 * time.Minute) },
	} {
		v := trial
		change(&v)
		if issue(v, nil) == nil {
			t.Fatal("invalid trial accepted")
		}
	}
	if issue(trial, errors.New("unverified")) == nil {
		t.Fatal("unverified driver accepted")
	}
	if _, e := os.Lstat(path); !os.IsNotExist(e) {
		t.Fatal("issued prematurely")
	}
	if e := os.Symlink("missing", path); e != nil {
		t.Fatal(e)
	}
	if issue(trial, nil) == nil {
		t.Fatal("symlink accepted")
	}
	if e := os.Remove(path); e != nil {
		t.Fatal(e)
	}
	for _, status := range []string{"preserved", "restored"} {
		trial.RouteRecoveryStatus = status
		if e := issue(trial, nil); e != nil || !apnFieldReadyAt(path, now) {
			t.Fatal("receipt failed", e)
		}
	}
}
