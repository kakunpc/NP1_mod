package plate

import (
	"bytes"
	"errors"
	"fmt"
	jpegcodec "image/jpeg"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var ErrMobileInput = errors.New("スマホの認識データを確認してください")
var mobileID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type MobileObservation struct {
	Revision  int       `json:"revision,omitempty"`
	LastSeen  time.Time `json:"lastSeen,omitempty"`
	Receiver  string    `json:"receiver"`
	Event     string    `json:"event"`
	At        time.Time `json:"at"`
	Reading   Reading   `json:"reading"`
	Box       [4]int    `json:"box"` // Same 1920 x 1080 coordinate space as local records.
	Location  *Location `json:"location,omitempty"`
	Sightings int       `json:"sightings"`
	JPEG      []byte    `json:"jpeg"`
}

func (s *Store) ImportMobile(m MobileObservation, settings Settings) (Record, error) {
	r := Normalize(m.Reading)
	x, y, w, h := m.Box[0], m.Box[1], m.Box[2], m.Box[3]
	now := s.clock()
	last := m.LastSeen
	if last.IsZero() {
		last = m.At
	}
	if m.Revision < 0 || int64(m.Revision) > 1<<31-1 || last.Before(m.At) || last.After(now.Add(5*time.Minute)) {
		return Record{}, ErrMobileInput
	}
	if !mobileID.MatchString(m.Event) || m.At.After(now.Add(5*time.Minute)) || Day(m.At) < Day(now.AddDate(0, 0, -settings.RetentionDays)) ||
		!r.Readable() || r.Confidence != m.Reading.Confidence || !printable(r.Region) || utf8.RuneCountInString(r.Region) > 8 ||
		(r.Class != "" && (!classPattern.MatchString(r.Class) || strings.ContainsRune(r.Class, '*'))) ||
		(r.Kana != "" && (utf8.RuneCountInString(r.Kana) != 1 || !printable(r.Kana))) ||
		m.Sightings < 1 || m.Sightings > 10000 || x < 0 || y < 0 || x >= 1920 || y >= 1080 || w < 1 || h < 1 || w > 1920-x || h > 1080-y {
		return Record{}, ErrMobileInput
	}
	if l := m.Location; l != nil && (l.Lat < -90 || l.Lat > 90 || l.Lon < -180 || l.Lon > 180 || l.At.IsZero() || l.At.Sub(m.At).Abs() > time.Minute || (l.AccuracyM != nil && *l.AccuracyM < 0)) {
		return Record{}, ErrMobileInput
	}
	cfg, e := jpegcodec.DecodeConfig(bytes.NewReader(m.JPEG))
	if e != nil || len(m.JPEG) > 2<<20 || cfg.Width > 2048 || cfg.Height > 2048 || cfg.Width*cfg.Height > 2100000 {
		return Record{}, ErrMobileInput
	}
	if _, e = jpegcodec.Decode(bytes.NewReader(m.JPEG)); e != nil {
		return Record{}, ErrMobileInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := "mob-" + m.Event
	if s.deleted(id) {
		return Record{ID: id}, nil
	}
	known := map[string]Record{}
	if e = readDay(filepath.Join(s.recordsDir(), Day(m.At)+".jsonl"), known); e != nil && !errors.Is(e, os.ErrNotExist) {
		return Record{}, e
	}
	old, exists := known[id]
	if exists {
		if m.Revision <= old.MobileRevision {
			return old, nil
		}
		if old.Reading.Number != r.Number || !old.FirstSeen.Equal(m.At) || last.Before(old.LastSeen) ||
			m.Sightings < old.Sightings {
			return Record{}, ErrMobileInput
		}
	}
	record := Record{ID: id, Source: "android", ImageWidth: cfg.Width, ImageHeight: cfg.Height, FirstSeen: m.At, LastSeen: last, MobileRevision: m.Revision, Sightings: m.Sightings, Reading: r, Display: r.Display(), Box: m.Box, Location: m.Location, Matches: []Match{}}
	if exists {
		record.Matches, record.Speech = old.Matches, old.Speech
	}
	record.addRuleMatches(settings)
	imageID := id
	if m.Revision > 0 {
		imageID = fmt.Sprintf("%s-%x", id, m.Revision)
	}
	record.ImageID, record.ImageNote = s.saveImage(imageID, id, func(string) ([]byte, error) { return m.JPEG, nil })
	if record.ImageID == "" {
		return Record{}, errors.New(record.ImageNote)
	}
	if err := s.appendRecord(record); err != nil {
		if path, imageErr := s.ImagePath(record.ImageID); imageErr == nil {
			_ = os.Remove(path)
		}
		return Record{}, err
	}
	return record, nil
}
