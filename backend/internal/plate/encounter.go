package plate

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The source box is in the 1920x1080 camera frame. After two and a half
// minutes with no detection there is too little evidence of continuous travel.
const encounterGap = 150 * time.Second
const encounterRetention = encounterGap + 30*time.Second

func encounterKey(r Record) string {
	if r.EncounterID != "" {
		return r.EncounterID
	}
	return r.ID
}

func encounterFieldsAgree(a, b Reading) bool {
	return (a.Region == "" || b.Region == "" || a.Region == b.Region) &&
		(a.Class == "" || b.Class == "" || a.Class == b.Class) &&
		(a.Kana == "" || b.Kana == "" || a.Kana == b.Kana)
}

// sameVehicleGap bounds how long a plate may go unseen and still continue
// the same encounter. Within a minute, the same serial on a different car is
// rare, while the same car often drops out of view behind traffic or glare.
const sameVehicleGap = 60 * time.Second

// followsSameSerial joins an encounter when the same serial of three or more
// digits returns within sameVehicleGap and no optional field disagrees.
func followsSameSerial(a, b Record) bool {
	gap := b.FirstSeen.Sub(a.LastSeen)
	return len(b.Reading.Number) >= 3 && a.Reading.Number == b.Reading.Number &&
		gap > 0 && gap <= sameVehicleGap && encounterFieldsAgree(a.Reading, b.Reading)
}

// followsFastFragment recognizes, in history written by older versions, the
// short track IDs produced when a nearby plate crosses the frame faster than
// geometry-only assignment can follow it. Only that repair uses it. The
// serial alone is not sufficient: time, row, scale and physically possible
// motion must all agree, and at least one side must actually be a short
// fragment. Simultaneous identical serials therefore remain separate.
func followsFastFragment(a, b Record) bool {
	gap := b.FirstSeen.Sub(a.LastSeen)
	if len(a.Reading.Number) < 3 || a.Reading.Number != b.Reading.Number || gap <= 0 || gap > 600*time.Millisecond ||
		min(a.Reading.Confidence, b.Reading.Confidence) < .80 || !encounterFieldsAgree(a.Reading, b.Reading) {
		return false
	}
	aDuration, bDuration := a.LastSeen.Sub(a.FirstSeen), b.LastSeen.Sub(b.FirstSeen)
	if !((a.Sightings <= 2 && aDuration <= 500*time.Millisecond) ||
		(b.Sightings <= 2 && bDuration <= 500*time.Millisecond)) {
		return false
	}
	ab, bb := a.Box, b.Box
	if min(ab[2], ab[3], bb[2], bb[3]) <= 0 ||
		max(ab[2], bb[2])*5 > min(ab[2], bb[2])*8 || max(ab[3], bb[3])*5 > min(ab[3], bb[3])*9 {
		return false
	}
	ax, ay := float64(2*ab[0]+ab[2])/2, float64(2*ab[1]+ab[3])/2
	bx, by := float64(2*bb[0]+bb[2])/2, float64(2*bb[1]+bb[3])/2
	seconds := gap.Seconds()
	return math.Abs(bx-ax) <= 70+480*seconds && math.Abs(by-ay) <= 25+180*seconds
}

func (s *Store) follows(a, b Record) bool {
	if _, edited := s.edits[a.ID]; edited {
		return false
	}
	return followsSameSerial(a, b)
}

// repairFastFragmentEncounters upgrades records written by an older process
// before the fast-fragment rule existed. It only adds explicit membership;
// source records remain independently recoverable in the append-only journal.
func repairFastFragmentEncounters(records map[string]Record) []Record {
	ordered := make([]Record, 0, len(records))
	for _, record := range records {
		ordered = append(ordered, record)
	}
	sort.Slice(ordered, func(i, j int) bool { return encounterOrder(ordered[i], ordered[j]) })
	processed := make([]Record, 0, len(ordered))
	changed := []Record{}
	for _, next := range ordered {
		if next.EncounterID == "" && strings.HasPrefix(next.ID, "pt-") {
			candidate := ""
			ambiguous := false
			for _, prior := range processed {
				if prior.ID == next.ID || !strings.HasPrefix(prior.ID, "pt-") || !followsFastFragment(prior, next) {
					continue
				}
				key := encounterKey(prior)
				if candidate != "" && candidate != key {
					ambiguous = true
					break
				}
				candidate = key
			}
			if candidate != "" && !ambiguous {
				next.EncounterID = candidate
				records[next.ID] = next
				changed = append(changed, next)
			}
		}
		processed = append(processed, next)
	}
	return changed
}

func (s *Store) encounterMembers(key string, next Record) []Record {
	group := []Record{next}
	for _, r := range s.open {
		if r.ID != next.ID && encounterKey(*r) == key {
			group = append(group, *r)
		}
	}
	return group
}

