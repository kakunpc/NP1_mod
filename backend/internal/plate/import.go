package plate

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/np1-control-center/ncc/internal/config"
)

var ErrArchive = errors.New("NP1CCのエクスポートファイルを確認してください")

type ImportResult struct {
	Imported int `json:"imported"`
	Skipped  int `json:"skipped"`
	Images   int `json:"images"`
}

type ImportRow struct {
	Record  Record
	Sources []Record
	Details []byte
}

// Use the configured image volume for the transient ZIP and JPEGs.
func (s *Store) ImportTemp() (*os.File, error) {
	dir := s.externalImages
	if dir == "" {
		dir = s.dir
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	return os.CreateTemp(dir, ".plate-import-*")
}

func (s *Store) archivePath(day, id string) string {
	return filepath.Join(s.dir, "archive", day+"_"+id+".json.gz")
}

func (s *Store) ArchiveDetails(day, id string, dst any) error {
	if !dayPattern.MatchString(day) || !recordIDPat.MatchString(id) {
		return ErrArchive
	}
	f, err := os.Open(s.archivePath(day, id))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer z.Close()
	return json.NewDecoder(io.LimitReader(z, 8<<20)).Decode(dst)
}

func validImport(r Record) bool {
	if !recordIDPat.MatchString(r.ID) || r.FirstSeen.IsZero() || r.LastSeen.Before(r.FirstSeen) || !dayPattern.MatchString(Day(r.FirstSeen)) ||
		r.Sightings < 1 || !r.Reading.Readable() || r.Reading.Confidence < 0 || r.Reading.Confidence > 1 || r.Source != "" && r.Source != "android" ||
		r.ImageID != "" && !recordIDPat.MatchString(r.ImageID) {
		return false
	}
	return r.Location == nil || r.Location.Lat >= -90 && r.Location.Lat <= 90 && r.Location.Lon >= -180 && r.Location.Lon <= 180
}

// Include hidden encounter members, not just visible rows, in deduplication.
// While editMu is held the sensor can only append. Recheck just the new
// lines at commit time so a large history does not stall live recognition.
func (s *Store) journalIDs(ids map[string]bool, sizes map[string]int64) error {
	entries, err := os.ReadDir(s.recordsDir())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		st, err := entry.Info()
		if err != nil {
			return err
		}
		offset := sizes[entry.Name()]
		if offset == st.Size() {
			continue
		}
		f, err := os.Open(filepath.Join(s.recordsDir(), entry.Name()))
		if err != nil {
			return err
		}
		scan := bufio.NewScanner(io.NewSectionReader(f, offset, st.Size()-offset))
		scan.Buffer(make([]byte, 4096), maxRecordLine)
		for scan.Scan() {
			var row struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(scan.Bytes(), &row) == nil {
				ids[row.ID] = true
			}
		}
		f.Close()
		if err := scan.Err(); err != nil {
			return err
		}
		sizes[entry.Name()] = st.Size()
	}
	return nil
}

type importFile struct{ temp, dest string }

