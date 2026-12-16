package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/np1-control-center/ncc/internal/broker"
	"github.com/np1-control-center/ncc/internal/update"
)

func (s *Server) updateRoutes() {
	client := broker.ClientWithHeaderTimeout(update.Socket, 5*time.Second)
	client.Transport = fullUpdateStatusTransport{client.Transport}
	for _, route := range []struct{ pattern, path, audit string }{
		{"GET /api/v1/system/np1cc-update", "/update", ""},
		{"PUT /api/v1/system/np1cc-update", "/update", "np1cc-update.settings"},
		{"POST /api/v1/system/np1cc-update/check", "/update/check", "np1cc-update.check"},
		{"POST /api/v1/system/np1cc-update/apply", "/update/apply", "np1cc-update.apply"},
	} {
		s.mux.HandleFunc(route.pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			s.forwardControlWithClient(w, r, route.path, route.audit, 512, client)
		})
	}
}

type fullUpdateStatusTransport struct{ http.RoundTripper }

func (t fullUpdateStatusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.RoundTripper.RoundTrip(req)
	if err != nil || req.Method != http.MethodGet || req.URL.Path != "/update" || response.StatusCode != http.StatusOK {
		return response, err
	}
	version := update.FullUpdateProgress()
	if version == "" {
		return response, nil
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	var status map[string]json.RawMessage
	if json.Unmarshal(data, &status) == nil && status != nil {
		setFullUpdateStatus(status, update.LegacySpaceFailure(version))
		if p := update.FullProgress(version); p != nil && status["phase"] != nil {
			status["progress"], _ = json.Marshal(p)
		}
		data, _ = json.Marshal(status)
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	response.ContentLength = int64(len(data))
	return response, nil
}

func setFullUpdateStatus(status map[string]json.RawMessage, failure string) {
	delete(status, "progress")
	delete(status, "durationSeconds")
	if failure != "" {
		delete(status, "phase")
		status["result"] = json.RawMessage(`"error"`)
		status["message"], _ = json.Marshal(failure)
		return
	}
	status["phase"] = json.RawMessage(`"applying"`)
	status["result"] = json.RawMessage(`"applying"`)
	status["message"], _ = json.Marshal("配備一式を更新しています")
}
