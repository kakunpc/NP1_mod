package plate

import (
	"bufio"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/np1-control-center/ncc/internal/config"
)

// The edit index is an atomic overlay on the sensor's append-only journals.
// An empty root is a tombstone, including for a retried mobile/sensor snapshot.
type manualEdit struct {
	Day  string `json:"day"`
	Root string `json:"root,omitempty"`
}

var ErrSelection = errors.New("記録が変わりました。一覧を更新して選び直してください")
var ErrEditStore = errors.New("記録の編集情報を読み取れません")

func (s *Store) editPath() string { return filepath.Join(s.dir, "record-edits.json") }
func (s *Store) loadEdits() {
	s.edits = map[string]manualEdit{}
	b, err := os.ReadFile(s.editPath())
	if os.IsNotExist(err) {
		return
	}
	if err != nil || json.Unmarshal(b, &s.edits) != nil {
		s.edits = nil
		return
	}
	for id, e := range s.edits {
		if !recordIDPat.MatchString(id) || !dayPattern.MatchString(e.Day) || (e.Root != "" && s.edits[e.Root].Root != e.Root) {
			s.edits = nil
			return
		}
	}
}

func (s *Store) deleted(id string) bool {
	e, ok := s.edits[id]
	return ok && e.Root == ""
}

// Sources returns the individual observations underlying a displayed row.
func (r Record) Sources() []Record {
	if len(r.sources) > 0 {
		return r.sources
	}
	return []Record{r}
}

func manualRecord(group []Record) Record {
	sort.Slice(group, func(i, j int) bool { return encounterOrder(group[i], group[j]) })
	out := group[0]
	out.EncounterID = ""
	out.Matches = append([]Match{}, out.Matches...)
	out.sources = group
	out.MergedCount = len(group)
	for _, r := range group {
		if r.Location != nil {
			out.MergedLocations = append(out.MergedLocations, *r.Location)
		}
	}
	// A blank never displaces a read. Confidence is stored per observation,
	// not per character. For ties prefer more evidence, then the earlier read.
	best := func(get func(Reading) string) string {
		var winner *Record
		for i := range group {
			r := &group[i]
			if get(r.Reading) == "" {
				continue
			}
			if winner == nil || r.Reading.Confidence > winner.Reading.Confidence ||
				(r.Reading.Confidence == winner.Reading.Confidence && (r.EvidenceReads > winner.EvidenceReads ||
					(r.EvidenceReads == winner.EvidenceReads && r.Sightings > winner.Sightings))) {
				winner = r
			}
		}
		if winner == nil {
			return ""
		}
		return get(winner.Reading)
	}
	for _, r := range group[1:] {
		end, image := out.LastSeen, out.ImageID
		combineTrack(&out, r)
		if end.After(out.LastSeen) {
			out.LastSeen = end
		}
		out.EvidenceReads += r.EvidenceReads
		if out.ImageID != image {
			out.ImageWidth, out.ImageHeight = r.ImageWidth, r.ImageHeight
		}
		if r.Source != "android" {
			out.Source = ""
		}
	}
	out.Reading.Number = best(func(r Reading) string { return r.Number })
	out.Reading.Region = best(func(r Reading) string { return r.Region })
	out.Reading.Class = best(func(r Reading) string { return r.Class })
	out.Reading.Kana = best(func(r Reading) string { return r.Kana })
	out.Display = out.Reading.Display()
	return out
}

// Include the other days of a manual group even when a query only covers
// the first day. Only import its members, never unrelated rows from that day.
func (s *Store) projectEdits(byID map[string]Record, q Query, edits map[string]manualEdit) ([]Record, error) {
	if edits == nil {
		return nil, ErrEditStore
	}
	if len(edits) == 0 {
		return projectEncounters(byID), nil
	}
	days := map[string]bool{}
	for _, e := range edits {
		day := edits[e.Root].Day
		if e.Root != "" && day >= q.From && day <= q.To && (e.Day < q.From || e.Day > q.To) {
			days[e.Day] = true
		}
	}
	for day := range days {
		extra := map[string]Record{}
		if err := readDay(filepath.Join(s.recordsDir(), day+".jsonl"), extra); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		for id, r := range extra {
			if _, ok := byID[id]; !ok && edits[id].Root != "" {
				byID[id] = r
			}
		}
	}
	groups := map[string][]Record{}
	for id, r := range byID {
		if e, ok := edits[id]; ok {
			delete(byID, id)
			if e.Root != "" {
				groups[e.Root] = append(groups[e.Root], r)
			}
		}
	}
	rows := projectEncounters(byID)
	for root, group := range groups {
		day := edits[root].Day
		if day >= q.From && day <= q.To {
			rows = append(rows, manualRecord(group))
		}
	}
	return rows, nil
}

