package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	fullUnit   = "np1-control-full-update"
	fullRun    = "/run/np1-control-full-update"
	fullMarker = "full-transaction.json"
	unitDir    = "/etc/systemd/system"
)

type fullBackup struct {
	Path  string      `json:"path"`
	SHA   string      `json:"sha256,omitempty"`
	Mode  os.FileMode `json:"mode,omitempty"`
	Owner *fileOwner  `json:"owner,omitempty"`
}

type fullTransaction struct {
	Version   string       `json:"version"`
	Candidate string       `json:"candidate"`
	Files     []fullBackup `json:"files"`
	Active    []string     `json:"active"`
	BootID    string       `json:"verifyBoot,omitempty"`
	Engine    string       `json:"engineSha256,omitempty"`
}

// launchFull runs the installed, signed owner binary in the service manager,
// independently of the owner services it has to replace or restart.
func launchFull(ctx context.Context, version string, legacy bool) error {
	if !stableTag.MatchString("v"+version) || os.Geteuid() != 0 {
		return errors.New("invalid owner update invocation")
	}
	return startFullUnit(ctx, version, legacy, command)
}

const fullAddressFamilies = "--property=RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK"

func startFullUnit(ctx context.Context, version string, legacy bool, run func(context.Context, string, ...string) ([]byte, error)) error {
	args := []string{
		"--unit=" + fullUnit, "--collect", "--no-block", "--property=Type=oneshot",
		fmt.Sprintf("--property=TimeoutStartSec=%dmin", (archiveTimeout+20*time.Minute)/time.Minute), "--property=RuntimeDirectory=" + fullUnit,
		"--property=RuntimeDirectoryMode=0755", "--property=UMask=0077",
		"--property=ProtectSystem=strict", "--property=ProtectHome=yes", "--property=NoNewPrivileges=yes",
		"--property=ReadWritePaths=" + baseDir + " " + unitDir + " " + fullRun + " -/run/np1-control-update -" + sdMount,
		fullAddressFamilies,
		"/run/np1-control/ncc", "--mode", "update-full", "--update-target", version,
		"--update-legacy=" + strconv.FormatBool(legacy),
	}
	out, err := run(ctx, "systemd-run", args...)
	// Some NP1 builds reject this transient property before creating a unit.
	// Never retry ambiguous failures, unknown settings or a cancelled launch.
	if err != nil && ctx.Err() == nil && strings.TrimSpace(string(out)) == "Failed to start transient service unit: Cannot set property RestrictAddressFamilies, or unknown property." {
		log.Print("systemd does not support transient RestrictAddressFamilies; retrying the owner update without this property")
		args = slices.DeleteFunc(args, func(arg string) bool { return arg == fullAddressFamilies })
		out, err = run(ctx, "systemd-run", args...)
	}
	if err != nil {
		return fmt.Errorf("starting owner update: %w: %s", err, out)
	}
	return nil
}

// The old updater calls the stock binary-only path. Once that transaction is
// complete, the new broker can ask systemd to run the signed companion update.
func StartLegacyBridge(ctx context.Context) {
	if Version != bridgeVersion && Version != handoffVersion || os.Geteuid() != 0 {
		return
	}
	d := device{base: baseDir}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		installed, err := fileHash(d.binary(), maxBinary)
		if err != nil {
			timer.Reset(retryInterval)
			continue
		}
		updater, err := fileHash(filepath.Join(d.base, "bin/ncc-updater"), maxBinary)
		if err == nil && updater == installed {
			_ = os.Remove(legacyProgressFile)
			return
		}
		if err != nil {
			return
		}
		if err := durableFile(legacyProgressFile, 0644, func(out io.Writer) error { _, err := io.WriteString(out, Version); return err }); err != nil {
			log.Printf("saving the companion update status: %v", err)
		}
		var current state
		// The legacy updater records success after releasing its device lock.
		// Wait for that record instead of changing files during its verification.
		if err := readJSON(d.file("state.json"), &current); err != nil || !d.handoffReady(current, Version) {
			timer.Reset(5 * time.Second)
			continue
		}
		if current.FailedSHA == installed {
			_ = os.Remove(legacyProgressFile)
			return
		}
		// A failed companion must not look busy or repeatedly download the same ZIP.
		if failure := readSpaceFailure(spaceFailurePath, Version, true); failure != nil {
			available, err := freeBytes(d.file("."))
			// A newly inserted card can cover the ZIP even if internal free space has not changed.
			if err != nil || available < failure.Needed-failure.ArchiveSize || available < failure.Needed && !sdPresent() {
				timer.Reset(retryInterval)
				continue
			}
		}
		launchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := launchFull(launchCtx, Version, true); err != nil {
			log.Printf("starting the companion owner update: %v", err)
		}
		cancel()
		timer.Reset(retryInterval)
	}
}

