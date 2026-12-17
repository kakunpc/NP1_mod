package update

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/np1-control-center/ncc/internal/otapolicy"
)

const (
	baseDir       = "/overlay/owner-apps/np1-control"
	modeOff       = "off"
	modeCheck     = "check"
	modeBoot      = "next-boot"
	modeNow       = "immediate"
	checkInterval = 6 * time.Hour
	retryInterval = 15 * time.Minute
)

type settings struct {
	Mode    string `json:"mode"`
	Allow4G bool   `json:"allow4G"`
}

type queued struct {
	Boot      string `json:"boot"`
	Version   string `json:"version"`
	Raw       []byte `json:"manifest"`
	Signature []byte `json:"signature"`
}

type state struct {
	ApplyBoot        string      `json:"applyBoot,omitempty"`
	FullApplySeconds int64       `json:"fullApplySeconds,omitempty"`
	DurationSeconds  int64       `json:"durationSeconds,omitempty"`
	Settings         settings    `json:"settings"`
	Current          string      `json:"current"`
	Highest          string      `json:"highest,omitempty"`
	LastChecked      *time.Time  `json:"lastChecked,omitempty"`
	NextCheck        time.Time   `json:"nextCheck"`
	Result           string      `json:"result,omitempty"`
	Message          string      `json:"message,omitempty"`
	Latest           *candidate  `json:"latest,omitempty"`
	Candidates       []candidate `json:"candidates,omitempty"`
	Pending          *queued     `json:"pending,omitempty"`
	FailedSHA        string      `json:"failedSha,omitempty"`
}

type status struct {
	DurationSeconds int64       `json:"durationSeconds,omitempty"`
	Progress        *Progress   `json:"progress,omitempty"`
	Settings        settings    `json:"settings"`
	Current         string      `json:"current"`
	Latest          *candidate  `json:"latest,omitempty"`
	Candidates      []candidate `json:"candidates,omitempty"`
	PendingVersion  string      `json:"pendingVersion,omitempty"`
	LastChecked     *time.Time  `json:"lastChecked,omitempty"`
	Phase           string      `json:"phase,omitempty"`
	Result          string      `json:"result,omitempty"`
	Message         string      `json:"message,omitempty"`
}

type daemon struct {
	mu       sync.Mutex
	state    state
	phase    string
	progress *Progress
	boot     string
	repo     string
	key      ed25519.PublicKey
	dev      device
	fetch    downloadFunc
}

func validMode(mode string) bool {
	switch mode {
	case modeOff, modeCheck, modeBoot, modeNow:
		return true
	}
	return false
}

func (d *daemon) statusLocked() status {
	s := d.state
	view := status{Settings: s.Settings, Current: s.Current, Latest: s.Latest, Candidates: s.Candidates, LastChecked: s.LastChecked, Phase: d.phase, Result: s.Result, Message: s.Message}
	if s.Result == "updated" && d.phase == "" {
		view.DurationSeconds = s.DurationSeconds
	}
	if d.progress != nil && d.phase != "" {
		view.Progress = d.progress.current(time.Now())
	}
	if s.Pending != nil {
		view.PendingVersion = s.Pending.Version
	}
	if s.Result == "applying" && s.Latest != nil && d.phase == "" {
		if failure := readSpaceFailure(spaceFailurePath, s.Latest.Version, false); failure != nil {
			view.Result, view.Message = "error", failure.Error()
		}
	}
	var full fullBootQueue
	if readJSON(d.dev.file(fullBootPlan), &full) == nil {
		view.PendingVersion = full.Version
		view.Result, view.Message = "queued", "録画連携を含む配備一式は次回の本体起動時に適用します"
	}
	return view
}

func (d *daemon) save(next state) error {
	if err := durableJSON(d.dev.file("state.json"), next); err != nil {
		return err
	}
	d.state = next
	return nil
}

func updateReply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func updateError(w http.ResponseWriter, code int, reason string) {
	updateReply(w, code, map[string]string{"reason": reason})
}

func readRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
	dec.DisallowUnknownFields()
	return dec.Decode(target) == nil && dec.Decode(new(any)) == io.EOF
}