// Stage all files before modifying the journals. Only the short commit needs
// the sensor lock. Reject an entire displayed group if any member already exists.
func (s *Store) Import(read func(func(ImportRow) error) error, image func(string, io.Writer) error) (ImportResult, error) {
	var result ImportResult
	s.editMu.Lock()
	defer s.editMu.Unlock()
	if err := os.MkdirAll(s.recordsDir(), 0700); err != nil {
		return result, err
	}
	stage, err := os.MkdirTemp(s.dir, ".import-*")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(stage)
	imageDir := s.externalImages
	if imageDir == "" {
		imageDir = s.imagesDir()
		if err = os.MkdirAll(imageDir, 0700); err != nil {
			return result, err
		}
	}
	existing, sizes := map[string]bool{}, map[string]int64{}
	if err := s.journalIDs(existing, sizes); err != nil {
		return result, err
	}
	s.mu.Lock()
	for id := range s.open {
		existing[id] = true
	}
	next := maps.Clone(s.edits)
	s.mu.Unlock()
	if next == nil {
		return result, ErrEditStore
	}
	var files []importFile
	defer func() {
		for _, f := range files {
			_ = os.Remove(f.temp)
		}
	}()
	seen, added, images := map[string]bool{}, map[string]bool{}, map[string]bool{}
	days := map[string]bool{}
	compressor := gzip.NewWriter(io.Discard)
	err = read(func(group ImportRow) error {
		root := group.Record
		if !validImport(root) || root.MergedCount < 0 || root.MergedCount > 0 && root.MergedCount != len(group.Sources) {
			return ErrArchive
		}
		parts := group.Sources
		if len(parts) == 0 {
			parts = []Record{root}
		}
		duplicate, hasRoot := false, false
		for _, r := range parts {
			if !validImport(r) || seen[r.ID] || encounterOrder(r, root) || r.LastSeen.After(root.LastSeen) {
				return ErrArchive
			}
			seen[r.ID] = true
			if r.ID == root.ID && r.FirstSeen.Equal(root.FirstSeen) {
				hasRoot = true
			}
			if existing[r.ID] || next[r.ID].Root != "" {
				duplicate = true
			}
			if r.ImageID != "" {
				if images[r.ImageID] {
					return ErrArchive
				}
				images[r.ImageID] = true
			}
		}
		if !hasRoot {
			return ErrArchive
		}
		if duplicate {
			result.Skipped++
			return nil
		}
		for _, r := range parts {
			added[r.ID] = true
			day := Day(r.FirstSeen)
			delete(next, r.ID)
			r.Imported = true
			r.EncounterID = ""
			r.MergedCount, r.MergedLocations = 0, nil
			r.Display = r.Reading.Display()
			if root.MergedCount > 0 {
				next[r.ID] = manualEdit{Day: day, Root: root.ID}
			} else if r.ID != root.ID {
				r.EncounterID = root.ID
			}
			if r.ImageID != "" {
				if _, err := s.ImagePath(r.ImageID); !os.IsNotExist(err) {
					return ErrArchive
				}
				f, err := os.CreateTemp(imageDir, ".import-*")
				if err != nil {
					return err
				}
				files = append(files, importFile{f.Name(), filepath.Join(imageDir, r.ImageID+".jpg")})
				err = image(r.ImageID, f)
				ce := f.Close()
				if err != nil {
					return err
				}
				if ce != nil {
					return ce
				}
				result.Images++
			}
			line, err := json.Marshal(r)
			if err != nil || len(line)+1 >= maxRecordLine {
				return ErrArchive
			}
			f, err := os.OpenFile(filepath.Join(stage, day), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = f.Write(append(line, '\n'))
			ce := f.Close()
			if err != nil {
				return err
			}
			if ce != nil {
				return ce
			}
			days[day] = true
		}
		if len(group.Details) > 0 {
			dest := s.archivePath(Day(root.FirstSeen), root.ID)
			if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
				return err
			}
			f, err := os.CreateTemp(stage, "details-*")
			if err != nil {
				return err
			}
			files = append(files, importFile{f.Name(), dest})
			compressor.Reset(f)
			_, err = compressor.Write(group.Details)
			if err = errors.Join(err, compressor.Close(), f.Close()); err != nil {
				return err
			}
		}
		result.Imported++
		return nil
	})
	if err != nil || result.Imported == 0 {
		return result, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.journalIDs(existing, sizes); err != nil {
		return result, err
	}
	for id := range added {
		if existing[id] || s.open[id] != nil || s.cand[id] != nil {
			return result, ErrSelection
		}
	}
	offsets := map[string]int64{}
	var created []string
	committed := false
	defer func() {
		if committed {
			return
		}
		for path, size := range offsets {
			_ = os.Truncate(path, size)
		}
		for _, path := range created {
			_ = os.Remove(path)
		}
	}()
	for _, f := range files {
		if _, err := os.Lstat(f.dest); !os.IsNotExist(err) {
			return result, ErrSelection
		}
		if err := os.Rename(f.temp, f.dest); err != nil {
			return result, err
		}
		created = append(created, f.dest)
	}
	for day := range days {
		dest := filepath.Join(s.recordsDir(), day+".jsonl")
		if st, err := os.Lstat(dest); os.IsNotExist(err) {
			created = append(created, dest)
		} else if err != nil || !st.Mode().IsRegular() {
			return result, ErrArchive
		} else {
			offsets[dest] = st.Size()
		}
		if err := appendImport(filepath.Join(stage, day), dest); err != nil {
			return result, err
		}
	}
	if !maps.Equal(next, s.edits) {
		if err := config.Atomic(s.editPath(), next); err != nil {
			return result, err
		}
		s.edits = next
	}
	committed = true
	return result, nil
}

func appendImport(path, dest string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Sync(), out.Close())
}
