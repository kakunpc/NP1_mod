package update

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

// The signed target always describes every file, including the files omitted
// from the delta. Do not mutate a cached candidate or the signed fallback.
func (d device) selectArchive(c candidate, source string) candidate {
	p := c.meta.Full
	if p == nil {
		return c
	}
	c.Size = p.AssetSize
	if p.Delta == nil || c.deltaURL == "" {
		return c
	}
	hash, err := fileHash(source, maxBinary)
	if err != nil || !slices.Contains(p.Delta.From, hash) {
		return c
	}
	for _, i := range p.Delta.Reuse {
		spec := p.Files[i]
		if !d.canReuse(spec) {
			return c
		}
	}
	delta := *p
	delta.AssetSize, delta.AssetSHA, delta.usingDelta = p.Delta.Size, p.Delta.SHA, true
	c.fullURL, c.meta.Full, c.Size = c.deltaURL, &delta, delta.AssetSize
	return c
}

func (d device) canReuse(spec fullFile) bool {
	dest := d.fullDestinations(spec.Path, unitDir)[0]
	return fileMatches(dest.path, spec.SHA, spec.Size)
}

func (p *fullManifest) retained(i int) bool {
	if !p.usingDelta || p.Delta == nil {
		return false
	}
	_, found := slices.BinarySearch(p.Delta.Reuse, i)
	return found
}

// A nil entry is permitted only for a signed reuse index checked before
// installation. Copy locally when a second destination or mode must change.
func (d device) installMember(dest fullDestination, entry *zip.File, spec fullFile, uid string, owner bool) error {
	if entry != nil {
		return installFullFile(dest, entry, spec, uid, owner)
	}
	if matchesDestination(dest, spec) {
		return nil
	}
	source := d.fullDestinations(spec.Path, unitDir)[0].path
	if !fileMatches(source, spec.SHA, spec.Size) {
		return errors.New("差分更新の再利用元が変更されました")
	}
	if err := copyPlateFile(source, dest.path, dest.mode); err != nil {
		return err
	}
	if !matchesDestination(dest, spec) {
		return errors.New("差分更新のコピーを検証できません")
	}
	return nil
}

// Older launchers preserve the pre-update application, which can differ
// from the updater. Only fall back to the updater when that copy is absent.
func (d device) handoffSource() string {
	previous := d.file("previous.ncc")
	if _, err := os.Lstat(previous); !os.IsNotExist(err) {
		return previous
	}
	return filepath.Join(d.base, "bin/ncc-updater")
}
