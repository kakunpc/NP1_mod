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

// Pin the mounted filesystem. Never create an archive in the empty mountpoint
// on internal flash. An anonymous, open file also survives a path replacement.
func openSDArchive(mount string, size int64) (*os.File, error) {
	dir, err := unix.Open(mount, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	var parent, card unix.Stat_t
	var fs unix.Statfs_t
	if unix.Stat(filepath.Dir(mount), &parent) != nil || unix.Fstat(dir, &card) != nil || parent.Dev == card.Dev ||
		unix.Fstatfs(dir, &fs) != nil || fs.Flags&unix.ST_RDONLY != 0 || int64(fs.Bavail)*int64(fs.Bsize) < size+updateReserve {
		return nil, errors.New("更新用に書き込めるSDカードがないか、空き容量が足りません")
	}
	return temporaryArchive(dir)
}

func temporaryArchive(dir int) (*os.File, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	name := fmt.Sprintf(".np1cc-update-%x.tmp", id)
	fd, err := unix.Openat(dir, name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	if err := unix.Unlinkat(dir, name, 0); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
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
	var sd *os.File
	needsBoot := d.recorderNeedsBoot(item.meta)
	if !needsBoot {
		sd, _ = openSDArchive(sdMount, m.AssetSize)
	} else if t := job(ctx); t != nil {
		// Waiting for the next boot cannot be timed.
		t.applySeconds = 0
	}
	if sd == nil {
		if available < needed+m.AssetSize {
			failure := &spaceFailure{Needed: needed + m.AssetSize, Available: available}
			if !needsBoot {
				failure.ArchiveSize = m.AssetSize
			}
			return nil, failure
		}
	}
	archive, err := d.fetchFullArchive(ctx, item, wifi, sd, runFetchChild)
	if err != nil {
		log.Printf("fetching full archive: %v", err)
		return nil, archiveFailure(err, sd != nil)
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

// A failing child may hide ENOSPC behind a generic download error.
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

func (d device) fetchFullArchive(ctx context.Context, item candidate, wifi bool, sd *os.File, fetch downloadFunc) (*fullArchive, error) {
	m := item.meta.Full
	write := func(w io.Writer) error {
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
		if sd != nil {
			storage = "sd"
		}
		err := fetch(transfer, wifi, item.fullURL, m.AssetSize, job(ctx).download(written, "archive", m.AssetSize, storage))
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
	if sd != nil {
		err := write(sd)
		if err == nil {
			err = sd.Sync()
		}
		if err == nil {
			var z *zip.Reader
			z, err = zip.NewReader(sd, m.AssetSize)
			if err == nil {
				return &fullArchive{Reader: z, Closer: sd, onSD: true}, nil
			}
		}
		sd.Close()
		return nil, err
	}
	path := d.file("candidate-full.zip")
	if err := durableFile(path, 0600, write); err != nil {
		return nil, err
	}
	z, err := zip.OpenReader(path)
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return &fullArchive{Reader: &z.Reader, Closer: z}, nil
}