func (d *daemon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /update", func(w http.ResponseWriter, _ *http.Request) {
		d.mu.Lock()
		view := d.statusLocked()
		d.mu.Unlock()
		updateReply(w, http.StatusOK, view)
	})
	mux.HandleFunc("PUT /update", func(w http.ResponseWriter, r *http.Request) {
		var opts struct {
			Mode    string `json:"mode"`
			Allow4G *bool  `json:"allow4G"`
		}
		if !readRequest(w, r, &opts) || !validMode(opts.Mode) || opts.Allow4G == nil {
			updateError(w, http.StatusBadRequest, "更新モードと利用回線を指定してください")
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.phase != "" {
			updateError(w, http.StatusConflict, "更新処理が終了してから設定を変更してください")
			return
		}
		next := d.state
		next.Settings = settings{Mode: opts.Mode, Allow4G: *opts.Allow4G}
		cancelledFull := false
		if opts.Mode == modeOff {
			next.ApplyBoot = ""
			if _, err := os.Lstat(d.dev.file(fullBootPlan)); err == nil {
				lock, err := d.dev.lock()
				if err != nil {
					updateError(w, http.StatusConflict, "更新処理を実行中です")
					return
				}
				defer lock.Close()
				if err := d.dev.cancelFullBoot(); err != nil {
					updateError(w, http.StatusInternalServerError, "更新予約を取り消せません")
					return
				}
				cancelledFull = true
				next.Result, next.Message = "cancelled", "次回起動時の更新予約を取り消しました"
			}
		}
		if next.Settings != d.state.Settings || cancelledFull {
			next.NextCheck = time.Time{}
			if opts.Mode != modeBoot && next.Pending != nil {
				next.Pending = nil
				next.Result, next.Message = "cancelled", "次回起動時の更新予約を取り消しました"
			}
			if err := d.save(next); err != nil {
				updateError(w, http.StatusInternalServerError, "更新設定を保存できません")
				return
			}
			if next.Pending == nil {
				d.dev.removeCandidate()
			}
		}
		updateReply(w, http.StatusOK, d.statusLocked())
	})
	for _, action := range []string{"check", "apply"} {
		mux.HandleFunc("POST /update/"+action, func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				Version string `json:"version"`
			}
			if !readRequest(w, r, &request) || request.Version != "" && (action != "apply" || !stableTag.MatchString("v"+request.Version)) {
				updateError(w, http.StatusBadRequest, "更新操作の入力が不正です")
				return
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.phase != "" {
				updateError(w, http.StatusConflict, "更新処理を実行中です")
				return
			}
			if _, err := os.Lstat(d.dev.file(fullBootPlan)); err == nil && action == "apply" {
				updateError(w, http.StatusConflict, "録画連携を含む更新は次回の本体起動時に適用します")
				return
			}
			if request.Version != "" && d.state.Pending != nil && d.state.Pending.Version != request.Version {
				updateError(w, http.StatusConflict, "別の版が予約済みです。予約を取り消してから更新してください")
				return
			}
			d.startLocked(action, request.Version)
			updateReply(w, http.StatusAccepted, d.statusLocked())
		})
	}
	return mux
}

func (d *daemon) startLocked(action, version string) {
	d.phase = "checking"
	if action == "boot" || action == "apply" && d.state.Pending != nil {
		d.phase = "applying"
	}
	go d.run(action, version, d.state)
}

func (d *daemon) tick() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := os.Lstat(d.dev.file(fullBootPlan)); err == nil {
		return
	}
	var txn fullTransaction
	if readJSON(d.dev.file(fullMarker), &txn) == nil {
		if txn.BootID == d.boot {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := launchFull(ctx, txn.Version, false); err != nil {
				log.Printf("resuming owner update after boot: %v", err)
			}
		}
		return
	}
	if version := interruptedTransfer(d.state, d.boot); version != "" && d.phase == "" {
		// Resume once on the next boot, using the exact requested release.
		// Re-fetch signed metadata. Never resume a half-installed transaction.
		d.startLocked("apply", version)
		return
	}
	if action := scheduledAction(d.state, d.phase, d.boot, time.Now()); action != "" {
		d.startLocked(action, "")
	}
}

func interruptedTransfer(s state, boot string) string {
	if s.Result != "applying" || s.ApplyBoot == "" || s.ApplyBoot == boot || s.Latest == nil || s.Pending != nil ||
		!stableTag.MatchString("v"+s.Latest.Version) || versionCompare(s.Latest.Version, s.Current) <= 0 {
		return ""
	}
	return s.Latest.Version
}

func scheduledAction(s state, phase, boot string, now time.Time) string {
	if phase != "" || s.Settings.Mode == modeOff || now.Before(s.NextCheck) {
		return ""
	}
	if s.Pending == nil {
		return "auto"
	}
	if s.Settings.Mode == modeBoot && s.Pending.Boot != boot {
		return "boot"
	}
	return ""
}

func (d *daemon) setPhase(phase string) {
	d.mu.Lock()
	d.phase = phase
	d.mu.Unlock()
}

