package update

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const sdMount = "/mnt/sdcard"
const updateReserve = 32 << 20

func freeBytes(dir string) (int64, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil || fs.Bsize <= 0 {
		return 0, errors.New("内部ストレージの空き容量を確認できません")
	}
	return int64(fs.Bavail) * int64(fs.Bsize), nil
}

func requireSpace(needed, available int64) error {
	if available < needed {
		return &spaceFailure{Needed: needed, Available: available}
	}
	return nil
}

func matchesDestination(dest fullDestination, file fullFile) bool {
	st, err := os.Lstat(dest.path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm() == dest.mode && st.Size() == file.Size && fileMatches(dest.path, file.SHA, file.Size)
}

// Only charge files the installer will actually replace. Units may be rewritten
// for an owner installation, and one archive member can have multiple targets.
func (d device) installBytes(m *fullManifest) int64 {
	needed := int64(updateReserve)
	for _, file := range m.Files {
		for _, dest := range d.fullDestinations(file.Path, unitDir) {
			if strings.HasPrefix(file.Path, "systemd/") || !matchesDestination(dest, file) {
				needed += file.Size
			}
		}
	}
	return needed
}

func sdPresent() bool {
	var card, parent unix.Stat_t
	return unix.Lstat(sdMount, &card) == nil && card.Mode&unix.S_IFMT == unix.S_IFDIR && unix.Stat(filepath.Dir(sdMount), &parent) == nil && card.Dev != parent.Dev
}

// Pin the mounted filesystem; never use the empty mountpoint on internal flash.
func openSDDirectory(mount string) (*os.File, error) {
	dir, err := unix.Open(mount, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}

	var parent, card unix.Stat_t
	var fs unix.Statfs_t
	if unix.Stat(filepath.Dir(mount), &parent) != nil || unix.Fstat(dir, &card) != nil || parent.Dev == card.Dev ||
		unix.Fstatfs(dir, &fs) != nil || fs.Flags&unix.ST_RDONLY != 0 {
		unix.Close(dir)
		return nil, errors.New("更新用に書き込めるSDカードがないか、空き容量が足りません")
	}
	return os.NewFile(uintptr(dir), mount), nil
}

// A single random name per volume is recorded on the owner overlay. No paths
// from the removable medium are trusted. Reopen under the pinned directory.
type partialInfo struct{ ID, SHA string }

func (d device) partialPath(sd bool) string {
	if sd {
		return d.file("partial-sd.json")
	}
	return d.file("partial-internal.json")
}

func (d device) partial(dir *os.File, sd bool, m *fullManifest, reserve int64) (*os.File, error) {
	fd := int(dir.Fd())
	path := d.partialPath(sd)
	var info partialInfo
	available, err := freeBytesAt(fd)
	if err != nil {
		return nil, err
	}
	flags := unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if readJSON(path, &info) == nil && hashValid(info.ID) && hashValid(info.SHA) {
		name := ".np1cc-update-" + info.ID + ".part"
		existing, err := unix.Openat(fd, name, flags, 0)
		if err == nil {
			f := os.NewFile(uintptr(existing), name)
			var st unix.Stat_t
			if unix.Fstat(existing, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
				f.Close()
				return nil, errArchiveIntegrity
			}
			if info.SHA == m.AssetSHA && st.Size <= m.AssetSize {
				if err := requireSpace(reserve+m.AssetSize-st.Size, available); err != nil {
					f.Close()
					return nil, err
				}
				return f, nil
			}
			f.Close()
			if err := unix.Unlinkat(fd, name, 0); err != nil {
				return nil, err
			}
			available, err = freeBytesAt(fd)
			if err != nil {
				return nil, err
			}
		} else if !errors.Is(err, unix.ENOENT) {
			return nil, err
		}
	}
	if err := requireSpace(reserve+m.AssetSize, available); err != nil {
		return nil, err
	}
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	info = partialInfo{fmt.Sprintf("%x", id), m.AssetSHA}
	name := ".np1cc-update-" + info.ID + ".part"
	f, err := unix.Openat(fd, name, flags|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if err := durableJSON(path, info); err != nil {
		unix.Close(f)
		unix.Unlinkat(fd, name, 0)
		return nil, err
	}
	return os.NewFile(uintptr(f), name), nil
}

func freeBytesAt(fd int) (int64, error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return 0, err
	}
	return int64(fs.Bavail) * int64(fs.Bsize), nil
}

func recordSpaceFailure(path, version string, legacy bool, err error) {
	var failure *spaceFailure
	if !errors.As(err, &failure) {
		if !errors.Is(err, unix.ENOSPC) {
			return
		}
		failure = &spaceFailure{Kind: "internal-full"}
	}
	failure.Version, failure.Legacy = version, legacy
	if err := durableFile(path, 0644, func(w io.Writer) error { return json.NewEncoder(w).Encode(failure) }); err != nil {
		log.Printf("reporting update space failure: %v", err)
	}
}

type fullArchive struct {
	onSD bool
	*zip.Reader
	io.Closer
}

func (d device) downloadFull(ctx context.Context, item candidate, wifi bool) (*fullArchive, error) {
	m := item.meta.Full
	job(ctx).stage("storage")
	needed := d.installBytes(m)
	available, err := freeBytes(d.file("."))
	if err != nil {
		return nil, err
	}
	if err := requireSpace(needed, available); err != nil {
		return nil, err
	}
	// A recorder change needs the verified ZIP again on the next boot,
	// when the removable card might not be present.
	var dir, part *os.File
	needsBoot := d.recorderNeedsBoot(item.meta)
	if !needsBoot {
		if card, e := openSDDirectory(sdMount); e == nil {
			part, e = d.partial(card, true, m, updateReserve)
			if e == nil {
				dir = card
			} else {
				card.Close()
			}
		}
	} else if t := job(ctx); t != nil {
		t.applySeconds = 0
	}
	sd := dir != nil
	if !sd {
		dir, err = os.Open(d.file("."))
		if err != nil {
			return nil, err
		}
		part, err = d.partial(dir, false, m, needed)
		if err != nil {
			dir.Close()
			var failure *spaceFailure
			if !needsBoot && errors.As(err, &failure) {
				failure.ArchiveSize = m.AssetSize
			}
			return nil, err
		}
	}
	defer dir.Close()
	archive, err := d.fetchFullArchive(ctx, item, wifi, dir, part, sd, runFetchChild)
	if err != nil {
		log.Printf("fetching full archive: %v", err)
		return nil, archiveFailure(err, sd)
	}
	return archive, nil
}

const (
	archiveTimeout = 60 * time.Minute
	archiveIdle    = 2 * time.Minute
)

var (
	errArchiveIdle      = errors.New("配備ファイルの転送が停止しました")
	errArchiveTimeout   = errors.New("配備ファイルの取得時間を超過しました")
	errArchiveIntegrity = errors.New("配備ファイルのサイズまたはハッシュが一致しません")
	errArchiveTransfer  = errors.New("配備ファイルのダウンロードに失敗しました")
)

func archiveFailure(err error, onSD bool) error {
	switch {
	case errors.Is(err, errArchiveIdle):
		return &spaceFailure{Kind: "download-idle"}
	case errors.Is(err, errArchiveTimeout):
		return &spaceFailure{Kind: "download-timeout"}
	case errors.Is(err, errArchiveTransfer):
		return &spaceFailure{Kind: "download"}
	case errors.Is(err, errArchiveIntegrity), errors.Is(err, zip.ErrFormat), errors.Is(err, zip.ErrChecksum):
		return &spaceFailure{Kind: "archive-integrity"}
	}
	if errors.Is(err, unix.ENOSPC) {
		if onSD {
			return &spaceFailure{Kind: "sd-full"}
		}
		return &spaceFailure{Kind: "internal-full"}
	}
	return &spaceFailure{Kind: "archive"}
}

type offsetKey struct{}

// Preserve write errors even if the child only reports a broken pipe.

type archiveWriter struct {
	io.Writer
	idle *time.Timer
	err  error
}

func (a *archiveWriter) Write(data []byte) (int, error) {
	n, err := a.Writer.Write(data)
	if n > 0 {
		a.idle.Reset(archiveIdle)
	}
	if err != nil {
		a.err = err
	}
	return n, err
}

func (d device) fetchFullArchive(ctx context.Context, item candidate, wifi bool, dir, part *os.File, sd bool, fetch downloadFunc) (*fullArchive, error) {
	m := item.meta.Full
	write := func(w *os.File) error {
		hash := sha256.New()
		// Refresh only on bytes actually written, independent of UI progress sampling.
		deadline, stop := context.WithTimeoutCause(ctx, archiveTimeout, errArchiveTimeout)
		defer stop()
		transfer, cancel := context.WithCancelCause(deadline)
		defer cancel(nil)
		idle := time.AfterFunc(archiveIdle, func() { cancel(errArchiveIdle) })
		defer idle.Stop()
		sink := &archiveWriter{Writer: w, idle: idle}
		written := &countingWriter{Writer: io.MultiWriter(sink, hash)}
		storage := "internal"
		if sd {
			storage = "sd"
		}
		prefix, err := io.Copy(hash, io.LimitReader(w, m.AssetSize+1))
		if err != nil {
			return err
		}
		if prefix > m.AssetSize {
			return errArchiveIntegrity
		}
		written.n = prefix
		progress := job(ctx).download(written, "archive", m.AssetSize, storage)
		if pw, ok := progress.(*progressWriter); ok && prefix > 0 {
			pw.done = prefix
			pw.tracker.last.Done = prefix
			pw.tracker.report(pw.tracker.now())
		}
		for attempt := 0; written.n < m.AssetSize; attempt++ {
			offset := written.n
			err = fetch(context.WithValue(transfer, offsetKey{}, offset), wifi, item.fullURL, m.AssetSize, progress)
			if sink.err != nil || transfer.Err() != nil || written.n >= m.AssetSize {
				break
			}
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			if attempt >= 4 {
				break
			}
			// Never append a full HTTP 200 body to a previous prefix.
			if errors.Is(err, errRangeUnsupported) {
				file := w
				if e := file.Truncate(0); e != nil {
					return e
				}
				if _, e := file.Seek(0, io.SeekStart); e != nil {
					return e
				}
				written.n = 0
				hash.Reset()
				progress = job(ctx).download(written, "archive", m.AssetSize, storage)
			}
			if err != nil && written.n == 0 && !errors.Is(err, errRangeUnsupported) && !errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			select {
			case <-transfer.Done():
				return context.Cause(transfer)
			case <-time.After(time.Second << attempt):
			}
		}
		if sink.err != nil {
			return sink.err
		}
		if cause := context.Cause(transfer); cause != nil {
			log.Printf("archive download stopped after %d of %d bytes: %v", written.n, m.AssetSize, cause)
			return cause
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errArchiveTransfer, err)
		}
		if written.n != m.AssetSize || fmt.Sprintf("%x", hash.Sum(nil)) != m.AssetSHA {
			return errArchiveIntegrity
		}
		return nil
	}
	fd := int(dir.Fd())
	keep := false
	opened := false
	defer func() {
		if !opened {
			part.Close()
		}
		if !keep {
			_ = unix.Unlinkat(fd, part.Name(), 0)
			_ = os.Remove(d.partialPath(sd))
		}
	}()
	err := write(part)
	if syncErr := part.Sync(); syncErr != nil {
		return nil, syncErr
	}
	if err != nil {
		partial, _ := part.Stat()
		keep = errors.Is(err, errArchiveTransfer) || errors.Is(err, errArchiveIdle) || errors.Is(err, errArchiveTimeout) || errors.Is(err, context.Canceled)
		keep = keep && partial != nil && partial.Size() > 0 && partial.Size() < m.AssetSize
		return nil, err
	}
	z, err := zip.NewReader(part, m.AssetSize)
	if err != nil {
		return nil, err
	}
	if !sd {
		if err := unix.Renameat(fd, part.Name(), fd, "candidate-full.zip"); err != nil {
			return nil, err
		}
		if err := dir.Sync(); err != nil {
			return nil, err
		}
	}
	opened = true
	return &fullArchive{Reader: z, Closer: part, onSD: sd}, nil
}