// If power failed between the legacy commit and saving state.json, the
// signed new broker may be running with stale version metadata. The worker
// still takes the update lock and verifies both executable hashes.
func (d device) handoffReady(s state, version string) bool {
	if s.Current == version {
		return true
	}
	if version != handoffVersion || !stableTag.MatchString("v"+s.Current) || versionCompare(s.Current, version) >= 0 || s.Highest != "" && versionCompare(s.Highest, version) > 0 {
		return false
	}
	_, err := os.Lstat(d.file("transaction.json"))
	return os.IsNotExist(err)
}

func fullRelease(ctx context.Context, d device, s state, version string) (candidate, error) {
	key, err := loadPublicKey(d.file("public.key"))
	if err != nil {
		return candidate{}, err
	}
	repo, err := os.ReadFile(d.file("repository"))
	if err != nil || !repoName.MatchString(strings.TrimSpace(string(repo))) {
		return candidate{}, errors.New("invalid update repository")
	}
	repository, wifi := strings.TrimSpace(string(repo)), !s.Settings.Allow4G
	address := "https://api.github.com/repos/" + repository + "/releases/tags/v" + version
	raw, err := downloadBytes(ctx, fetchChild, wifi, address, 1<<20)
	if err != nil {
		return candidate{}, err
	}
	var release githubRelease
	if err := json.Unmarshal(raw, &release); err != nil || release.Tag != "v"+version || release.Draft || release.Prerelease {
		return candidate{}, errors.New("配備一式の公開リリースを確認できません")
	}
	item, err := releaseCandidate(ctx, fetchChild, key, repository, wifi, release)
	if err == nil && (item.Reason != "" || item.meta.Full == nil) {
		return candidate{}, errors.New("配備一式の署名付き更新を確認できません")
	}
	return item, err
}

// RunFull is only entered by the fixed owner systemd transaction. Neither the
// package nor its caller supplies filesystem destinations or service commands.
func RunFull(ctx context.Context, version string, legacy bool) error {
	if os.Geteuid() != 0 || !stableTag.MatchString("v"+version) || !ownerUnitsOnOverlay() {
		return errors.New("対象のNP1用更新サービスではありません")
	}
	d := device{base: baseDir}
	ctx = withProgress(ctx, version, publishFull)
	if !legacy {
		job(ctx).resumeClock(startFile)
	}
	job(ctx).stage("preparing")
	if err := durableFile(filepath.Join(fullRun, "version"), 0644, func(w io.Writer) error { _, err := io.WriteString(w, version); return err }); err != nil {
		return err
	}
	lock, err := d.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	plateLock, err := d.lockFile(".plate-engine-update.lock")
	if err != nil {
		return err
	}
	defer plateLock.Close()
	if _, err := os.Lstat(d.file("transaction.json")); !os.IsNotExist(err) {
		return errors.New("既存の更新を先に復旧してください")
	}
	if _, err := os.Lstat(d.file(fullMarker)); err == nil {
		return d.resumeFull(ctx)
	} else if !os.IsNotExist(err) {
		return err
	}
	var s state
	if err := readJSON(d.file("state.json"), &s); err != nil || !validMode(s.Settings.Mode) {
		return errors.New("既存の更新設定を確認できません")
	}
	item, err := fullRelease(ctx, d, s, version)
	if err != nil {
		recordSpaceFailure(spaceFailurePath, version, legacy, &spaceFailure{Kind: "metadata"})
		return err
	}
	m := item.meta
	if _, err := os.Lstat(d.file(fullBootPlan)); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	oldBinary := d.binary()
	if legacy {
		oldBinary = d.file("previous.ncc")
		if version == handoffVersion {
			oldBinary = d.handoffSource()
		}
		if version != Version || version != bridgeVersion && version != handoffVersion || !fileMatches(d.binary(), m.BinarySHA, maxBinary) || !d.handoffReady(s, m.Version) {
			return errors.New("旧更新処理が選んだバイナリと配備一式が一致しません")
		}
		if fileMatches(filepath.Join(d.base, "bin/ncc-updater"), m.BinarySHA, maxBinary) {
			return nil
		}
	}
	if old, err := fileHash(oldBinary, maxBinary); err != nil || !slices.Contains(m.From, old) || s.FailedSHA == m.BinarySHA ||
		!legacy && (versionCompare(version, s.Current) <= 0 || s.Highest != "" && versionCompare(version, s.Highest) < 0) {
		return errors.New("導入済みの版は配備一式の更新に対応していません")
	}
	if !fullFirmwareMatches(m) {
		return errors.New("純正録画バイナリの構成が一致しません")
	}
	if m.Full.retainsDetector() && !fileMatches(filepath.Join(d.base, retainedDetector), m.Full.Detector, maxPlate) {
		return errors.New("既設の検出器がこの更新に対応していません")
	}
	if err := os.Remove(spaceFailurePath); err != nil && !os.IsNotExist(err) {
		return err
	}
	err = d.applyFull(ctx, item, s, oldBinary)
	if err != nil {
		var known *spaceFailure
		if !errors.As(err, &known) && !errors.Is(err, unix.ENOSPC) {
			recordSpaceFailure(spaceFailurePath, version, legacy, &spaceFailure{Kind: "apply"})
		} else {
			recordSpaceFailure(spaceFailurePath, version, legacy, err)
		}
	}
	return err
}

