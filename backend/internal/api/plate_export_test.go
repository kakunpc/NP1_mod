package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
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
	var photo bytes.Buffer
	if err := jpeg.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.plates.dir, "images", img), photo.Bytes(), 0600); err != nil {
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
	if len(row.Sources) != 2 || len(row.Images) != 1 || len(row.MissingImages) != 1 || !bytes.Equal(read("images/"+img), photo.Bytes()) || !json.Valid(read("manifest.json")) {
		t.Fatalf("archive: %+v", row)
	}
	if len(row.Track) != 6 || !row.Track[2].At.Equal(when(2)) || row.TrackPartial {
		t.Fatalf("track: %+v", row)
	}
	if len(row.Recordings) != 2 || row.Recordings[0].Name != "first.mp4" || row.Recordings[0].StartSeconds != 5 || row.Recordings[0].EndSeconds != 8 || row.Recordings[1].StartSeconds != 0 || row.Recordings[1].EndSeconds != 2 {
		t.Fatalf("clips: %+v", row.Recordings)
	}
	postZIP := func(data []byte, token string, code int) plate.ImportResult {
		t.Helper()
		req, err := http.NewRequest("POST", ts.URL+"/api/v1/plate/records/import", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", ts.URL)
		req.Header.Set("Content-Type", "application/zip")
		req.Header.Set("X-Request-ID", "fixture")
		req.Header.Set("X-CSRF-Token", token)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var result plate.ImportResult
		content := check(resp, code)
		if code == 200 && json.Unmarshal(content, &result) != nil {
			t.Fatal("invalid response")
		}
		return result
	}
	postZIP(b, "", 403)
	postZIP([]byte("broken"), csrf, 400)
	if got := postZIP(b, csrf, 200); got.Imported != 0 || got.Skipped != 1 {
		t.Fatal(got)
	}
	targets[0].MergedCount = 2
	check(request(t, c, ts, "POST", path+"delete", csrf, map[string]any{"records": targets[:1]}), 200)
	check(request(t, c, ts, "GET", path+targets[0].ID+"/image", "", nil), 404)
	remaining, err := s.plates.store.ListAll(plate.Query{From: day, To: day})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("delete: %v %v", remaining, err)
	}
	if got := postZIP(b, csrf, 200); got.Imported != 1 || got.Images != 1 || got.Skipped != 0 {
		t.Fatal(got)
	}
	if got := postZIP(b, csrf, 200); got.Skipped != 1 || got.Imported != 0 {
		t.Fatal(got)
	}
	restored, err := plate.NewStore(s.plates.dir).ListAll(plate.Query{From: day, To: day})
	if err != nil || len(restored) != 1 || !restored[0].Imported || restored[0].MergedCount != 2 || len(restored[0].Sources()) != 2 {
		t.Fatal(restored, err)
	}
	track := check(request(t, c, ts, "GET", path+targets[0].ID+"/track?day="+day, "", nil), 200)
	var report struct{ Points []trips.TrackPoint }
	if json.Unmarshal(track, &report) != nil || len(report.Points) != 6 {
		t.Fatal(string(track))
	}
	if !bytes.Equal(check(request(t, c, ts, "GET", path+targets[0].ID+"/image", "", nil), 200), photo.Bytes()) {
		t.Fatal("lost photo")
	}
	again := check(request(t, c, ts, "GET", path+"export?all=true", "", nil), 200)
	z, err = zip.NewReader(bytes.NewReader(again), int64(len(again)))
	if err != nil {
		t.Fatal(err)
	}
	var imported []plateExportRow
	if json.Unmarshal(read("records.json"), &imported) != nil || len(imported) != 1 || len(imported[0].Recordings) != 2 || len(imported[0].Track) != 6 || len(imported[0].Images) != 1 {
		t.Fatalf("round trip: %v", imported)
	}
	check(request(t, c, ts, "POST", path+"delete", csrf, map[string]any{"records": targets[:1]}), 200)
	var details plateDetails
	if err := s.plates.store.ArchiveDetails(day, targets[0].ID, &details); err != nil || len(details.Track) > 0 {
		t.Fatal(details, err)
	}

}

