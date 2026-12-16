package update

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const plateUnit = "np1-control-plate.service"
const plateRun = "/run/np1-control-plate"

type plateBackup struct {
	SHA  string      `json:"sha256"`
	Mode os.FileMode `json:"mode"`
}

type plateTransaction struct {
	WasActive bool                   `json:"wasActive"`
	Previous  map[string]plateBackup `json:"previous"`
}

func (d device) platePath(name string) string { return filepath.Join(d.base, "plate", name) }

func (d device) removeCandidate() {
	_ = os.Remove(d.file("candidate.ncc"))
	_ = os.Remove(d.file("candidate-plate.zip"))
}

// Check parent directories before using the same relative paths for backup and restore.
func (d device) checkPlateDirs() error {
	for _, name := range []string{"", "models", "models/notices"} {
		info, err := os.Lstat(d.platePath(name))
		if err != nil || !info.IsDir() {
			return errors.New("認識モデルの配置先を確認できません")
		}
	}
	return nil
}

func (d device) checkPlateRequirements(p *plateManifest) error {
	if err := d.checkPlateDirs(); err != nil {
		return err
	}
	for name, expected := range p.Requires {
		if actual, err := fileHash(d.platePath(name), maxPlate); err != nil || actual != expected {
			return errors.New("認識モデルの導入構成が更新に対応していません")
		}
	}
	return nil
}

func (d device) stagePlate(ctx context.Context, fetch downloadFunc, wifiOnly bool, item candidate) error {
	p := item.meta.Plate
	return durableFile(d.file("candidate-plate.zip"), 0600, func(out io.Writer) error {
		hash := sha256.New()
		writer := &countingWriter{Writer: io.MultiWriter(out, hash)}
		if err := fetch(ctx, wifiOnly, item.plateURL, p.AssetSize, job(ctx).download(writer, "models", p.AssetSize, "internal")); err != nil {
			return err
		}
		if writer.n != p.AssetSize || fmt.Sprintf("%x", hash.Sum(nil)) != p.AssetSHA {
			return errors.New("認識モデルのダウンロードを検証できません")
		}
		return nil
	})
}

type countingWriter struct {
	io.Writer
	n int64
}

func (w *countingWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	w.n += int64(n)
	return n, err
}