func ownerUnitsOnOverlay() bool {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[1] == "/etc" && fields[2] == "overlay" {
			return slices.Contains(strings.Split(fields[3], ","), "upperdir=/overlay/etc")
		}
	}
	return false
}

func fullMembers(zipFile *zip.Reader, m *fullManifest) (map[string]*zip.File, error) {
	return verifyMembers(zipFile, m, nil)
}

func verifyMembers(zipFile *zip.Reader, m *fullManifest, t *tracker) (map[string]*zip.File, error) {
	return (device{}).verifyArchive(zipFile, m, t)
}

func (d device) verifyArchive(zipFile *zip.Reader, m *fullManifest, t *tracker) (map[string]*zip.File, error) {
	count := len(m.Files)
	if m.usingDelta && m.Delta != nil {
		count -= len(m.Delta.Reuse)
	}
	if len(zipFile.File) != count {
		return nil, errors.New("配備一式のファイル数が一致しません")
	}
	entries := make(map[string]*zip.File, len(zipFile.File))
	for _, f := range zipFile.File {
		if !fullPathAllowed(f.Name) || !f.Mode().IsRegular() || entries[f.Name] != nil {
			return nil, errors.New("配備一式に不正なファイルがあります")
		}
		entries[f.Name] = f
	}
	var total, verified int64
	for _, f := range m.Files {
		total += f.Size
	}
	t.begin("verifying", "bytes", total, "")
	for i, f := range m.Files {
		entry := entries[f.Path]
		if m.retained(i) {
			if entry != nil || !d.canReuse(f) {
				return nil, errors.New("差分更新の再利用ファイルが一致しません")
			}
			verified += f.Size
			t.count(verified)
			continue
		}
		if entry == nil || entry.UncompressedSize64 != uint64(f.Size) {
			return nil, errors.New("配備一式の展開サイズが一致しません")
		}
		if err := writeFullMember(io.Discard, entry, f); err != nil {
			return nil, err
		}
		verified += f.Size
		t.count(verified)
	}
	modelEntry := entries["plate/models/model-manifest.json"]
	if modelEntry == nil {
		return nil, errors.New("認識モデル一覧がありません")
	}
	reader, err := modelEntry.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var model struct{ Files map[string]string }
	if err := json.NewDecoder(io.LimitReader(reader, 64<<10)).Decode(&model); err != nil || model.Files["detector.tflite"] != m.Detector {
		return nil, errors.New("認識モデル一覧と署名付き配備情報が一致しません")
	}
	digests := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		digests[f.Path] = f.SHA
	}
	for name, digest := range model.Files {
		if (name != "detector.tflite" || !m.retainsDetector()) && digests["plate/models/"+name] != digest {
			return nil, errors.New("認識モデル一式が配備内容に含まれていません")
		}
	}
	return entries, nil
}

func writeFullMember(w io.Writer, entry *zip.File, spec fullFile) error {
	reader, err := entry.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(w, hash), io.LimitReader(reader, spec.Size+1))
	if err != nil || size != spec.Size || fmt.Sprintf("%x", hash.Sum(nil)) != spec.SHA {
		return fmt.Errorf("配備ファイルのハッシュが一致しません: %s", spec.Path)
	}
	return nil
}

func fullUnitContents(raw []byte, unit, uid string, owner bool) []byte {
	content := strings.ReplaceAll(string(raw), "@NCC_UID@", uid)
	if !owner {
		return []byte(content)
	}
	lines := strings.Split(content, "\n")
	var out []string
	for _, line := range lines {
		switch {
		case line == "Group=ncc":
			line = "Group=root"
		case unit == "np1-control.service" && line == "User=ncc":
			line = "User=root"
		case unit == "np1-control.service" && strings.HasPrefix(line, "ExecStart="):
			line = "ExecStart=/usr/bin/python3 " + baseDir + "/tools/run-owner-web.py " + uid
		case unit == "np1-control.service" && strings.HasPrefix(line, "CapabilityBoundingSet="):
			line = "CapabilityBoundingSet=CAP_NET_BIND_SERVICE CAP_SETUID CAP_SETGID CAP_SETPCAP"
		case unit == "np1-control.service" && strings.HasPrefix(line, "AmbientCapabilities="):
			continue
		}
		out = append(out, line)
		if unit == "np1-control-ap.service" && line == "[Unit]" {
			out = append(out, "ConditionPathExists="+baseDir+"/private/ap/autostart")
		}
		name := strings.TrimSuffix(unit, ".service")
		if strings.HasPrefix(line, "RuntimeDirectoryMode=") && slices.Contains([]string{"np1-control-broker", "np1-control-ap", "np1-control-modem", "np1-control-plate"}, name) {
			if name == "np1-control-broker" {
				name = "np1-control"
			}
			out = append(out, "ExecStartPre=+/bin/chown root:"+uid+" /run/"+name, "ExecStartPre=+/bin/chmod g+s /run/"+name)
		}
	}
	return []byte(strings.Join(out, "\n"))
}

