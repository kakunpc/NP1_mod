package adapters

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/np1-control-center/ncc/internal/modem"
)

var errFieldTrial = errors.New("APN_FIELD_TRIAL_INVALID")

func IssueAPNFieldReady() error {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		return errFieldTrial
	}
	// Accept only the private output of the running same-profile trial.
	const base = "/run/np1-native-apn-same-profile"
	if apnEditorDirectory(base, false) != nil {
		return errFieldTrial
	}
	lock, err := os.Lstat(base + "/lock")
	if err != nil || !lock.IsDir() || apnEditorOwner(lock) != nil {
		return errFieldTrial
	}
	info, err := os.Lstat(base + "/summary.json")
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || apnEditorOwner(info) != nil {
		return errFieldTrial
	}
	input, err := os.Stdin.Stat()
	if err != nil || !os.SameFile(info, input) {
		return errFieldTrial
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 65537))
	if err != nil || len(raw) > 65536 {
		return errFieldTrial
	}
	return issueFieldReceipt(APNDirectory, raw, time.Now().UTC(), modem.VerifyFieldModem)
}

func issueFieldReceipt(dir string, raw []byte, now time.Time, verify func() error) error {
	var r modem.NativeAPNSameProfileTrial
	// Missing or null recovery state cannot attest to a safe trial.
	r.RecoveryRequired = true
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || r.Source != "stock-npmcom-owner-profile1" || r.Status != "applied" ||
		!r.BackupSaved || !r.Attempted || !r.Accepted || !r.ManagementSettled || !r.Profile2Omitted ||
		r.SavedFieldsMatched == nil || !*r.SavedFieldsMatched || r.Profile2StillAbsent == nil || !*r.Profile2StillAbsent ||
		(r.RouteRecoveryStatus != "preserved" && r.RouteRecoveryStatus != "restored") || r.RecoveryRequired || r.Restored || r.ObservedAt.After(now) || now.Sub(r.ObservedAt) > 2*time.Minute || verify() != nil {
		return errFieldTrial
	}
	unlock, err := apnEditorLock(dir, true, true)
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(dir, "field-ready.json")
	if info, e := os.Lstat(path); !os.IsNotExist(e) && (e != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || apnEditorOwner(info) != nil) {
		return errFieldTrial
	}
	f, err := os.CreateTemp(dir, ".field-ready-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	receipt := apnFieldReceipt{1, "np1-native-apn-profile1-v1", now, modem.GobiNetDriverVersion, modem.GobiNetModuleSHA256, true}
	if os.Geteuid() == 0 {
		err = f.Chown(0, 0)
	}
	if err == nil {
		err = json.NewEncoder(f).Encode(receipt)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || !apnFieldReadyAt(f.Name(), now) {
		return errFieldTrial
	}
	return os.Rename(f.Name(), path)
}