func extractPlate(archive, out string, p *plateManifest) error {
	if actual, err := fileHash(archive, p.AssetSize); err != nil || actual != p.AssetSHA {
		return errors.New("保存済みの認識モデル更新ファイルを検証できません")
	}
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	files := make(map[string]*zip.File)
	for _, entry := range z.File {
		if !validPlatePath(entry.Name) || !entry.Mode().IsRegular() || files[entry.Name] != nil {
			return errors.New("認識モデル更新ファイルに不正な項目があります")
		}
		files[entry.Name] = entry
	}
	if len(files) != len(p.Files) {
		return errors.New("認識モデル更新ファイルの内容が一致しません")
	}
	for _, file := range p.Files {
		entry := files[file.Path]
		if entry == nil || entry.UncompressedSize64 != uint64(file.Size) {
			return errors.New("認識モデルのファイルサイズが一致しません")
		}
		path := filepath.Join(out, file.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := durableFile(path, 0600, func(w io.Writer) error {
			reader, err := entry.Open()
			if err != nil {
				return err
			}
			defer reader.Close()
			hash := sha256.New()
			n, err := io.Copy(io.MultiWriter(w, hash), io.LimitReader(reader, file.Size+1))
			if err != nil || n != file.Size || fmt.Sprintf("%x", hash.Sum(nil)) != file.SHA {
				return errors.New("認識モデルのファイルを検証できません")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func copyPlateFile(from, to string, mode os.FileMode) error {
	file, err := regularFile(from, maxPlate)
	if err != nil {
		return err
	}
	defer file.Close()
	return durableFile(to, mode, func(out io.Writer) error { _, err := io.Copy(out, file); return err })
}

func (d device) preparePlate(ctx context.Context, p *plateManifest) (string, *plateTransaction, error) {
	if err := d.checkPlateRequirements(p); err != nil {
		return "", nil, err
	}
	status, err := command(ctx, "systemctl", "show", "-p", "ActiveState", "--value", plateUnit)
	if err != nil || (string(status) != "active\n" && string(status) != "inactive\n") {
		return "", nil, errors.New("認識サービスの状態を確認できません")
	}
	stage := d.file("staged-plate")
	backup := d.file("previous-plate")
	prepared := false
	defer func() {
		if !prepared {
			_ = os.RemoveAll(stage)
			_ = os.RemoveAll(backup)
		}
	}()
	for _, path := range []string{stage, backup} {
		// The caller has checked that no transaction is pending and holds both locks.
		if err := os.RemoveAll(path); err != nil {
			return "", nil, err
		}
		if err := os.Mkdir(path, 0700); err != nil {
			return "", nil, err
		}
	}
	if err := extractPlate(d.file("candidate-plate.zip"), stage, p); err != nil {
		return "", nil, err
	}
	txn := &plateTransaction{WasActive: string(status) == "active\n", Previous: make(map[string]plateBackup)}
	for _, file := range p.Files {
		original := d.platePath(file.Path)
		info, err := os.Lstat(original)
		if os.IsNotExist(err) {
			txn.Previous[file.Path] = plateBackup{}
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return "", nil, errors.New("既存の認識モデルを確認できません")
		}
		dst := filepath.Join(backup, file.Path)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return "", nil, err
		}
		if err := copyPlateFile(original, dst, 0600); err != nil {
			return "", nil, err
		}
		sha, err := fileHash(dst, maxPlate)
		if err != nil {
			return "", nil, err
		}
		txn.Previous[file.Path] = plateBackup{SHA: sha, Mode: info.Mode().Perm()}
	}
	for _, dir := range []string{"models/notices", "models", ""} {
		path := filepath.Join(backup, dir)
		if err := syncDir(path); err != nil && !os.IsNotExist(err) {
			return "", nil, err
		}
	}
	prepared = true
	return stage, txn, nil
}

func setPlateService(ctx context.Context, action string) error {
	if out, err := command(ctx, "systemctl", action, plateUnit); err != nil {
		return fmt.Errorf("%s: %w: %s", plateUnit, err, out)
	}
	return nil
}

func (d device) switchPlate(ctx context.Context, m manifest, active bool, stage string) error {
	if active {
		if err := setPlateService(ctx, "stop"); err != nil {
			return err
		}
	}
	var engine string
	for _, file := range m.Plate.Files {
		mode := os.FileMode(0644)
		if file.Path == "plate-engine" {
			mode, engine = 0750, file.SHA
		}
		path := d.platePath(file.Path)
		if err := copyPlateFile(filepath.Join(stage, file.Path), path, mode); err != nil {
			return err
		}
		if actual, err := fileHash(path, file.Size); err != nil || actual != file.SHA {
			return errors.New("適用した認識モデルのハッシュが一致しません")
		}
	}
	if !active {
		return nil
	}
	if err := setPlateService(ctx, "start"); err != nil {
		return err
	}
	return verifyPlate(ctx, m.BinarySHA, engine)
}

func verifyPlate(ctx context.Context, ncc, engine string) error {
	for name, expected := range map[string]string{"ncc": ncc, "plate-engine": engine} {
		if actual, err := fileHash(filepath.Join(plateRun, name), maxBinary); err != nil || actual != expected {
			return errors.New("稼働中の認識サービスと更新ファイルが一致しません")
		}
	}
	dialer := &net.Dialer{}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", filepath.Join(plateRun, "sensor.sock"))
	}}}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/status", nil)
		if res, err := client.Do(req); err == nil {
			var status struct{ State, Engine string }
			err := json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&status)
			res.Body.Close()
			if res.StatusCode == http.StatusOK && err == nil && (status.State == "idle" || status.Engine != "" && (status.State == "starting" || status.State == "running" || status.State == "camera-waiting")) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("認識サービスの起動を確認できません")
		case <-tick.C:
		}
	}
}

func (d device) restorePlate(ctx context.Context, txn *plateTransaction, restart bool) error {
	if err := d.checkPlateDirs(); err != nil {
		return err
	}
	for name, backup := range txn.Previous {
		if !validPlatePath(name) || name == "models/detector.tflite" {
			return errors.New("invalid plate recovery file")
		}
		if backup.SHA != "" {
			actual, err := fileHash(filepath.Join(d.file("previous-plate"), name), maxPlate)
			if err != nil || actual != backup.SHA || backup.Mode != backup.Mode.Perm() {
				return errors.New("plate recovery backup hash mismatch")
			}
		}
	}
	if restart && txn.WasActive {
		if err := setPlateService(ctx, "stop"); err != nil {
			return err
		}
	}
	for name, backup := range txn.Previous {
		path := d.platePath(name)
		if backup.SHA != "" {
			if err := copyPlateFile(filepath.Join(d.file("previous-plate"), name), path, backup.Mode); err != nil {
				return err
			}
		} else if err := os.Remove(path); err == nil {
			if err := syncDir(filepath.Dir(path)); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if backup.SHA != "" {
			if actual, err := fileHash(path, maxPlate); err != nil || actual != backup.SHA {
				return errors.New("restored plate file hash mismatch")
			}
		}
	}
	if restart && txn.WasActive {
		return setPlateService(ctx, "start")
	}
	return nil
}