type fullDestination struct {
	path string
	mode os.FileMode
}

func (d device) fullDestinations(name, units string) []fullDestination {
	if unit, ok := strings.CutPrefix(name, "systemd/"); ok {
		primary := fullDestination{filepath.Join(units, unit), 0644}
		mirror := filepath.Join(d.base, "units", unit)
		if _, err := os.Lstat(mirror); err == nil {
			return []fullDestination{primary, {mirror, 0644}}
		}
		return []fullDestination{primary}
	}
	switch name {
	case "bin/ncc":
		return []fullDestination{{d.binary(), 0755}, {filepath.Join(d.base, "bin/ncc-updater"), 0755}}
	case "tools/verify.sh":
		return []fullDestination{{filepath.Join(d.base, name), 0644}, {d.file("verify.sh"), 0600}}
	case "experimental/libncc-driverec-hook.so":
		return []fullDestination{{filepath.Join(d.base, name), 0644}, {filepath.Join(d.base, "recorder-hook/libncc-driverec-hook.so"), 0555}}
	case "plate/plate-engine":
		return []fullDestination{{filepath.Join(d.base, name), 0750}}
	}
	if tail, ok := strings.CutPrefix(name, "vpn/bin/"); ok {
		return []fullDestination{{filepath.Join(d.base, "vpn", tail), 0755}}
	}
	mode := os.FileMode(0644)
	if strings.HasPrefix(name, "experimental/") {
		mode = 0600
	}
	return []fullDestination{{filepath.Join(d.base, name), mode}}
}

func safeParent(root, name string) error {
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() {
		return errors.New("更新先のディレクトリを確認できません")
	}
	dir, err := filepath.Rel(root, filepath.Dir(name))
	if err != nil || dir == ".." || strings.HasPrefix(dir, ".."+string(filepath.Separator)) {
		return errors.New("更新先のディレクトリが管理範囲外です")
	}
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		root = filepath.Join(root, part)
		st, err := os.Lstat(root)
		if os.IsNotExist(err) {
			if err = os.Mkdir(root, 0755); err != nil {
				return err
			}
			if err = syncDir(filepath.Dir(root)); err != nil {
				return err
			}
			continue
		}
		if err != nil || !st.IsDir() {
			return errors.New("更新先のディレクトリを確認できません")
		}
	}
	return nil
}

func fileMatches(path, digest string, limit int64) bool {
	value, err := fileHash(path, limit)
	return err == nil && value == digest
}

func installFullFile(dest fullDestination, zipFile *zip.File, spec fullFile, uid string, owner bool) error {
	if unit, ok := strings.CutPrefix(spec.Path, "systemd/"); ok {
		var raw bytes.Buffer
		if err := writeFullMember(&raw, zipFile, spec); err != nil {
			return err
		}
		content := fullUnitContents(raw.Bytes(), unit, uid, owner)
		if err := durableFile(dest.path, dest.mode, func(w io.Writer) error { _, err := w.Write(content); return err }); err != nil {
			return err
		}
		if !fileMatches(dest.path, fmt.Sprintf("%x", sha256.Sum256(content)), int64(len(content))) {
			return errors.New("更新した起動ユニットの内容が一致しません")
		}
		return nil
	}
	if matchesDestination(dest, spec) {
		return nil
	}
	if err := durableFile(dest.path, dest.mode, func(w io.Writer) error { return writeFullMember(w, zipFile, spec) }); err != nil {
		return err
	}
	if !fileMatches(dest.path, spec.SHA, spec.Size) {
		return errors.New("更新した配備ファイルの内容が一致しません")
	}
	return nil
}

