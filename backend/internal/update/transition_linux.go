package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/np1-control-center/ncc/internal/otapolicy"
)

func stockVersion(data string) string {
	for _, line := range strings.Split(data, "\n") {
		if value, found := strings.CutPrefix(line, "VERSION_ID="); found {
			return strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return ""
}

func fullFirmwareMatches(m manifest) bool {
	if m.Full.Transition == nil || len(m.Full.Transition.Firmware) == 0 {
		return otapolicy.FirmwareMatches() && fileMatches("/usr/local/bin/DriveRec", m.DriveRec, 128<<20)
	}
	raw, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return false
	}
	version := stockVersion(string(raw))
	for _, profile := range m.Full.Transition.Firmware {
		if profile.Version == version && fileMatches("/usr/local/bin/DriveRec", profile.DriveRec, 128<<20) &&
			fileMatches("/usr/local/bin/Update", profile.Update, 128<<20) &&
			fileMatches("/usr/local/lib/libAplLib.so", profile.Apl, 128<<20) {
			return true
		}
	}
	return false
}

type fileOwner struct{ UID, GID int }

func durableOwnedFile(path string, mode os.FileMode, owner fileOwner, write func(io.Writer) error) error {
	return durableFile(path, mode, func(out io.Writer) error {
		if err := out.(*os.File).Chown(owner.UID, owner.GID); err != nil {
			return err
		}
		return write(out)
	})
}

func (d device) snapshotTransition(txn *fullTransaction, dest string, input []byte, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("移行対象の所有者を確認できません")
	}
	backup := d.file(filepath.Join("full-backup", strconv.Itoa(len(txn.Files))))
	if err := durableFile(backup, 0600, func(out io.Writer) error { _, err := out.Write(input); return err }); err != nil {
		return err
	}
	owner := fileOwner{int(st.Uid), int(st.Gid)}
	txn.Files = append(txn.Files, fullBackup{Path: dest, Mode: info.Mode().Perm(), SHA: fmt.Sprintf("%x", sha256.Sum256(input)), Owner: &owner})
	return nil
}

type stagedTransition struct {
	path  string
	input string
	mode  os.FileMode
	owner fileOwner
}

// Stage and back up mutable data only after its owner services have stopped.
// The journal is durable before any transformed data or new key becomes live.
func (d device) applyTransition(ctx context.Context, candidate string, plan *fullTransition, txn *fullTransaction) error {
	if plan == nil || (len(plan.Data) == 0 && plan.Key == nil) {
		return nil
	}
	stage, err := os.MkdirTemp(d.file("."), ".migration-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	var changes []stagedTransition
	stageFile := func(path string, transform func([]byte) ([]byte, error)) error {
		if err := safeParent(d.base, path); err != nil {
			return err
		}
		file, err := regularFile(path, migrationLimit)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(file, migrationLimit+1))
		if err != nil || len(data) > migrationLimit {
			return errors.New("移行対象の読み込みに失敗しました")
		}
		converted, err := transform(data)
		if err != nil {
			return err
		}
		if err := d.snapshotTransition(txn, path, data, info); err != nil {
			return err
		}
		backup := txn.Files[len(txn.Files)-1]
		staged := filepath.Join(stage, strconv.Itoa(len(changes)))
		if err := os.WriteFile(staged, converted, 0600); err != nil {
			return err
		}
		changes = append(changes, stagedTransition{path, staged, backup.Mode, *backup.Owner})
		return nil
	}
	for _, data := range plan.Data {
		if err := stageFile(filepath.Join(d.base, data.Path), func(raw []byte) ([]byte, error) {
			if data.Converter != "" {
				return runDataConverter(ctx, candidate, data, raw)
			}
			return migrateJSON(raw, data)
		}); err != nil {
			return fmt.Errorf("%s: %w", data.Path, err)
		}
	}
	if plan.Key != nil {
		if err := stageFile(d.file("public.key"), func([]byte) ([]byte, error) { return []byte(plan.Key.Next + "\n"), nil }); err != nil {
			return err
		}
	}
	if err := durableJSON(d.file(fullMarker), txn); err != nil {
		return err
	}
	for _, change := range changes {
		raw, err := os.ReadFile(change.input)
		if err != nil {
			return err
		}
		if err := durableOwnedFile(change.path, change.mode, change.owner, func(out io.Writer) error { _, err := out.Write(raw); return err }); err != nil {
			return err
		}
		if !fileMatches(change.path, fmt.Sprintf("%x", sha256.Sum256(raw)), int64(len(raw))) {
			return errors.New("移行後の設定・鍵の読み戻しが一致しません")
		}
	}
	return nil
}

func runDataConverter(ctx context.Context, candidate string, plan dataTransition, raw []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, candidate, "--mode", "update-convert-data", "--update-converter", plan.Converter,
		"--update-data-from", strconv.Itoa(plan.From), "--update-data-to", strconv.Itoa(plan.To))
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET, Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Stdin = bytes.NewReader(raw)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	result, err := io.ReadAll(io.LimitReader(pipe, migrationLimit+1))
	if err != nil || len(result) > migrationLimit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, errors.New("候補バイナリのデータ変換結果が上限を超えました")
	}
	if err := cmd.Wait(); err != nil {
		return nil, errors.New("候補バイナリのデータ変換に失敗しました")
	}
	return result, nil
}