func (s *Store) registerEncounter(next *Record) {
	// Keep each append independently retryable: membership and the new
	// track snapshot are written together. Never infer links on a list query.
	if next.EncounterID != "" {
		for _, r := range s.open {
			if r.ID != next.ID && encounterKey(*r) == next.EncounterID &&
				(r.Reading.Number != next.Reading.Number || !encounterFieldsAgree(r.Reading, next.Reading) ||
					(!next.FirstSeen.After(r.LastSeen) && !r.FirstSeen.After(next.LastSeen))) {
				next.EncounterID = ""
				break
			}
		}
		return
	}
	var candidate string
	for _, r := range s.open {
		if r.EncounterID == next.ID {
			return
		}
		if r.ID == next.ID || !strings.HasPrefix(r.ID, "pt-") ||
			r.Reading.Number != next.Reading.Number {
			continue
		}
		// A group root cannot become its own descendant. Two simultaneous
		// registrations can be identical serials on two different cars.
		if !next.FirstSeen.After(r.LastSeen) && !r.FirstSeen.After(next.LastSeen) {
			return
		}
		if !s.follows(*r, *next) {
			continue
		}
		key := encounterKey(*r)
		if candidate != "" && candidate != key {
			return
		}
		candidate = key
	}
	if candidate != "" {
		// Do not jump over a more recent, incompatible member of the same
		// encounter just because one earlier track matched the new plate.
		var last *Record
		for _, r := range s.open {
			if encounterKey(*r) == candidate {
				if !encounterFieldsAgree(r.Reading, next.Reading) || !next.FirstSeen.After(r.LastSeen) {
					return
				}
				if last == nil || r.LastSeen.After(last.LastSeen) {
					last = r
				}
			}
		}
		if last != nil && s.follows(*last, *next) {
			next.EncounterID = candidate
		}
	}
}

func encounterOrder(a, b Record) bool {
	if a.FirstSeen.Equal(b.FirstSeen) {
		return a.ID < b.ID
	}
	return a.FirstSeen.Before(b.FirstSeen)
}

func combineTrack(out *Record, p Record) {
	out.LastSeen = p.LastSeen
	out.Sightings += p.Sightings
	out.Reading.Confidence = max(out.Reading.Confidence, p.Reading.Confidence)
	if out.Reading.Region == "" {
		out.Reading.Region = p.Reading.Region
	}
	if out.Reading.Class == "" {
		out.Reading.Class = p.Reading.Class
	}
	if out.Reading.Kana == "" {
		out.Reading.Kana = p.Reading.Kana
	}
	if out.Location == nil {
		out.Location = p.Location
	}
	if out.Speech == "" {
		out.Speech = p.Speech
	}
	if p.ImageID != "" && (out.ImageID == "" || p.ImageQuality > out.ImageQuality) {
		out.ImageQuality = p.ImageQuality
		out.ImageID, out.Box, out.ImageNote = p.ImageID, p.Box, p.ImageNote
	}
	for _, m := range p.Matches {
		found := false
		for _, have := range out.Matches {
			if have.RuleID == m.RuleID {
				found = true
				break
			}
		}
		if !found {
			out.Matches = append(out.Matches, m)
		}
	}
	out.Display = out.Reading.Display()
}

// Project explicit memberships only. If the sensor later corrects the root,
// its revised serial, fields and interval can split a previously linked group.
func summarizeEncounter(group []Record, wanted string) (rows []Record, selected Record) {
	sort.Slice(group, func(i, j int) bool { return encounterOrder(group[i], group[j]) })
	var current Record
	var hasWanted bool
	for _, source := range group {
		if current.ID != "" && (source.Reading.Number != current.Reading.Number ||
			!encounterFieldsAgree(current.Reading, source.Reading) || !source.FirstSeen.After(current.LastSeen) ||
			source.FirstSeen.Sub(current.LastSeen) > encounterGap) {
			rows = append(rows, current)
			if hasWanted {
				selected = current
			}
			current = Record{}
			hasWanted = false
		}
		if current.ID == "" {
			current = source
			current.EncounterID = ""
			if len(group) > 1 {
				current.Matches = append([]Match{}, source.Matches...)
			}
		} else {
			combineTrack(&current, source)
		}
		if wanted == "" {
			current.sources = append(current.sources, source)
		}
		hasWanted = hasWanted || source.ID == wanted
	}
	rows = append(rows, current)
	if hasWanted {
		selected = current
	}
	return rows, selected
}

func projectEncounters(records map[string]Record) []Record {
	out := make([]Record, 0, len(records))
	groups := map[string][]Record{}
	for _, r := range records {
		if r.EncounterID != "" {
			groups[r.EncounterID] = append(groups[r.EncounterID], r)
		}
	}
	for id, r := range records {
		if r.EncounterID != "" {
			if _, ok := records[r.EncounterID]; !ok {
				r.EncounterID = ""
				out = append(out, r)
			}
			continue
		}
		if children := groups[id]; len(children) > 0 {
			rows, _ := summarizeEncounter(append(children, r), "")
			out = append(out, rows...)
		} else {
			out = append(out, r)
		}
	}
	return out
}

// Return the same encounter to alerts and sharing that List returns to the UI.
func (s *Store) encounterRecord(next Record) Record {
	group := s.encounterMembers(encounterKey(next), next)
	if len(group) == 1 {
		return next
	}
	_, r := summarizeEncounter(group, next.ID)
	return r
}

// A query starting after midnight can contain a child before reading its root.
// Only pull members of these specific encounters from preceding days.
func (s *Store) loadEncounterRoots(day time.Time, records map[string]Record) error {
	missing := map[string]bool{}
	for _, r := range records {
		if r.EncounterID != "" {
			if _, ok := records[r.EncounterID]; !ok {
				missing[r.EncounterID] = true
			}
		}
	}
	for len(missing) > 0 {
		day = day.AddDate(0, 0, -1)
		prior := map[string]Record{}
		err := readDay(filepath.Join(s.recordsDir(), Day(day)+".jsonl"), prior)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, r := range prior {
			if missing[encounterKey(r)] {
				records[r.ID] = r
			}
		}
		for id := range missing {
			if _, ok := records[id]; ok {
				delete(missing, id)
			}
		}
	}
	return nil
}