func fullSystemctl(ctx context.Context, args ...string) error {
	if out, err := command(ctx, "systemctl", args...); err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

func (d device) fullOwner() (string, bool, error) {
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(d.base, "state"), &st); err != nil || st.Uid == 0 {
		return "", false, errors.New("管理画面の実行ユーザーを確認できません")
	}
	uid := strconv.FormatUint(uint64(st.Uid), 10)
	_, err := os.Lstat(filepath.Join(d.base, "recovery/owner-recovery-install"))
	if os.IsNotExist(err) {
		return uid, false, nil
	}
	if err != nil {
		return "", false, err
	}
	owner, err := os.ReadFile(filepath.Join(d.base, "worker-uid"))
	if err != nil || strings.TrimSpace(string(owner)) != uid {
		return "", false, errors.New("所有者復旧方式の実行ユーザーが一致しません")
	}
	return uid, true, nil
}

func fullActiveUnits(ctx context.Context, packageFiles []fullFile) ([]string, error) {
	var active []string
	for _, file := range packageFiles {
		unit, ok := strings.CutPrefix(file.Path, "systemd/")
		if !ok {
			continue
		}
		// The already-running recovery unit keeps its role during the live
		// transaction. Its on-disk program and unit are still replaced.
		if unit == "np1-control-update-recover.service" {
			continue
		}
		out, err := command(ctx, "systemctl", "show", "--value", "-p", "ActiveState", unit)
		if err != nil {
			return nil, fmt.Errorf("cannot inspect %s: %w", unit, err)
		}
		switch strings.TrimSpace(string(out)) {
		case "active":
			active = append(active, unit)
		case "inactive":
		default:
			return nil, fmt.Errorf("owner unit is not ready: %s", unit)
		}
	}
	return active, nil
}

func (d device) saveFullBackup(m manifest, sourceBinary, units string, active []string) (fullTransaction, error) {
	var previous string
	if m.Version == handoffVersion && sourceBinary != d.binary() {
		old, err := fileHash(sourceBinary, maxBinary)
		if err != nil || !slices.Contains(m.From, old) {
			return fullTransaction{}, errors.New("移行元の本体が一致しません")
		}
		runtime := "/run/np1-control-update/ncc-updater"
		if !fileMatches(runtime, old, maxBinary) {
			// Owner storage is noexec. Only execute a verified copy in /run.
			runtime = filepath.Join(fullRun, "previous")
			if err := copyBinary(sourceBinary, runtime, 0700); err != nil {
				return fullTransaction{}, err
			}
			defer os.Remove(runtime)
			if !fileMatches(runtime, old, maxBinary) {
				return fullTransaction{}, errors.New("移行元の本体が一致しません")
			}
		}
		previous, err = binaryVersion(context.Background(), runtime)
		if err != nil || versionCompare(previous, m.Version) >= 0 {
			return fullTransaction{}, errors.New("移行前の本体の版を確認できません")
		}
	}
	return d.saveBackupForVersion(m, sourceBinary, units, active, previous)
}

func (d device) saveBackupForVersion(m manifest, sourceBinary, units string, active []string, previous string) (fullTransaction, error) {
	txn := fullTransaction{Version: m.Version, Candidate: m.BinarySHA, Active: active}
	for _, file := range m.Full.Files {
		if file.Path == "plate/plate-engine" {
			txn.Engine = file.SHA
			break
		}
	}
	backup := d.file("full-backup")
	if err := os.RemoveAll(backup); err != nil {
		return txn, err
	}
	if err := os.Mkdir(backup, 0700); err != nil {
		return txn, err
	}
	for _, file := range m.Full.Files {
		for _, dest := range d.fullDestinations(file.Path, units) {
			root := d.base
			if filepath.Dir(dest.path) == units {
				root = units
			}
			if err := safeParent(root, dest.path); err != nil {
				return txn, err
			}
			source := dest.path
			if source == d.binary() {
				source = sourceBinary
			}
			old, err := os.Lstat(source)
			entry := fullBackup{Path: dest.path}
			switch {
			case os.IsNotExist(err):
			case err != nil || !old.Mode().IsRegular():
				return txn, errors.New("更新先が通常ファイルではありません")
			default:
				name := filepath.Join(backup, strconv.Itoa(len(txn.Files)))
				// Managed files are replaced by rename, so a hard link retains the
				// exact previous image without duplicating it on the owner overlay.
				if err := os.Link(source, name); err != nil {
					if err := copyPlateFile(source, name, 0600); err != nil {
						return txn, err
					}
				}
				entry.SHA, err = fileHash(name, maxPlate)
				if err != nil {
					return txn, err
				}
				entry.Mode = old.Mode().Perm()
				if dest.path == d.binary() && sourceBinary != d.binary() {
					entry.Mode = 0755 // previous.ncc is stored with private permissions.
				}
			}
			txn.Files = append(txn.Files, entry)
		}
	}
	// The state record must also survive an interrupted switch to the new updater.
	if err := copyPlateFile(d.file("state.json"), filepath.Join(backup, "state.json"), 0600); err != nil {
		return txn, err
	}
	if previous != "" {
		// The legacy installer already recorded the new version. Restore
		// metadata for the actual previous executable on an interrupted switch.
		var saved state
		if err := readJSON(filepath.Join(backup, "state.json"), &saved); err != nil {
			return txn, err
		}
		saved.Current, saved.Highest = previous, previous
		saved.Latest, saved.Candidates, saved.Pending = nil, nil, nil
		if err := durableJSON(filepath.Join(backup, "state.json"), saved); err != nil {
			return txn, err
		}
	}
	if err := syncDir(backup); err != nil {
		return txn, err
	}
	return txn, durableJSON(d.file(fullMarker), txn)
}