func (d *daemon) run(action, version string, next state) {
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	ctx = withProgress(ctx, version, func(p Progress) {
		d.mu.Lock()
		d.progress = &p
		d.mu.Unlock()
	})
	job(ctx).stage("checking")
	next.DurationSeconds = 0
	err := d.runJob(ctx, action, version, &next)
	if err == nil && next.Result == "updated" {
		next.DurationSeconds = int64(time.Since(job(ctx).start) / time.Second)
	}
	if err != nil {
		next.Result, next.Message = "error", err.Error()
		if errors.Is(err, errNoWiFi) {
			next.Result = "waiting-wifi"
		}
		if action != "check" || next.Settings.Mode == modeCheck {
			next.NextCheck = time.Now().Add(retryInterval)
		}
		log.Printf("NP1CC update: %v", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.save(next); err != nil {
		log.Printf("saving update state: %v", err)
		next.Result, next.Message = "error", "更新状態を保存できません"
		d.state = next
	}
	d.phase = ""
	d.progress = nil
}

func (d *daemon) runJob(ctx context.Context, action, version string, next *state) error {
	current, err := d.dev.installedVersion(ctx)
	if err != nil {
		return err
	}
	next.Current = current
	if next.Highest == "" || versionCompare(current, next.Highest) > 0 {
		next.Highest = current
	}
	if action == "boot" || action == "apply" && next.Pending != nil {
		return d.apply(ctx, next, *next.Pending)
	}
	wifiOnly := !next.Settings.Allow4G
	list, err := releases(ctx, d.fetch, d.repo, wifiOnly, next.Current)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	next.LastChecked, next.Latest = &now, nil
	if action == "auto" || next.Settings.Mode == modeCheck {
		next.NextCheck = now.Add(checkInterval)
	}
	next.Result, next.Message = "current", "利用できる新しいバージョンはありません"
	collect := action == "check" || action == "auto" && next.Settings.Mode == modeCheck
	if collect {
		next.Candidates = nil
	}
	if version != "" {
		list = slices.DeleteFunc(list, func(release githubRelease) bool { return release.Tag != "v"+version })
		if len(list) == 0 {
			return errors.New("選んだバージョンの更新は見つかりません")
		}
	}
	for _, release := range list {
		item, err := releaseCandidate(ctx, d.fetch, d.key, d.repo, wifiOnly, release)
		if err != nil {
			if len(next.Candidates) == 0 || !collect {
				return err
			}
			break
		}
		if item.Reason == "" {
			if err := d.compatible(item.meta, next); err != nil {
				item.Reason = err.Error()
			}
		}
		if item.Reason == "" && item.meta.Full != nil && item.meta.Full.Delta != nil {
			item.Size = d.dev.selectArchive(item, d.dev.binary()).Size
		}
		if next.Latest == nil || next.Latest.Reason != "" && item.Reason == "" {
			next.Latest = &item
		}
		if item.Reason != "" {
			if version != "" {
				return errors.New(item.Reason)
			}
			continue
		}
		next.Result, next.Message = "available", "適用できる更新があります"
		if collect {
			next.Candidates = append(next.Candidates, item)
			continue
		}
		if t := job(ctx); t != nil {
			t.last.Version = item.Version
		}
		if item.meta.Full == nil {
			d.setPhase("downloading")
			if err := d.dev.stage(ctx, d.fetch, wifiOnly, item); err != nil {
				return err
			}
		}
		pending := queued{Boot: d.boot, Version: item.Version, Raw: item.raw, Signature: item.sig}
		if action == "auto" && next.Settings.Mode == modeBoot {
			next.Pending = &pending
			next.NextCheck = time.Time{}
			next.Result, next.Message = "queued", "次回の本体起動時に適用します"
			return nil
		}
		return d.apply(ctx, next, pending)
	}
	if next.Latest != nil && next.Latest.Reason != "" {
		next.Result, next.Message = "manual", next.Latest.Reason
	}
	return nil
}

func (d *daemon) compatible(m manifest, s *state) error {
	if versionCompare(m.Version, s.Current) <= 0 || s.Highest != "" && versionCompare(m.Version, s.Highest) < 0 {
		return errors.New("現在または過去に適用した版より古い更新です")
	}
	if s.FailedSHA == m.BinarySHA {
		return errors.New("この更新は前回失敗しました。手動配備で確認してください")
	}
	current, err := fileHash(d.dev.binary(), maxBinary)
	if err != nil || !slices.Contains(m.From, current) {
		return errors.New("この導入状態には手動配備が必要です")
	}
	if m.Full != nil {
		if !fullFirmwareMatches(m) ||
			m.Full.retainsDetector() && !fileMatches(filepath.Join(d.dev.base, retainedDetector), m.Full.Detector, maxPlate) {
			return errors.New("録画または認識の既設構成が配備一式の更新に対応していません")
		}
		return nil
	}
	if !otapolicy.FirmwareMatches() {
		return errors.New("この導入状態には手動配備が必要です")
	}
	for _, file := range []struct{ path, hash string }{
		{"/usr/local/bin/DriveRec", m.DriveRec},
		{filepath.Join(d.dev.base, "recorder-hook/libncc-driverec-hook.so"), m.Hook},
		{filepath.Join(d.dev.base, "experimental/ncc-recorder-injector"), m.Injector},
	} {
		if hash, err := fileHash(file.path, 128<<20); err != nil || hash != file.hash {
			return errors.New("録画連携の構成が更新パッケージに対応していません")
		}
	}
	if m.Plate != nil {
		return d.dev.checkPlateRequirements(m.Plate)
	}
	return nil
}

func (d *daemon) apply(ctx context.Context, next *state, pending queued) error {
	d.setPhase("applying")
	if t := job(ctx); t != nil {
		t.last.Version = pending.Version
		t.stage("preparing")
	}
	m, err := verifyManifest(pending.Raw, pending.Signature, d.key)
	if err == nil {
		err = d.compatible(m, next)
	}
	if err != nil {
		next.Pending = nil
		d.dev.removeCandidate()
		return err
	}
	if m.Full != nil {
		available, err := freeBytes(d.dev.file("."))
		if err == nil {
			err = requireSpace(d.dev.installBytes(m.Full), available)
		}
		if err != nil {
			next.Pending = nil
			return err
		}
		if err := os.Remove(spaceFailurePath); err != nil && !os.IsNotExist(err) {
			return err
		}
		if t := job(ctx); t != nil {
			_ = durableJSON(startFile, jobStart{Version: m.Version, At: t.start})
		}
		if err := launchFull(ctx, m.Version, false); err != nil {
			return err
		}
		next.Pending = nil
		next.NextCheck = time.Now().Add(checkInterval)
		if next.Latest == nil || next.Latest.Version != m.Version {
			next.Latest = &candidate{Version: m.Version, Size: m.Full.AssetSize}
		}
		next.ApplyBoot = d.boot
		next.Result, next.Message = "applying", "配備一式の更新を開始しました"
		return nil
	}
	job(ctx).stage("installing")
	err = d.dev.apply(ctx, m)
	if errors.Is(err, errUpdateBusy) || errors.Is(err, errUpdateNotReady) {
		if next.Pending == nil {
			d.dev.removeCandidate()
		}
		return err
	}
	next.Pending = nil
	d.dev.removeCandidate()
	if err != nil {
		next.FailedSHA = m.BinarySHA
		return err
	}
	next.Current, next.Highest = m.Version, m.Version
	next.Latest, next.FailedSHA = nil, ""
	next.Candidates = nil
	next.Result, next.Message = "updated", "更新を適用しました"
	next.NextCheck = time.Now().Add(checkInterval)
	return nil
}

func Serve(ctx context.Context) error {
	dev := device{base: baseDir}
	key, err := loadPublicKey(dev.file("public.key"))
	if err != nil {
		return err
	}
	repo, err := os.ReadFile(dev.file("repository"))
	if err != nil || !repoName.MatchString(strings.TrimSpace(string(repo))) {
		return errors.New("invalid update repository")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(boot)) == "" {
		return errors.New("boot ID unavailable")
	}
	d := daemon{boot: strings.TrimSpace(string(boot)), repo: strings.TrimSpace(string(repo)), key: key, dev: dev, fetch: fetchChild}
	d.state.Settings.Mode = modeCheck
	if err := dev.recover(ctx, true); err != nil {
		return err
	}
	if err := readJSON(dev.file("state.json"), &d.state); err != nil && !os.IsNotExist(err) {
		return err
	}
	if !validMode(d.state.Settings.Mode) {
		return errors.New("invalid saved update mode")
	}
	d.state.Current, err = dev.installedVersion(ctx)
	if err != nil {
		return err
	}
	if d.state.Highest == "" || versionCompare(d.state.Current, d.state.Highest) > 0 {
		d.state.Highest = d.state.Current
	}
	listener, err := dev.listen()
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{Handler: d.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 8 * time.Second, MaxHeaderBytes: 4096}
	go func() {
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = server.Close()
				return
			case <-timer.C:
				d.tick()
				timer.Reset(time.Minute)
			}
		}
	}()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
