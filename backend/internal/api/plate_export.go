package api

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/np1-control-center/ncc/internal/adapters"
	"github.com/np1-control-center/ncc/internal/numbershare"
	"github.com/np1-control-center/ncc/internal/plate"
	"github.com/np1-control-center/ncc/internal/trips"
)

type plateRecording struct {
	adapters.RecordingClip
	StartSeconds float64 `json:"startSeconds"`
	EndSeconds   float64 `json:"endSeconds"`
}
type plateExportRow struct {
	Record        plate.Record   `json:"record"`
	Sources       []plate.Record `json:"sources,omitempty"`
	Images        []string       `json:"images"`
	MissingImages []string       `json:"missingImageIds,omitempty"`
	plateDetails
}

type plateDetails struct {
	Track         []trips.TrackPoint            `json:"track"`
	TrackPartial  bool                          `json:"trackPartial,omitempty"`
	Recordings    []plateRecording              `json:"recordings"`
	SourceResults map[string]numbershare.Result `json:"sourceNumberShare,omitempty"`
	NumberShare   *numbershare.Result           `json:"numberShare,omitempty"`
}

type exportDay struct {
	day     string
	points  []trips.TrackPoint
	partial bool
}

// Reuse the same retained and SD-card fixes as the map. Hold only one
// day of GPS in memory and keep genuine gaps as separate segments.
func (s *Server) exportTrack(ctx context.Context, cache *exportDay, row *plateExportRow) {
	r := row.Record
	if r.Source == "android" {
		return
	}
	start, _ := trips.TrackDate(plate.Day(r.FirstSeen))
	for day := start; !day.After(r.LastSeen) && ctx.Err() == nil; day = day.AddDate(0, 0, 1) {
		date := plate.Day(day)
		if date != cache.day {
			report, code, _ := s.readRecordedTrack(ctx, day, day.AddDate(0, 0, 1).Add(-time.Nanosecond), date, url.Values{"date": {date}}, false)
			*cache = exportDay{date, report.Points, code != "" || report.SourceTruncated}
		}
		row.TrackPartial = row.TrackPartial || cache.partial
		i := sort.Search(len(cache.points), func(i int) bool { return !cache.points[i].At.Before(r.FirstSeen) })
		offset := 0
		if len(row.Track) > 0 {
			offset = row.Track[len(row.Track)-1].Segment + 1
		}
		for ; i < len(cache.points) && !cache.points[i].At.After(r.LastSeen); i++ {
			p := cache.points[i]
			p.Segment += offset
			row.Track = append(row.Track, p)
		}
	}
}