func (d device) applyFull(ctx context.Context, item candidate, s state, sourceBinary string) error {
	m := item.meta
	t := job(ctx)
	if t != nil {
		t.applySeconds = s.FullApplySeconds
		if t.applySeconds <= 0 || t.applySeconds > 25*60 {
			// First full update: a rough allowance for validation and service switching.
			t.applySeconds = 90
		}
	}
	item = d.selectArchive(item, sourceBinary)
	m = item.meta
	zipFile, err := d.downloadFull(ctx, item, !s.Settings.Allow4G)
	if err != nil {
		return err
	}
	if t != nil {
		t.downloaded = t.now()
	}
	keepArchive := false
	defer func() {
		if !keepArchive && !zipFile.onSD {
			_ = os.Remove(d.file("candidate-full.zip"))
		}
	}()
	defer zipFile.Close()
	entries, image, err := d.verifyFullImage(ctx, zipFile.Reader, m, fullRun)
	if err != nil {
		log.Printf("verifying full archive: %v", err)
		return archiveFailure(err, zipFile.onSD)
	}
	active, err := fullActiveUnits(ctx, m.Full.Files)
	if err != nil {
		return err
	}
	if d.recorderNeedsBoot(m) {
		if zipFile.onSD {
			return errors.New("録画連携の構成が更新中に変わりました")
		}
		if sourceBinary != d.binary() {
			return errors.New("互換更新の途中では録画連携を変更できません")
		}
		if err := d.queueFullForBoot(item, active); err != nil {
			return err
		}
		keepArchive = true
		return nil
	}
	uid, owner, err := d.fullOwner()
	if err != nil {
		return err
	}
	before, err := fullStockState(ctx)
	if err != nil {
		return err
	}
	job(ctx).stage("backup")
	txn, err := d.saveFullBackup(m, sourceBinary, unitDir, active)
	if err != nil {
		return err
	}
	err = d.switchFull(ctx, m, entries, image, txn, uid, owner, before, s)
	if err != nil {
		recovery, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		job(ctx).stage("rollback")
		if rollback := d.restoreFull(recovery, unitDir, true); rollback != nil {
			return errors.Join(err, rollback)
		}
		return err
	}
	job(ctx).stage("cleanup")
	return d.commitFull()
}

func (d device) verifyFullImage(ctx context.Context, zipFile *zip.Reader, m manifest, work string) (map[string]*zip.File, fullFile, error) {
	entries, err := d.verifyArchive(zipFile, m.Full, job(ctx))
	if err != nil {
		return nil, fullFile{}, err
	}
	job(ctx).stage("self-test")
	var image fullFile
	for _, f := range m.Full.Files {
		if f.Path == "bin/ncc" {
			image = f
			break
		}
	}
	check := filepath.Join(work, "candidate")
	if err := d.installMember(fullDestination{check, 0755}, entries[image.Path], image, "", false); err != nil {
		return nil, fullFile{}, err
	}
	if version, err := binaryVersion(ctx, check); err != nil || version != m.Version {
		return nil, fullFile{}, errors.New("配備一式とバイナリの版が一致しません")
	}
	if _, err := command(ctx, check, "--mode", "self-test"); err != nil {
		return nil, fullFile{}, errors.New("候補バイナリの自己診断に失敗しました")
	}
	if contract, err := command(ctx, check, "--mode", "update-recorder-contract"); err != nil || !strings.HasPrefix(string(contract), m.Hook+" "+m.Injector+" ") {
		return nil, fullFile{}, errors.New("配備一式の録画連携が一致しません")
	}
	return entries, image, nil
}

