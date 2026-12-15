package plate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestManualEditAcrossDays(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	at := time.Date(2026, 1, 1, 23, 59, 50, 0, jst)
	if err := os.MkdirAll(s.imagesDir(), 0700); err != nil {
		t.Fatal(err)
	}
	var targets []EditTarget
	for i, id := range []string{"pt-test-001", "pt-test-002", "pt-test-003", "pt-test-004"} {
		ts := at.Add([]time.Duration{0, 2, 15, 30}[i] * time.Second)
		r := Record{ID: id, FirstSeen: ts, LastSeen: ts.Add(time.Second), Sightings: 2, Reading: Reading{Region: "地域A", Number: "1111", Confidence: .7}, ImageID: id, ImageQuality: i, ImageWidth: 100 + i, Location: &Location{At: ts, Lat: 35, Lon: 139}}
		switch i {
		case 1:
			r.EncounterID = "pt-test-001"
			r.Reading.Kana = "あ"
		case 2:
			r.Reading = Reading{Class: "500", Number: "2222", Confidence: .96}
			r.Matches = []Match{{RuleID: "test"}}
		case 3:
			r.Reading.Region = "地域B"
			r.Reading.Confidence = .8
		}
		if err := s.appendRecord(r); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.imagesDir(), id+".jpg"), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if i != 1 {
			targets = append(targets, EditTarget{ID: id, Day: Day(ts)})
		}
	}
	for _, bad := range [][]EditTarget{targets[:1], {targets[0], targets[0]}, {targets[0], {ID: "missing-123", Day: Day(at)}}} {
		if _, err := s.Edit(bad, true); !errors.Is(err, ErrSelection) {
			t.Fatal(err)
		}
	}
	result, err := s.Edit([]EditTarget{targets[1], targets[0]}, true)
	if err != nil {
		t.Fatal(err)
	}
	r := result.Record
	if r.ID != targets[0].ID || r.MergedCount != 3 || r.Sightings != 6 || r.Reading.Region != "地域A" || r.Reading.Kana != "あ" || r.Reading.Number != "2222" || r.Reading.Class != "500" || r.ImageWidth != 102 || len(r.MergedLocations) != 3 || !r.FirstSeen.Equal(at) || !r.LastSeen.Equal(at.Add(16*time.Second)) {
		t.Fatalf("merge: %+v", r)
	}
	s = NewStore(dir)
	rows, err := s.ListAll(Query{From: Day(at), To: Day(at), MatchedOnly: true, Text: "2222"})
	if err != nil || len(rows) != 1 || len(rows[0].Sources()) != 3 {
		t.Fatalf("persisted: %v %v", rows, err)
	}
	second := targets[1].Day
	rows, err = s.ListAll(Query{From: second, To: second})
	if err != nil || len(rows) != 1 || rows[0].ID != targets[2].ID {
		t.Fatalf("duplicate: %v %v", rows, err)
	}
	if _, err = s.Edit(targets[:1], false); !errors.Is(err, ErrSelection) {
		t.Fatal("stale delete accepted")
	}
	targets[0].MergedCount = 3
	result, err = s.Edit(targets[:1], false)
	if err != nil || result.Warning != "" || len(result.IDs) != 3 {
		t.Fatalf("delete: %v %v", result, err)
	}
	s = NewStore(dir)
	for _, id := range result.IDs {
		if !s.deleted(id) {
			t.Fatal("missing tombstone")
		}
		if _, err = s.ImagePath(id); !os.IsNotExist(err) {
			t.Fatal("image remains")
		}
	}
	if _, err = s.ImagePath(targets[2].ID); err != nil {
		t.Fatal(err)
	}
	rows, err = s.ListAll(Query{From: Day(at), To: second})
	if err != nil || len(rows) != 1 || rows[0].ID != targets[2].ID {
		t.Fatalf("remaining: %v %v", rows, err)
	}
}

func TestManualOverlappingReads(t *testing.T) {
	at := time.Now()
	a := Record{ID: "pt-test-001", FirstSeen: at, LastSeen: at.Add(time.Minute), Reading: Reading{Region: "A", Kana: "あ", Confidence: .9}}
	b := Record{ID: "pt-test-002", FirstSeen: at.Add(time.Second), LastSeen: at.Add(2 * time.Second), Reading: Reading{Region: "B", Confidence: .9}, EvidenceReads: 3}
	got := manualRecord([]Record{b, a})
	if got.Reading.Region != "B" || got.Reading.Kana != "あ" || !got.LastSeen.Equal(a.LastSeen) {
		t.Fatal(got)
	}
}

func TestManualRetentionAndReMerge(t *testing.T) {
	at := time.Date(2026, 1, 1, 1, 0, 0, 0, jst)
	s := NewStore(t.TempDir())
	s.clock = func() time.Time { return at.AddDate(0, 0, 3) }
	var targets []EditTarget
	for i, id := range []string{"pt-test-001", "pt-test-002", "pt-test-003"} {
		ts := at.AddDate(0, 0, i)
		r := Record{ID: id, FirstSeen: ts, LastSeen: ts, Sightings: 1, Reading: Reading{Number: "1234"}}
		if err := s.appendRecord(r); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, EditTarget{ID: id, Day: Day(ts)})
	}
	if _, err := s.Edit(targets[:2], true); err != nil {
		t.Fatal(err)
	}
	targets[0].MergedCount = 2
	result, err := s.Edit([]EditTarget{targets[2], targets[0]}, true)
	if err != nil || result.Record.MergedCount != 3 {
		t.Fatal(result, err)
	}
	if _, err := s.Prune(Settings{RetentionDays: 2}); err != nil {
		t.Fatal(err)
	}
	rows, err := NewStore(s.dir).ListAll(Query{From: targets[1].Day, To: targets[1].Day})
	if err != nil || len(rows) != 1 || rows[0].ID != targets[1].ID || rows[0].MergedCount != 2 {
		t.Fatal(rows, err)
	}
}

func TestManualDeleteActiveTrackAndRetry(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	at := time.Now().Add(-time.Minute)
	d := Detection{At: at, Reading: Reading{Number: "1234", Confidence: .98}, Box: [4]int{20, 20, 100, 35},
		Track: &TrackSpan{ID: "pt-live-001", LastSeen: at.Add(time.Second), Frames: 3, Support: 3}}
	settings := DefaultSettings()
	if out, err := s.Ingest(d, settings, nil); err != nil || !out.New {
		t.Fatal(out, err)
	}
	if _, err := s.Edit([]EditTarget{{ID: d.Track.ID, Day: Day(at)}}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	d.Track.Update = true
	d.Track.LastSeen = at.Add(5 * time.Second)
	d.Track.Frames = 5
	s = NewStore(dir)
	if out, err := s.Ingest(d, settings, nil); err != nil || out.Skipped != "deleted" {
		t.Fatal(out, err)
	}
	if rows, err := s.ListAll(Query{From: Day(at), To: Day(at)}); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}