func (s *Server) exportCatalog(ctx context.Context) (adapters.RecordingCatalog, bool) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://broker/recordings", nil)
	resp, err := s.client.Do(req)
	if err != nil {
		return adapters.RecordingCatalog{}, false
	}
	defer resp.Body.Close()
	var result struct {
		Data adapters.RecordingCatalog `json:"data"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&result) != nil || result.Data.Clips == nil {
		return adapters.RecordingCatalog{}, false
	}
	return result.Data, true
}

type exportFields struct {
	Images     bool `json:"images"`
	Location   bool `json:"location"`
	Track      bool `json:"track"`
	Recordings bool `json:"recordings"`
	Share      bool `json:"share"`
	Matches    bool `json:"matches"`
}

func (fields exportFields) filter(r plate.Record) plate.Record {
	if !fields.Images {
		r.ImageID, r.ImageNote, r.ImageWidth, r.ImageHeight, r.ImageQuality, r.Box = "", "", 0, 0, 0, [4]int{}
	}
	if !fields.Location {
		r.Location, r.MergedLocations = nil, nil
	}
	if !fields.Matches {
		r.Matches, r.Speech = []plate.Match{}, ""
	}
	return r
}

func (s *Server) writePlateExport(ctx context.Context, w io.Writer, q plate.Query, days []string, fields exportFields) error {
	z := zip.NewWriter(w)
	images := map[string]string{}
	var catalog adapters.RecordingCatalog
	var catalogOK bool
	if fields.Recordings && len(days) > 0 {
		catalog, catalogOK = s.exportCatalog(ctx)
	}
	// Index by the days each file intersects, including midnight overlaps.
	clips := map[string][]adapters.RecordingClip{}
	for _, c := range catalog.Clips {
		if !c.EndAt.After(c.StartAt) {
			continue
		}
		first, last := plate.Day(c.StartAt), plate.Day(c.EndAt.Add(-time.Nanosecond))
		clips[first] = append(clips[first], c)
		if last != first {
			clips[last] = append(clips[last], c)
		}
	}
	var shared map[string]numbershare.Result
	if fields.Share {
		shared = numbershare.Results(filepath.Dir(s.plates.dir))
	}
	data, err := z.Create("records.json")
	if err != nil {
		return err
	}
	if _, err = io.WriteString(data, "["); err != nil {
		return err
	}
	enc := json.NewEncoder(data)
	cache := new(exportDay)
	count := 0
	for _, day := range days {
		records, err := s.plates.store.ListAll(plate.Query{From: day, To: day})
		if err != nil {
			return err
		}
		for _, r := range records {
			if err := ctx.Err(); err != nil {
				return err
			}
			row := plateExportRow{Record: fields.filter(r), Images: []string{}, plateDetails: plateDetails{Track: []trips.TrackPoint{}, Recordings: []plateRecording{}}}
			sources := r.Sources()
			for _, source := range sources {
				if len(sources) > 1 {
					row.Sources = append(row.Sources, fields.filter(source))
				}
				if id := source.ImageID; fields.Images && id != "" {
					if _, seen := images[id]; !seen {
						if path, e := s.plates.store.ImagePath(id); e == nil {
							images[id] = path
						}
					}
					if images[id] != "" {
						row.Images = append(row.Images, "images/"+id+".jpg")
					} else {
						row.MissingImages = append(row.MissingImages, id)
					}
				}
			}
			if r.Imported {
				details, e := s.plateArchiveDetails(r)
				if e != nil {
					return e
				}
				if fields.Share {
					row.NumberShare, row.SourceResults = details.NumberShare, details.SourceResults
				}
				if fields.Track {
					row.Track, row.TrackPartial = details.Track, details.TrackPartial
				}
				if fields.Recordings {
					row.Recordings = details.Recordings
				}
			}
			if !r.Imported && len(sources) > 1 {
				for _, source := range sources {
					if result, ok := shared[source.ID]; ok {
						if row.SourceResults == nil {
							row.SourceResults = map[string]numbershare.Result{}
						}
						row.SourceResults[source.ID] = result
					}
				}
			}
			if value, ok := shared[r.ID]; ok && !r.Imported && r.MergedCount == 0 {
				row.NumberShare = &value
			}
			if fields.Track && !r.Imported {
				s.exportTrack(ctx, cache, &row)
			}
			if fields.Track && r.Source != "android" && len(row.Track) == 0 {
				row.TrackPartial = true
			}
			if fields.Recordings && !r.Imported && r.Source != "android" {
				seen := map[string]bool{}
				start, _ := trips.TrackDate(plate.Day(r.FirstSeen))
				for day := start; !day.After(r.LastSeen) && ctx.Err() == nil; day = day.AddDate(0, 0, 1) {
					for _, c := range clips[plate.Day(day)] {
						if seen[c.ID] || c.StartAt.After(r.LastSeen) || !c.EndAt.After(r.FirstSeen) {
							continue
						}
						seen[c.ID] = true
						row.Recordings = append(row.Recordings, plateRecording{c, max(0, r.FirstSeen.Sub(c.StartAt).Seconds()), min(c.EndAt.Sub(c.StartAt).Seconds(), r.LastSeen.Sub(c.StartAt).Seconds())})
					}
				}
				sort.SliceStable(row.Recordings, func(i, j int) bool { return row.Recordings[i].StartAt.Before(row.Recordings[j].StartAt) })
			}
			if count > 0 {
				if _, err = io.WriteString(data, ","); err != nil {
					return err
				}
			}
			count++
			if err = enc.Encode(row); err != nil {
				return err
			}
		}
	}
	if _, err = io.WriteString(data, "]"); err != nil {
		return err
	}
	for id, path := range images {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		dst, err := z.CreateHeader(&zip.FileHeader{Name: "images/" + id + ".jpg", Method: zip.Store})
		if err == nil {
			_, err = io.Copy(dst, f)
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	manifest, err := z.Create("manifest.json")
	if err != nil {
		return err
	}
	if err = json.NewEncoder(manifest).Encode(map[string]any{
		"schemaVersion": 1, "from": q.From, "to": q.To, "timezone": "Asia/Tokyo", "recordCount": count, "included": fields,
		"catalogAvailable": catalogOK, "catalogTruncated": catalog.Truncated, "pendingFiles": catalog.PendingFiles, "unreadableFiles": catalog.UnreadableFiles,
		"description": "records.json に検出記録と選択した情報を保存。startSeconds / endSeconds は各録画の先頭からの秒数。画像は images/ 内。動画本体は含みません。",
	}); err != nil {
		return err
	}
	return z.Close()
}

func (s *Server) exportPlates(w http.ResponseWriter, r *http.Request) {
	values, ok := strictQuery(w, r, "from", "to", "all", "images", "location", "track", "recordings", "share", "matches")
	if !ok {
		return
	}
	var fields exportFields
	for key, dest := range map[string]*bool{"images": &fields.Images, "location": &fields.Location, "track": &fields.Track, "recordings": &fields.Recordings, "share": &fields.Share, "matches": &fields.Matches} {
		if values.Has(key) && values.Get(key) != "true" && values.Get(key) != "false" {
			fail(w, 400, "INVALID_QUERY", "出力項目を確認してください")
			return
		}
		*dest = values.Get(key) != "false"
	}
	q := plate.Query{From: values.Get("from"), To: values.Get("to")}
	all := values.Get("all") == "true"
	from, e1 := trips.TrackDate(q.From)
	to, e2 := trips.TrackDate(q.To)
	if all && (values.Has("from") || values.Has("to")) || !all && (values.Has("all") || e1 != nil || e2 != nil || from.After(to) || to.Sub(from) > 366*24*time.Hour) {
		fail(w, 400, "INVALID_PERIOD", "エクスポート期間を確認してください")
		return
	}
	days, err := s.plates.store.RecordDays()
	if err != nil {
		fail(w, 503, "STORAGE_UNAVAILABLE", "記録を読み取れませんでした")
		return
	}
	name := q.From + "_" + q.To
	if all {
		name = "all"
		if len(days) > 0 {
			q.From, q.To = days[len(days)-1], days[0]
		}
	} else {
		selected := days[:0]
		for _, day := range days {
			if day >= q.From && day <= q.To {
				selected = append(selected, day)
			}
		}
		days = selected
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="np1-plates-`+name+`.zip"`)
	if err = s.writePlateExport(r.Context(), w, q, days, fields); err != nil {
		// Never present a truncated archive as a completed download.
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) editPlates(merge bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Records []plate.EditTarget `json:"records"`
		}
		// Allow 200 targets with 48-byte IDs, dates and merge counts.
		if !decodeLimit(w, r, &body, 24*1024) {
			return
		}
		p := s.plates
		p.sharingMu.Lock()
		defer p.sharingMu.Unlock()
		result, err := p.store.Edit(body.Records, merge)
		if errors.Is(err, plate.ErrSelection) {
			fail(w, 409, "INVALID_SELECTION", err.Error())
			return
		}
		if err != nil {
			fail(w, 503, "STORAGE_UNAVAILABLE", "記録を変更できませんでした")
			return
		}
		if err = s.numberShare.ReconcileLocalEdit(result.IDs, result.Record); err != nil {
			result.Warning += " 送信待ちの更新に失敗しました。共有タブを確認してください。"
		}
		action := "plate.records.delete"
		if merge {
			action = "plate.records.merge"
		}
		s.audit(action, "accepted")
		jsonOut(w, 200, result)
	}
}