func (d device) switchFull(ctx context.Context, m manifest, files map[string]*zip.File, image fullFile, txn fullTransaction, uid string, owner bool, before []byte, s state) error {
	job(ctx).stage("stopping")
	if err := fullSystemctl(ctx, append([]string{"stop"}, txn.Active...)...); err != nil {
		return err
	}
	if err := d.installFull(ctx, m, files, image, &txn, uid, owner, filepath.Join(fullRun, "candidate")); err != nil {
		return err
	}
	job(ctx).stage("restarting")
	workers := slices.DeleteFunc(slices.Clone(txn.Active), func(unit string) bool { return unit == "np1-control-update.service" })
	if err := fullSystemctl(ctx, append([]string{"start"}, workers...)...); err != nil {
		return err
	}
	job(ctx).stage("health")
	if err := d.verifyFull(ctx, txn, before); err != nil {
		return err
	}
	if t := job(ctx); t != nil && !t.downloaded.IsZero() {
		now := t.now()
		s.FullApplySeconds = int64(now.Sub(t.downloaded) / time.Second)
		s.DurationSeconds = int64(now.Sub(t.start) / time.Second)
	}
	if err := d.finishFull(txn, s); err != nil {
		return err
	}
	if err := fullSystemctl(ctx, "start", "np1-control-update.service"); err != nil {
		return err
	}
	if !fileMatches("/run/np1-control-update/ncc-updater", m.BinarySHA, maxBinary) {
		return errors.New("稼働中の更新サービスが配備一式と一致しません")
	}
	return nil
}

func (d device) installFull(ctx context.Context, m manifest, files map[string]*zip.File, image fullFile, txn *fullTransaction, uid string, owner bool, candidate string) error {
	t := job(ctx)
	t.begin("installing", "files", int64(len(m.Full.Files)), "")
	var installed int64
	// Replace the recovery executable first. The pre-existing recovery unit
	// can now restore the full transaction before owner services start.
	updater := filepath.Join(d.base, "bin/ncc-updater")
	if err := d.installMember(fullDestination{updater, 0755}, files[image.Path], image, uid, owner); err != nil {
		return err
	}
	recoverUnit := "systemd/np1-control-update-recover.service"
	for _, file := range m.Full.Files {
		if file.Path == recoverUnit {
			for _, dest := range d.fullDestinations(file.Path, unitDir) {
				if err := installFullFile(dest, files[file.Path], file, uid, owner); err != nil {
					return err
				}
			}
			installed++
			t.count(installed)
			break
		}
	}
	if err := d.applyTransition(ctx, candidate, m.Full.Transition, txn); err != nil {
		return err
	}
	for _, file := range m.Full.Files {
		if file.Path == recoverUnit {
			continue
		}
		for _, dest := range d.fullDestinations(file.Path, unitDir) {
			if dest.path == updater {
				continue
			}
			if err := d.installMember(dest, files[file.Path], file, uid, owner); err != nil {
				return err
			}
		}
		installed++
		t.count(installed)
	}
	return fullSystemctl(ctx, "daemon-reload")
}

func fullStockState(ctx context.Context) ([]byte, error) {
	for _, unit := range stockUnits {
		if err := fullSystemctl(ctx, "is-active", "--quiet", unit); err != nil {
			return nil, err
		}
	}
	return command(ctx, "systemctl", append([]string{"show", "-p", "MainPID", "-p", "ActiveState", "-p", "SubState", "-p", "Id"}, stockUnits...)...)
}

func (d device) verifyFull(ctx context.Context, txn fullTransaction, before []byte) error {
	if slices.Contains(txn.Active, plateUnit) {
		if err := verifyPlate(ctx, txn.Candidate, txn.Engine); err != nil {
			return err
		}
	}
	if out, err := command(ctx, "/bin/sh", "-c", `cd "$1" && exec /bin/sh ./verify.sh`, "full-update-verify", d.file(".")); err != nil {
		return fmt.Errorf("owner verification: %w: %s", err, out)
	}
	for _, running := range []string{"/run/np1-control/ncc", "/run/np1-control-ota-guard/ncc"} {
		if !fileMatches(running, txn.Candidate, maxBinary) {
			return errors.New("稼働中のバイナリが配備一式と一致しません")
		}
	}
	after, err := fullStockState(ctx)
	if err != nil || !bytes.Equal(before, after) {
		return errors.New("純正サービスの状態が更新前と一致しません")
	}
	return nil
}

func (d device) finishFull(txn fullTransaction, s state) error {
	s.Current, s.Highest, s.Result, s.Message = txn.Version, txn.Version, "updated", "配備一式の更新を適用しました"
	s.Pending, s.Latest, s.Candidates, s.FailedSHA = nil, nil, nil, ""
	s.ApplyBoot = ""
	s.NextCheck = time.Now().Add(checkInterval)
	return durableJSON(d.file("state.json"), s)
}

func (d device) fullRecoveryPath(units, name string) bool {
	if filepath.Dir(name) == units {
		return fullUnitName.MatchString(filepath.Base(name))
	}
	name, err := filepath.Rel(d.base, name)
	if err != nil {
		return false
	}
	if unit, ok := strings.CutPrefix(name, "units/"); ok {
		return fullUnitName.MatchString(unit)
	}
	switch name {
	case "bin/ncc-updater", "updates/verify.sh", "updates/public.key", "recorder-hook/libncc-driverec-hook.so", "vpn/tailscale", "vpn/tailscaled":
		return true
	}
	return fullPathAllowed(name) || managedDataPath(name)
}