func TestPlateDeleteSelection(t *testing.T) {
	s, ts, c, csrf := plateFixture(t, &fakeSensor{})
	dir := s.plates.dir
	for _, sub := range []string{"images", "records"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var targets []plate.EditTarget
	start := time.Date(2026, 1, 1, 14, 58, 0, 0, time.UTC)
	for i := 0; i < 201; i++ {
		at := start.Add(time.Duration(i) * time.Second)
		id := fmt.Sprintf("pt-%045d", i)
		r := plate.Record{ID: id, FirstSeen: at, LastSeen: at, ImageID: id, Sightings: 1, Reading: plate.Reading{Number: "1234"}}
		day := plate.Day(at)
		f, err := os.OpenFile(filepath.Join(dir, "records", day+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewEncoder(f).Encode(r)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "images", id+".jpg"), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, plate.EditTarget{ID: id, Day: day})
	}
	post := func(rows []plate.EditTarget, want int) {
		t.Helper()
		resp := request(t, c, ts, "POST", "/plate/records/delete", csrf, map[string]any{"records": rows})
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("delete %d: got %d want %d", len(rows), resp.StatusCode, want)
		}
	}
	post(nil, 409)
	post(targets, 409)
	post([]plate.EditTarget{targets[0], targets[0]}, 409)
	stale := targets[199]
	stale.MergedCount = 2
	post([]plate.EditTarget{targets[0], stale}, 409)
	check := func(want int) {
		t.Helper()
		rows, err := s.plates.store.ListAll(plate.Query{From: targets[0].Day, To: targets[200].Day})
		if err != nil || len(rows) != want || want == 1 && rows[0].ID != targets[200].ID {
			t.Fatalf("remaining %d: %v", len(rows), err)
		}
		for i, target := range targets {
			_, err := os.Stat(filepath.Join(dir, "images", target.ID+".jpg"))
			if want == 1 && i < 200 {
				if !os.IsNotExist(err) {
					t.Fatalf("image %d still present", i)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}
	check(201)
	post(targets[:200], 200)
	check(1)
}

func TestPlateSelectiveExportAllDays(t *testing.T) {
	s, ts, c, _ := plateFixture(t, &fakeSensor{})
	dir := filepath.Join(s.plates.dir, "records")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i, year := range []int{2023, 2026} {
		at := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
		var data bytes.Buffer
		for j := 0; j < 2; j++ {
			id := fmt.Sprintf("pt-year-%d-%d", i, j)
			r := plate.Record{ID: id, FirstSeen: at.Add(time.Duration(j) * time.Second), LastSeen: at.Add(time.Duration(j) * time.Second), Sightings: 1, ImageID: id, ImageNote: "photo", Reading: plate.Reading{Number: "1234"}, Location: &plate.Location{At: at, Lat: 35, Lon: 139}, Matches: []plate.Match{{RuleName: "demo"}}, Speech: "spoken"}
			if err := json.NewEncoder(&data).Encode(r); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, plate.Day(at)+".jsonl"), data.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.plates.store.Edit([]plate.EditTarget{{ID: fmt.Sprintf("pt-year-%d-0", i), Day: plate.Day(at)}, {ID: fmt.Sprintf("pt-year-%d-1", i), Day: plate.Day(at)}}, true); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/plate/records/export?"
	for _, query := range []string{"all=true&from=2026-01-01", "all=true&images=maybe", "from=2023-01-01&to=2026-01-01", "all=true&track=false&track=true"} {
		resp := request(t, c, ts, "GET", path+query, "", nil)
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatal(query, resp.StatusCode)
		}
	}
	resp := request(t, c, ts, "GET", path+"all=true&images=false&location=false&track=false&recordings=false&share=false&matches=false", "", nil)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(err, resp.StatusCode)
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) != 2 {
		t.Fatal(err)
	}
	f, err := z.Open("records.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []plateExportRow
	if err := json.NewDecoder(f).Decode(&rows); err != nil || len(rows) != 2 {
		t.Fatal(err, rows)
	}
	for _, row := range rows {
		if len(row.Sources) != 2 || len(row.Track)+len(row.Recordings)+len(row.Images)+len(row.MissingImages) != 0 || row.TrackPartial || row.NumberShare != nil {
			t.Fatal(row)
		}
		for _, r := range append(row.Sources, row.Record) {
			if r.Reading.Number != "1234" || r.ImageID != "" || r.ImageNote != "" || r.Location != nil || len(r.MergedLocations) > 0 || len(r.Matches) > 0 || r.Speech != "" {
				t.Fatal(r)
			}
		}
	}
}

func TestPlateImportInvalidBatchLeavesNoRecords(t *testing.T) {
	s, _, _, _ := plateFixture(t, &fakeSensor{})
	now := time.Now()
	good := plate.Record{ID: "pt-synth-01", Reading: plate.Reading{Number: "1234"}, Sightings: 1, FirstSeen: now, LastSeen: now}
	for _, tc := range []string{"invalid row", "duplicate", "bad jpeg", "unexpected path", "truncated"} {
		t.Run(tc, func(t *testing.T) {
			var data bytes.Buffer
			z := zip.NewWriter(&data)
			add := func(name string, b []byte) {
				f, err := z.Create(name)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.Write(b); err != nil {
					t.Fatal(err)
				}
			}
			bad := good
			bad.ID = "pt-synth-02"
			switch tc {
			case "invalid row":
				bad.ID = "../invalid"
			case "duplicate":
				bad.ID = good.ID
			case "bad jpeg":
				bad.ImageID = bad.ID
				add("images/"+bad.ID+".jpg", []byte("not jpeg"))
			case "unexpected path":
				add("../test", []byte("bad"))
			}
			add("manifest.json", []byte(`{"schemaVersion":1,"timezone":"Asia/Tokyo","recordCount":2}`))
			rows, _ := json.Marshal([]plateExportRow{{Record: good}, {Record: bad}})
			if tc == "truncated" {
				rows = rows[:len(rows)-1]
			}
			add("records.json", rows)
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := s.readPlateZIP(t.Context(), &data); err == nil {
				t.Fatal("accepted invalid archive")
			}
			remaining, err := s.plates.store.ListAll(plate.Query{From: plate.Day(now), To: plate.Day(now)})
			if err != nil || len(remaining) != 0 {
				t.Fatal(remaining, err)
			}
		})
	}
}
