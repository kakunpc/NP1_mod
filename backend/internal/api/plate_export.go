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
	Record        plate.Record                  `json:"record"`
	Sources       []plate.Record                `json:"sources,omitempty"`
	Images        []string                      `json:"images"`
	MissingImages []string                      `json:"missingImageIds,omitempty"`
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

func exportImages(ctx context.Context, z *zip.Writer, store *plate.Store, records []plate.Record) (map[string]string, error) {
	paths := map[string]string{}
	for _, row := range records {
		for _, source := range row.Sources() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			id := source.ImageID
			if _, seen := paths[id]; id == "" || seen {
				continue
			}
			paths[id] = ""
			path, err := store.ImagePath(id)
			if err != nil {
				continue
			}
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			name := "images/" + id + ".jpg"
			dst, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			if err == nil {
				_, err = io.Copy(dst, f)
			}
			f.Close()
			if err != nil {
				return nil, err
			}
			paths[id] = name
		}
	}
	return paths, nil
}

func (s *Server) writePlateExport(ctx context.Context, w io.Writer, q plate.Query, records []plate.Record) error {
	z := zip.NewWriter(w)
	images, err := exportImages(ctx, z, s.plates.store, records)
	if err != nil {
		return err
	}
	var catalog adapters.RecordingCatalog
	var catalogOK bool
	if len(records) > 0 {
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
	shared := numbershare.Results(filepath.Dir(s.plates.dir))
	data, err := z.Create("records.json")
	if err != nil {
		return err
	}
	if _, err = io.WriteString(data, "["); err != nil {
		return err
	}
	enc := json.NewEncoder(data)
	cache := new(exportDay)
	for i, r := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := plateExportRow{Record: r, Images: []string{}, Track: []trips.TrackPoint{}, Recordings: []plateRecording{}}
		sources := r.Sources()
		if len(sources) > 1 {
			row.Sources = sources
		}
		for _, source := range sources {
			if id := source.ImageID; id != "" {
				if name := images[id]; name != "" {
					row.Images = append(row.Images, name)
				} else {
					row.MissingImages = append(row.MissingImages, id)
				}
			}
		}
		if len(sources) > 1 {
			for _, source := range sources {
				if result, ok := shared[source.ID]; ok {
					if row.SourceResults == nil {
						row.SourceResults = map[string]numbershare.Result{}
					}
					row.SourceResults[source.ID] = result
				}
			}
		}
		if value, ok := shared[r.ID]; ok && r.MergedCount == 0 {
			row.NumberShare = &value
		}
		s.exportTrack(ctx, cache, &row)
		if r.Source != "android" && len(row.Track) == 0 {
			row.TrackPartial = true
		}
		if r.Source != "android" {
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
		if i > 0 {
			if _, err = io.WriteString(data, ","); err != nil {
				return err
			}
		}
		if err = enc.Encode(row); err != nil {
			return err
		}
	}
	if _, err = io.WriteString(data, "]"); err != nil {
		return err
	}
	manifest, err := z.Create("manifest.json")
	if err != nil {
		return err
	}
	if err = json.NewEncoder(manifest).Encode(map[string]any{
		"schemaVersion": 1, "from": q.From, "to": q.To, "timezone": "Asia/Tokyo", "recordCount": len(records),
		"catalogAvailable": catalogOK, "catalogTruncated": catalog.Truncated, "pendingFiles": catalog.PendingFiles, "unreadableFiles": catalog.UnreadableFiles,
		"description": "records.json に検出記録、統合元、走行軌跡、録画情報を保存。startSeconds / endSeconds は各録画の先頭からの秒数。画像は images/ 内。動画本体は含みません。",
	}); err != nil {
		return err
	}
	return z.Close()
}

func (s *Server) exportPlates(w http.ResponseWriter, r *http.Request) {
	values, ok := strictQuery(w, r, "from", "to")
	if !ok {
		return
	}
	q := plate.Query{From: values.Get("from"), To: values.Get("to")}
	from, err1 := trips.TrackDate(q.From)
	to, err2 := trips.TrackDate(q.To)
	if err1 != nil || err2 != nil || from.After(to) || to.Sub(from) > 366*24*time.Hour {
		fail(w, 400, "INVALID_PERIOD", "エクスポート期間を確認してください")
		return
	}
	records, err := s.plates.store.ListAll(q)
	if err != nil {
		fail(w, 503, "STORAGE_UNAVAILABLE", "記録を読み取れませんでした")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="np1-plates-`+q.From+"_"+q.To+`.zip"`)
	if err = s.writePlateExport(r.Context(), w, q, records); err != nil {
		// Never present a truncated archive as a completed download.
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) editPlates(merge bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Records []plate.EditTarget `json:"records"`
		}
		if !decode(w, r, &body) {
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