// When retention removes the first day of a group, index the surviving
// observations under their earliest remaining day.
func retainedEdits(edits map[string]manualEdit, cutoff string) map[string]manualEdit {
	keep := map[string]manualEdit{}
	roots := map[string]string{}
	for id, e := range edits {
		if e.Day < cutoff {
			continue
		}
		keep[id] = e
		if e.Root != "" && edits[e.Root].Day < cutoff {
			prev := roots[e.Root]
			if prev == "" || e.Day < edits[prev].Day || (e.Day == edits[prev].Day && id < prev) {
				roots[e.Root] = id
			}
		}
	}
	for id, e := range keep {
		if root := roots[e.Root]; root != "" {
			e.Root = root
			keep[id] = e
		}
	}
	return keep
}

type EditTarget struct {
	ID          string `json:"id"`
	Day         string `json:"day"`
	MergedCount int    `json:"mergedCount,omitempty"`
}

type EditResult struct {
	Record  *Record  `json:"record,omitempty"`
	Warning string   `json:"warning,omitempty"`
	IDs     []string `json:"-"`
}

// Edit operates on complete displayed rows, including automatic encounters.
// Persist the full membership in one rename before changing any source file.
func (s *Store) Edit(targets []EditTarget, merge bool) (EditResult, error) {
	var result EditResult
	if len(targets) == 0 || len(targets) > 200 || merge && len(targets) < 2 {
		return result, ErrSelection
	}
	s.editMu.Lock()
	defer s.editMu.Unlock()
	days := map[string]bool{}
	wanted := map[string]EditTarget{}
	for _, t := range targets {
		if !recordIDPat.MatchString(t.ID) || !dayPattern.MatchString(t.Day) || wanted[t.ID].ID != "" {
			return result, ErrSelection
		}
		days[t.Day] = true
		wanted[t.ID] = t
	}
	var parts []Record
	for day := range days {
		if _, err := time.Parse("2006-01-02", day); err != nil {
			return result, ErrSelection
		}
		rows, err := s.ListAll(Query{From: day, To: day})
		if err != nil {
			return result, err
		}
		for _, row := range rows {
			if target, ok := wanted[row.ID]; ok && target.Day == day && target.MergedCount == row.MergedCount {
				parts = append(parts, row.Sources()...)
				delete(wanted, row.ID)
			}
		}
	}
	if len(wanted) != 0 {
		return result, ErrSelection
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.edits)
	root := ""
	if merge {
		combined := manualRecord(parts)
		root = combined.ID
		result.Record = &combined
	}
	for _, r := range parts {
		next[r.ID] = manualEdit{Day: Day(r.FirstSeen), Root: root}
		result.IDs = append(result.IDs, r.ID)
	}
	if err := config.Atomic(s.editPath(), next); err != nil {
		return EditResult{}, err
	}
	s.edits = next
	if !merge {
		affected := map[string]bool{}
		for _, r := range parts {
			delete(s.open, r.ID)
			affected[Day(r.FirstSeen)] = true
			if r.Imported {
				if err := os.Remove(s.archivePath(Day(r.FirstSeen), r.ID)); err != nil && !os.IsNotExist(err) {
					result.Warning = "一覧から削除しましたが、取り込んだ詳細情報を消去できませんでした"
				}
			}
		}
		for day := range affected {
			if err := s.purgeDeleted(day); err != nil {
				result.Warning = "一覧から削除しましたが、保存ファイルの一部を消去できませんでした"
			}
		}
	}
	return result, nil
}

// Discard all revisions of the deleted IDs while preserving every other
// journal line, even one this version does not understand.
func (s *Store) purgeDeleted(day string) error {
	path := filepath.Join(s.recordsDir(), day+".jsonl")
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(s.recordsDir(), ".purge-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	images := map[string]bool{}
	writer := bufio.NewWriter(out)
	scan := bufio.NewScanner(in)
	scan.Buffer(nil, maxRecordLine)
	for scan.Scan() {
		var row struct {
			ID    string `json:"id"`
			Image string `json:"imageId"`
		}
		if json.Unmarshal(scan.Bytes(), &row) == nil && s.deleted(row.ID) {
			if row.Image != "" {
				images[row.Image] = true
			}
			continue
		}
		if _, err = writer.Write(scan.Bytes()); err != nil {
			return err
		}
		if err = writer.WriteByte('\n'); err != nil {
			return err
		}
	}
	if err = writer.Flush(); err != nil {
		return err
	}
	if err = scan.Err(); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	if err = in.Close(); err != nil {
		return err
	}
	if err = os.Rename(out.Name(), path); err != nil {
		return err
	}
	var failed error
	for id := range images {
		if img, e := s.ImagePath(id); e == nil {
			if e = os.Remove(img); e != nil && !errors.Is(e, os.ErrNotExist) {
				failed = e
			}
		}
	}
	return failed
}

func (s *Store) ManuallyEdited(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.edits[id]
	return ok
}
