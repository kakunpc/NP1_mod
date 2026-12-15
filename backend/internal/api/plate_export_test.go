package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/np1-control-center/ncc/internal/adapters"
	"github.com/np1-control-center/ncc/internal/plate"
	"github.com/np1-control-center/ncc/internal/trips"
)

func TestPlateEditAndPlateExport(t *testing.T) {
	s, ts, c, csrf := plateFixture(t, &fakeSensor{})
	at := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	day := plate.Day(at)
	when := func(seconds int) time.Time { return at.Add(time.Second * time.Duration(seconds)) }
	for _, sub := range []string{"images", "records"} {
		if err := os.MkdirAll(filepath.Join(s.plates.dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var data bytes.Buffer
	var targets []plate.EditTarget
	for i, id := range []string{"pt-test-0001", "pt-test-0002"} {
		r := plate.Record{ID: id, FirstSeen: when(i * 4), LastSeen: when(i*4 + 1), Sightings: 2, ImageID: id, Reading: plate.Reading{Number: "1234", Confidence: .9}}
		if err := json.NewEncoder(&data).Encode(r); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, plate.EditTarget{ID: id, Day: day})
	}
	if err := os.WriteFile(filepath.Join(s.plates.dir, "records", day+".jsonl"), data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	img := targets[0].ID + ".jpg"
	if err := os.WriteFile(filepath.Join(s.plates.dir, "images", img), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	s.client = sensorClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/recordings":
			clips := []adapters.RecordingClip{{ID: "clip1", Name: "first.mp4", StartAt: when(-5), EndAt: when(3)}, {ID: "clip2", Name: "next.mp4", StartAt: when(3), EndAt: when(9)}, {ID: "clip3", Name: "before.mp4", StartAt: when(-8), EndAt: at}}
			jsonOut(w, 200, map[string]any{"data": adapters.RecordingCatalog{Clips: clips}})
		case "/recordings/track":
			var points []trips.TrackPoint
			for i := -1; i <= 6; i++ {
				points = append(points, trips.TrackPoint{At: when(i), Lat: 35, Lon: 139 + float64(i)*.00001})
			}
			jsonOut(w, 200, map[string]any{"data": trips.TrackReport{Points: points}})
		default:
			http.NotFound(w, r)
		}
	}))
	const path = "/plate/records/"
	export := path + "export?from=" + day + "&to=" + day
	check := func(resp *http.Response, code int) []byte {
		t.Helper()
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != code {
			t.Fatalf("want %d, got %d: %v %.200s", code, resp.StatusCode, err, b)
		}
		return b
	}
	guest := &http.Client{Transport: c.Transport}
	check(request(t, guest, ts, "GET", export, "", nil), 401)
	check(request(t, c, ts, "GET", path+"export?from=2026-01-03&to="+day, "", nil), 400)
	body := map[string]any{"records": targets}
	check(request(t, c, ts, "POST", path+"merge", "", body), 403)
	check(request(t, c, ts, "POST", path+"merge", csrf, body), 200)
	check(request(t, c, ts, "POST", path+"merge", csrf, body), 409)
	res := request(t, c, ts, "GET", export, "", nil)
	if res.Header.Get("Content-Type") != "application/zip" || res.Header.Get("Content-Disposition") == "" {
		t.Fatal(res.Header)
	}
	b := check(res, 200)
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		f, err := z.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		content, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}
		return content
	}
	var rows []plateExportRow
	if err = json.Unmarshal(read("records.json"), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("records: %v %v", rows, err)
	}
	row := rows[0]
	if len(row.Sources) != 2 || len(row.Images) != 1 || len(row.MissingImages) != 1 || string(read("images/"+img)) != "fixture" || !json.Valid(read("manifest.json")) {
		t.Fatalf("archive: %+v", row)
	}
	if len(row.Track) != 6 || !row.Track[2].At.Equal(when(2)) || row.TrackPartial {
		t.Fatalf("track: %+v", row)
	}
	if len(row.Recordings) != 2 || row.Recordings[0].Name != "first.mp4" || row.Recordings[0].StartSeconds != 5 || row.Recordings[0].EndSeconds != 8 || row.Recordings[1].StartSeconds != 0 || row.Recordings[1].EndSeconds != 2 {
		t.Fatalf("clips: %+v", row.Recordings)
	}
	targets[0].MergedCount = 2
	check(request(t, c, ts, "POST", path+"delete", csrf, map[string]any{"records": targets[:1]}), 200)
	check(request(t, c, ts, "GET", path+targets[0].ID+"/image", "", nil), 404)
	remaining, err := s.plates.store.ListAll(plate.Query{From: day, To: day})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("delete: %v %v", remaining, err)
	}
}
