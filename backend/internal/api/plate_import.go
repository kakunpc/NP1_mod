package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"regexp"
	"syscall"
	"time"

	"github.com/np1-control-center/ncc/internal/plate"
)

const maxPlateZIP = 1 << 30

var archiveImage = regexp.MustCompile(`^images/[a-z0-9-]{8,48}\.jpg$`)

func (s *Server) importPlates(w http.ResponseWriter, r *http.Request) {
	if !s.plates.importMu.TryLock() {
		fail(w, 409, "IMPORT_BUSY", "別のインポートが進行中です")
		return
	}
	defer s.plates.importMu.Unlock()
	if r.ContentLength > maxPlateZIP {
		fail(w, 413, "FILE_TOO_LARGE", "ZIPは1 GiB以内にしてください")
		return
	}
	// The normal API deadline is for short JSON requests.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(30 * time.Minute))
	defer controller.SetReadDeadline(time.Time{})
	result, err := s.readPlateZIP(r.Context(), http.MaxBytesReader(w, r.Body, maxPlateZIP))
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		fail(w, 413, "FILE_TOO_LARGE", "ZIPは1 GiB以内にしてください")
	case errors.Is(err, syscall.ENOSPC):
		fail(w, 507, "NO_SPACE", "インポート用の空き容量が不足しています")
	case errors.Is(err, plate.ErrArchive):
		fail(w, 400, "INVALID_ARCHIVE", err.Error())
	case errors.Is(err, plate.ErrSelection):
		fail(w, 409, "IMPORT_CONFLICT", "記録が変わりました。もう一度お試しください")
	case err != nil:
		fail(w, 503, "STORAGE_UNAVAILABLE", "記録を取り込めませんでした。空き容量と保存先を確認してください")
	default:
		s.audit("plate.records.import", "accepted")
		jsonOut(w, 200, result)
	}
}

func (s *Server) readPlateZIP(ctx context.Context, src io.Reader) (plate.ImportResult, error) {
	var empty plate.ImportResult
	f, err := s.plates.store.ImportTemp()
	if err != nil {
		return empty, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	n, err := io.Copy(f, src)
	if err != nil {
		return empty, err
	}
	z, err := zip.NewReader(f, n)
	if err != nil || len(z.File) > 50002 {
		return empty, plate.ErrArchive
	}
	files := map[string]*zip.File{}
	var expanded uint64
	for _, entry := range z.File {
		name := entry.Name
		if files[name] != nil || !entry.Mode().IsRegular() {
			return empty, plate.ErrArchive
		}
		limit := uint64(16 << 20)
		switch name {
		case "manifest.json":
			limit = 64 << 10
		case "records.json":
			limit = 256 << 20
		default:
			if !archiveImage.MatchString(name) {
				return empty, plate.ErrArchive
			}
		}
		if entry.UncompressedSize64 > limit {
			return empty, plate.ErrArchive
		}
		expanded += entry.UncompressedSize64
		if expanded > maxPlateZIP+(256<<20) {
			return empty, plate.ErrArchive
		}
		files[name] = entry
	}
	if files["manifest.json"] == nil || files["records.json"] == nil {
		return empty, plate.ErrArchive
	}
	manifest, err := readZIPMember(files["manifest.json"])
	var header struct {
		SchemaVersion int
		RecordCount   int
		Timezone      string
	}
	if err != nil || json.Unmarshal(manifest, &header) != nil || header.SchemaVersion != 1 || header.Timezone != "Asia/Tokyo" || header.RecordCount < 0 {
		return empty, plate.ErrArchive
	}
	read := func(add func(plate.ImportRow) error) error {
		input, err := files["records.json"].Open()
		if err != nil {
			return plate.ErrArchive
		}
		defer input.Close()
		// Bound a single decoder allocation, independently of total archive length.
		limited := &io.LimitedReader{R: input, N: 4 << 20}
		d := json.NewDecoder(limited)
		if token, err := d.Token(); err != nil || token != json.Delim('[') {
			return plate.ErrArchive
		}
		count := 0
		for d.More() {
			if err := ctx.Err(); err != nil {
				return err
			}
			limited.N = 4 << 20
			var row plateExportRow
			if d.Decode(&row) != nil || count >= header.RecordCount {
				return plate.ErrArchive
			}
			count++
			missing := map[string]bool{}
			for _, id := range row.MissingImages {
				missing[id] = true
			}
			checkImage := func(r *plate.Record) error {
				if r.ImageID != "" && files["images/"+r.ImageID+".jpg"] == nil {
					if !missing[r.ImageID] {
						return plate.ErrArchive
					}
					r.ImageID = ""
					r.ImageNote = "エクスポート時に保存画像なし"
				}
				return nil
			}
			if checkImage(&row.Record) != nil {
				return plate.ErrArchive
			}
			for i := range row.Sources {
				if checkImage(&row.Sources[i]) != nil {
					return plate.ErrArchive
				}
			}
			for _, p := range row.Track {
				if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 || p.At.Before(row.Record.FirstSeen) || p.At.After(row.Record.LastSeen) {
					return plate.ErrArchive
				}
			}
			group := plate.ImportRow{Record: row.Record, Sources: row.Sources}
			if len(row.Track) > 0 || len(row.Recordings) > 0 || row.NumberShare != nil || len(row.SourceResults) > 0 {
				group.Details, err = json.Marshal(row.plateDetails)
				if err != nil {
					return plate.ErrArchive
				}
			}
			if err := add(group); err != nil {
				return err
			}
		}
		if token, err := d.Token(); err != nil || token != json.Delim(']') || count != header.RecordCount || limited.N == 0 {
			return plate.ErrArchive
		}
		if d.Decode(new(any)) != io.EOF || limited.N == 0 {
			return plate.ErrArchive
		}
		return ctx.Err()
	}
	image := func(id string, out io.Writer) error {
		entry := files["images/"+id+".jpg"]
		if entry == nil {
			return plate.ErrArchive
		}
		data, err := readZIPMember(entry)
		if err != nil {
			return err
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > 32000000 || !bytes.HasSuffix(data, []byte{0xff, 0xd9}) {
			return plate.ErrArchive
		}
		_, err = out.Write(data)
		return err
	}
	return s.plates.store.Import(read, image)
}

func readZIPMember(f *zip.File) ([]byte, error) {
	in, err := f.Open()
	if err != nil {
		return nil, plate.ErrArchive
	}
	defer in.Close()
	data, err := io.ReadAll(io.LimitReader(in, int64(f.UncompressedSize64)+1))
	if err != nil || uint64(len(data)) != f.UncompressedSize64 {
		return nil, plate.ErrArchive
	}
	return data, nil
}

func (s *Server) plateArchiveDetails(r plate.Record) (plateDetails, error) {
	var details plateDetails
	err := s.plates.store.ArchiveDetails(plate.Day(r.FirstSeen), r.ID, &details)
	return details, err
}

func (s *Server) importedPlateTrack(w http.ResponseWriter, r *http.Request) {
	var details plateDetails
	if err := s.plates.store.ArchiveDetails(r.URL.Query().Get("day"), r.PathValue("id"), &details); err != nil {
		fail(w, 400, "INVALID_RECORD", "取り込んだ軌跡を確認できません")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonOut(w, 200, map[string]any{"points": details.Track})
}
