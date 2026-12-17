package update

import (
	"archive/zip"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const fullBootPlan = "full-next-boot.json"

type fullBootQueue struct {
	Delta     bool
	Boot      string   `json:"boot"`
	Version   string   `json:"version"`
	Raw       []byte   `json:"manifest"`
	Signature []byte   `json:"signature"`
	Active    []string `json:"active"`
}

func bootID() (string, error) {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return "", errors.New("起動世代を確認できません")
	}
	return strings.TrimSpace(string(raw)), nil
}

func (d device) recorderNeedsBoot(m manifest) bool {
	return !fileMatches(filepath.Join(d.base, "recorder-hook/libncc-driverec-hook.so"), m.Hook, maxPlate) ||
		!fileMatches(filepath.Join(d.base, "experimental/ncc-recorder-injector"), m.Injector, maxPlate)
}

func (d device) queueFullForBoot(item candidate, active []string) error {
	boot, err := bootID()
	if err != nil {
		return err
	}
	return durableJSON(d.file(fullBootPlan), fullBootQueue{Delta: item.meta.Full != nil && item.meta.Full.usingDelta, Boot: boot, Version: item.Version, Raw: item.raw, Signature: item.sig, Active: active})
}

func validBootUnits(active []string) bool {
	seen := make(map[string]bool, len(active))
	for _, name := range active {
		if seen[name] || name == "np1-control-update-recover.service" || !fullUnitName.MatchString(name) {
			return false
		}
		seen[name] = true
	}
	return seen["np1-control.service"] && seen["np1-control-update.service"]
}

func (d device) cancelFullBoot() error {
	for _, name := range []string{fullBootPlan, "candidate-full.zip"} {
		if err := os.Remove(d.file(name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return syncDir(d.file("."))
}

func (d device) bootFull(ctx context.Context) error {
	var plan fullBootQueue
	if err := readJSON(d.file(fullBootPlan), &plan); err != nil {
		return err
	}
	boot, err := bootID()
	if err != nil || plan.Boot == boot {
		return err
	}
	key, err := loadPublicKey(d.file("public.key"))
	if err != nil {
		return err
	}
	m, err := verifyManifest(plan.Raw, plan.Signature, key)
	if err != nil || m.Full == nil || m.Version != plan.Version || !validBootUnits(plan.Active) || !ownerUnitsOnOverlay() {
		return errors.New("起動時の配備一式を検証できません")
	}
	old, err := fileHash(d.binary(), maxBinary)
	if err != nil || !slices.Contains(m.From, old) || !fullFirmwareMatches(m) ||
		m.Full.retainsDetector() && !fileMatches(filepath.Join(d.base, retainedDetector), m.Full.Detector, maxPlate) {
		return errors.New("起動時の更新元構成が変わりました")
	}
	if plan.Delta {
		c := d.selectArchive(candidate{meta: m, deltaURL: deltaName}, d.binary())
		if !c.meta.Full.usingDelta {
			return errors.New("起動時に差分更新の再利用元が変わりました")
		}
		m = c.meta
	}
	archive := d.file("candidate-full.zip")
	if !fileMatches(archive, m.Full.AssetSHA, m.Full.AssetSize) {
		return errors.New("起動時の配備一式のハッシュが一致しません")
	}
	available, err := freeBytes(d.file("."))
	if err != nil {
		return err
	}
	if err = requireSpace(d.installBytes(m.Full), available); err != nil {
		return err
	}
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	const work = "/run/np1-control-update-recover"
	entries, image, err := d.verifyFullImage(ctx, &z.Reader, m, work)
	if err != nil {
		return err
	}
	uid, owner, err := d.fullOwner()
	if err != nil {
		return err
	}
	txn, err := d.saveFullBackup(m, d.binary(), unitDir, plan.Active)
	if err != nil {
		return err
	}
	if err := d.installFull(ctx, m, entries, image, &txn, uid, owner, filepath.Join(work, "candidate")); err != nil {
		return err
	}
	txn.BootID = boot
	if err := durableJSON(d.file(fullMarker), txn); err != nil {
		return err
	}
	return d.cancelFullBoot()
}

// Recover the interrupted switch before owner workers start. A switch that
// finished on this boot is verified later when the owner and recorder run.
func (d device) recoverFullOnBoot(ctx context.Context) error {
	if _, err := os.Lstat(d.file(fullMarker)); err == nil {
		var txn fullTransaction
		if err := readJSON(d.file(fullMarker), &txn); err != nil {
			return err
		}
		if boot, err := bootID(); err == nil && txn.BootID == boot {
			return nil
		}
		return d.restoreFull(ctx, unitDir, false)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := d.bootFull(ctx); err != nil {
		if _, exists := os.Lstat(d.file(fullMarker)); exists == nil {
			return d.restoreFull(ctx, unitDir, false)
		}
		log.Printf("queued owner update was not applied: %v", err)
		if cleanup := d.cancelFullBoot(); cleanup != nil {
			return errors.Join(err, cleanup)
		}
		var s state
		if readJSON(d.file("state.json"), &s) == nil {
			s.Result, s.Message = "error", "起動時の配備一式の更新に失敗しました"
			var failure *spaceFailure
			if errors.As(err, &failure) {
				s.Message = failure.Error()
			}
			return durableJSON(d.file("state.json"), s)
		}
	}
	return nil
}

func (d device) resumeFull(ctx context.Context) error {
	var txn fullTransaction
	if err := readJSON(d.file(fullMarker), &txn); err != nil {
		return err
	}
	boot, err := bootID()
	if err != nil || txn.BootID != boot || !validBootUnits(txn.Active) || !hashValid(txn.Engine) {
		return d.restoreFull(ctx, unitDir, true)
	}
	before, err := fullStockState(ctx)
	if err == nil {
		job(ctx).stage("health")
		err = d.verifyFull(ctx, txn, before)
	}
	if err == nil && !fileMatches("/run/np1-control-update/ncc-updater", txn.Candidate, maxBinary) {
		err = errors.New("起動後の更新サービスが配備一式と一致しません")
	}
	var s state
	if err == nil {
		err = readJSON(d.file("state.json"), &s)
	}
	if err == nil {
		s.DurationSeconds = 0
		err = d.finishFull(txn, s)
	}
	if err != nil {
		recovery, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		return errors.Join(err, d.restoreFull(recovery, unitDir, true))
	}
	if err := d.commitFull(); err != nil {
		return err
	}
	// Re-read the durable state after the transaction has left the boot path.
	return fullSystemctl(ctx, "restart", "np1-control-update.service")
}
