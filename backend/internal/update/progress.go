package update

import (
	"encoding/json"
	"os"
	"time"
)

// Progress counts only completed work in the named stage. Unknown totals
// remain indeterminate, including while services are switching.
type Progress struct {
	Version            string    `json:"version,omitempty"`
	Stage              string    `json:"stage"`
	Storage            string    `json:"storage,omitempty"`
	Unit               string    `json:"unit,omitempty"`
	Done               int64     `json:"done"`
	Total              int64     `json:"total"`
	Rate               int64     `json:"bytesPerSecond,omitempty"`
	Remaining          int64     `json:"remainingSeconds,omitempty"`
	EstimatedRemaining int64     `json:"estimatedRemainingSeconds,omitempty"`
	Elapsed            int64     `json:"elapsedSeconds"`
	Sampled            time.Time `json:"sampledAt"`
}

func (p Progress) current(now time.Time) *Progress {
	age := now.Sub(p.Sampled)
	if age >= 0 {
		p.Elapsed += int64(age / time.Second)
		p.EstimatedRemaining -= int64(age / time.Second)
		if p.EstimatedRemaining <= p.Remaining {
			p.EstimatedRemaining = 0
		}
	}
	if age < 0 || age > 10*time.Second {
		p.Rate, p.Remaining, p.EstimatedRemaining = 0, 0, 0
	}
	return &p
}

const progressFile = "/run/np1-control-full-update/progress.json"

// The full worker remains alive when the updater and Web services restart.
func FullProgress(version string) *Progress {
	return readProgress(progressFile, version, time.Now())
}

func readProgress(path, version string, now time.Time) *Progress {
	var p Progress
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 2048 || json.Unmarshal(data, &p) != nil {
		return nil
	}
	if p.Version != version || p.Stage == "" || p.Sampled.IsZero() ||
		p.Done < 0 || p.Done > p.Total || p.Rate < 0 || p.Remaining < 0 ||
		p.EstimatedRemaining < 0 || p.Elapsed < 0 {
		return nil
	}
	return p.current(now)
}