func (d device) commitFull() error {
	if err := d.clearFull(); err != nil {
		return err
	}
	d.prunePrevious()
	return nil
}

func (d device) clearFull() error {
	if err := os.Remove(d.file(fullMarker)); err != nil {
		return err
	}
	if err := syncDir(d.file(".")); err != nil {
		return err
	}
	if err := os.RemoveAll(d.file("full-backup")); err != nil {
		log.Printf("removing completed update backup: %v", err)
	}
	if err := d.cancelFullBoot(); err != nil {
		log.Printf("removing completed update archive: %v", err)
	}
	return nil
}

func (d device) restoreFull(ctx context.Context, units string, restart bool) error {
	var txn fullTransaction
	if err := readJSON(d.file(fullMarker), &txn); err != nil {
		return err
	}
	if !stableTag.MatchString("v"+txn.Version) || !hashValid(txn.Candidate) || len(txn.Files) == 0 {
		return errors.New("invalid full update recovery record")
	}
	backup := d.file("full-backup")
	for i, file := range txn.Files {
		if !d.fullRecoveryPath(units, file.Path) || file.SHA != "" && !fileMatches(filepath.Join(backup, strconv.Itoa(i)), file.SHA, maxPlate) {
			return errors.New("full update backup verification failed")
		}
		root := d.base
		if filepath.Dir(file.Path) == units {
			root = units
		}
		if err := safeParent(root, file.Path); err != nil {
			return err
		}
	}
	for _, unit := range txn.Active {
		if !fullUnitName.MatchString(unit) || unit == "np1-control-update-recover.service" {
			return errors.New("invalid owner unit in update recovery record")
		}
	}
	if restart {
		if err := fullSystemctl(ctx, append([]string{"stop"}, txn.Active...)...); err != nil {
			return err
		}
	}
	// Restore the updater last so boot recovery remains available until all
	// related files and the saved state have been restored.
	var updaterIndex = -1
	for i, file := range txn.Files {
		if file.Path == filepath.Join(d.base, "bin/ncc-updater") {
			updaterIndex = i
			continue
		}
		if err := restoreFullFile(backup, i, file); err != nil {
			return err
		}
	}
	var s state
	if err := readJSON(filepath.Join(backup, "state.json"), &s); err != nil {
		return err
	}
	s.FailedSHA, s.Result, s.Message = txn.Candidate, "recovered", "配備一式を更新前に戻しました"
	s.ApplyBoot = ""
	if restart && txn.BootID != "" {
		s.Message = "配備ファイルを更新前に戻しました。録画フックは次回起動時に旧版へ戻ります"
	}
	s.Pending = nil
	if err := durableJSON(d.file("state.json"), s); err != nil {
		return err
	}
	var oldUpdater string
	if updaterIndex >= 0 && txn.Files[updaterIndex].SHA != "" {
		file := txn.Files[updaterIndex]
		oldUpdater = filepath.Join(d.base, "bin/.restored-ncc-updater")
		if err := copyPlateFile(filepath.Join(backup, strconv.Itoa(updaterIndex)), oldUpdater, file.Mode.Perm()); err != nil {
			return err
		}
	}
	if oldUpdater != "" {
		if err := os.Rename(oldUpdater, txn.Files[updaterIndex].Path); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(oldUpdater)); err != nil {
			return err
		}
	}
	// The rollback marker must survive power loss until the updater itself
	// has been restored and synced, just like the other destinations.
	if err := d.clearFull(); err != nil {
		return err
	}
	if err := fullSystemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if restart {
		return fullSystemctl(ctx, append([]string{"start"}, txn.Active...)...)
	}
	return nil
}

func restoreFullFile(backup string, index int, file fullBackup) error {
	if file.SHA != "" {
		if file.Owner != nil {
			source, err := regularFile(filepath.Join(backup, strconv.Itoa(index)), migrationLimit)
			if err != nil {
				return err
			}
			defer source.Close()
			return durableOwnedFile(file.Path, file.Mode.Perm(), *file.Owner, func(out io.Writer) error {
				_, err := io.Copy(out, source)
				return err
			})
		}
		if st, err := os.Lstat(file.Path); err == nil && st.Mode().Perm() == file.Mode && fileMatches(file.Path, file.SHA, maxPlate) {
			return nil
		}
		return copyPlateFile(filepath.Join(backup, strconv.Itoa(index)), file.Path, file.Mode.Perm())
	}
	if err := os.Remove(file.Path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncDir(filepath.Dir(file.Path))
}
