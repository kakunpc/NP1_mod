package api

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/np1-control-center/ncc/internal/auth"
	"github.com/np1-control-center/ncc/internal/broker"
	"github.com/np1-control-center/ncc/internal/config"
	"github.com/np1-control-center/ncc/internal/numbershare"
	"github.com/np1-control-center/ncc/internal/pics"
	"github.com/np1-control-center/ncc/internal/radio"
	"github.com/np1-control-center/ncc/internal/store"
	"github.com/np1-control-center/ncc/internal/trips"
	"github.com/np1-control-center/ncc/internal/webui"
)

type MapThemes struct {
	Dashboard string `json:"dashboard"`
	Journey   string `json:"journey"`
	Playback  string `json:"playback"`
	Plates    string `json:"plates"`
}

func normalizeMapThemes(v MapThemes) MapThemes {
	for _, p := range []*string{&v.Dashboard, &v.Journey, &v.Playback, &v.Plates} {
		if *p == "" {
			*p = "auto"
		}
	}
	return v
}

type Settings struct {
	Revision           int       `json:"revision"`
	Theme              string    `json:"theme"`
	Locale             string    `json:"locale"`
	Favorites          []string  `json:"favorites"`
	CellularLimitBytes string    `json:"cellularLimitBytes"`
	MapThemes          MapThemes `json:"mapThemes"`
}
type cameraSession struct {
	Source, Owner, Color, Resolution string
	PeerID                           string
	Expires                          time.Time
	Active                           int
}

// cameraActiveGrace covers the browser's reconnect after the broker closes a
// WebRTC peer at its 15-minute limit; the reconnect renews Expires.
const cameraActiveGrace = 2 * time.Minute

// stale reports a session no viewer holds any more. A browser that vanished
// without its DELETE (tab killed, Wi-Fi lost) would otherwise keep a WebRTC
// session forever and, with three others, refuse every new viewer.
func (c cameraSession) stale(now time.Time) bool {
	if c.Active == 0 {
		return now.After(c.Expires)
	}
	return now.After(c.Expires.Add(cameraActiveGrace))
}

type Server struct {
	cfg         config.Config
	auth        *auth.Manager
	client      *http.Client
	mux         *http.ServeMux
	mu          sync.Mutex
	settings    Settings
	cameras     map[string]cameraSession
	auditMu     sync.Mutex
	traffic     *store.Traffic
	wan         string
	radioStore  *radio.History
	loggerMu    sync.Mutex
	logger      LoggerState
	journeys    *journeyArchiveCollector
	tracks      *trips.TrackStore
	plates      *plateService
	pics        *picsService
	numberShare *numbershare.Service
	tailnet     tailnetHosts
	https       localHTTPS
}

func New(c config.Config) *Server {
	s := &Server{cfg: c, auth: auth.New(c), client: broker.Client(c.Broker), mux: http.NewServeMux(), settings: Settings{Revision: 1, Theme: "system", Locale: "ja", Favorites: []string{"system", "network", "storage"}, CellularLimitBytes: "0"}, cameras: map[string]cameraSession{}}
	s.traffic = store.NewTraffic(c.StateDir)
	s.radioStore = radio.NewHistory(c.StateDir)
	s.loadLogger()
	s.journeys = newJourneyArchiveCollector(c.StateDir)
	s.tracks = trips.NewTrackStore(c.StateDir)
	s.plates = newPlateService(c.StateDir, unixClient(PlateSensorSocketPath()))
	s.pics = newPICSService(c.StateDir, s.plates.voice)
	s.pics.scan = pics.Scan(s.client)
	s.pics.setLED = picsLED(s.client)
	s.pics.gps = picsGPS(s.client)
	s.numberShare = numbershare.New(c.StateDir, &http.Client{Timeout: 30 * time.Second})
	s.plates.share = s.numberShare
	s.plates.voice.Notifier = plateLEDNotifier{client: s.client}
	s.plates.livePositions = plateBrokerPositions(s.client, "/gps/positions")
	s.plates.positions = plateBrokerPositions(s.client, "/recordings/positions")
	if b, e := os.ReadFile(filepath.Join(c.StateDir, "settings.json")); e == nil {
		_ = json.Unmarshal(b, &s.settings)
	}
	if s.settings.CellularLimitBytes == "" {
		s.settings.CellularLimitBytes = "0"
	}
	s.settings.MapThemes = normalizeMapThemes(s.settings.MapThemes)
	s.https.init(c.StateDir)
	s.routes()
	return s
}
func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, code, reason string) {
	jsonOut(w, status, map[string]any{"status": "error", "code": code, "reason": reason})
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeLimit(w, r, v, 16*1024)
}

func decodeLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		fail(w, 400, "INVALID_INPUT", "入力を確認してください")
		return false
	}
	if d.Decode(&struct{}{}) != io.EOF {
		fail(w, 400, "INVALID_INPUT", "JSONは1件のみ指定できます")
		return false
	}
	return true
}
func (s *Server) audit(action, result string) {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	_ = os.MkdirAll(s.cfg.StateDir, 0700)
	p := filepath.Join(s.cfg.StateDir, "audit.jsonl")
	if st, e := os.Stat(p); e == nil && st.Size() > 512*1024 {
		_ = os.Rename(p, p+".previous")
	}
	f, e := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if e == nil {
		defer f.Close()
		_ = json.NewEncoder(f).Encode(map[string]string{"at": time.Now().UTC().Format(time.RFC3339), "actor": "owner", "action": action, "result": result})
	}
}
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.NetworkTrust {
			host := r.Host
			if h, _, e := net.SplitHostPort(host); e == nil {
				host = h
			}
			allowed := net.ParseIP(host) != nil || host == "localhost" || s.tailnet.allowed(host)
			for _, h := range s.cfg.TrustedHosts {
				if h == host {
					allowed = true
				}
			}
			if !allowed {
				fail(w, 403, "HOST_DENIED", "管理用IPアドレスで開いてください")
				return
			}
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			// Bundled files carry a content hash in their names, so they never change in place.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-store")
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; style-src 'self' 'unsafe-inline'; script-src 'self'; worker-src 'self'; connect-src 'self' https://tiles.openfreemap.org; media-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				fail(w, 403, "ORIGIN_DENIED", "外部サイトからは操作できません")
				return
			}
			if r.Method != "GET" && r.Method != "HEAD" {
				origin, e := url.Parse(r.Header.Get("Origin"))
				scheme := "http"
				if r.TLS != nil {
					scheme = "https"
				}
				if e != nil || origin.Scheme != scheme || origin.Host != r.Host {
					fail(w, 403, "ORIGIN_DENIED", "同一Originが必要です")
					return
				}
			}
			if r.URL.Path != "/api/v1/auth/login" {
				session, ok := s.auth.Get(r)
				if !ok && !s.cfg.NetworkTrust {
					fail(w, 401, "AUTH_REQUIRED", "ログインしてください")
					return
				}
				if r.Method != "GET" && r.Method != "HEAD" {
					if !ok || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(session.CSRF)) != 1 {
						fail(w, 403, "CSRF_REQUIRED", "セッションを再確認してください")
						return
					}
					if r.Header.Get("X-Request-ID") == "" || len(r.Header.Get("X-Request-ID")) > 80 {
						fail(w, 400, "REQUEST_ID_REQUIRED", "requestIdが必要です")
						return
					}
				}
			}
		}
		withCompression(w, r, func(w http.ResponseWriter) { s.mux.ServeHTTP(w, r) })
	})
}
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, target string) {
	req, e := http.NewRequestWithContext(r.Context(), "GET", "http://broker"+target, nil)
	if e != nil {
		fail(w, 400, "INVALID_INPUT", "不正なリクエスト")
		return
	}
	for _, k := range []string{"Range", "If-Range", "If-Modified-Since"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, e := s.client.Do(req)
	if e != nil {
		fail(w, 503, "BROKER_UNAVAILABLE", "実機brokerに接続できません")
		return
	}
	defer resp.Body.Close()
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "Content-Disposition"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
func (s *Server) observe(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/observe") }
func (s *Server) observation(key string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), "GET", "http://broker/observe", nil)
		resp, e := s.client.Do(req)
		if e != nil {
			fail(w, 503, "BROKER_UNAVAILABLE", "実機brokerに接続できません")
			return
		}
		defer resp.Body.Close()
		var data map[string]json.RawMessage
		if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&data) != nil {
			fail(w, 503, "OBSERVATION_FAILED", "実機データを取得できません")
			return
		}
		value, ok := data[key]
		if !ok {
			fail(w, 501, "NOT_VERIFIED", "取得経路は未検証です")
			return
		}
		jsonOut(w, 200, value)
	}
}
func (s *Server) routes() {
	s.nasBackupRoutes()
	s.mux.HandleFunc("GET /api/v1/settings/https", s.localHTTPSHandler)
	s.mux.HandleFunc("GET /api/v1/settings/https/root.cer", s.localHTTPSHandler)
	s.mux.HandleFunc("PUT /api/v1/settings/https", s.localHTTPSHandler)
	s.mux.HandleFunc("POST /api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.NetworkTrust {
			fail(w, 410, "NETWORK_AUTH_ONLY", "Webパスワードは不要です")
			return
		}
		var v struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if !decode(w, r, &v) {
			return
		}
		if len(v.Password) > 256 {
			fail(w, 400, "INVALID_INPUT", "入力が長すぎます")
			return
		}
		id, session, ok := s.auth.Login(auth.IP(r), v.Username, v.Password)
		if !ok {
			s.audit("login", "denied")
			fail(w, 429, "LOGIN_DENIED", "資格情報を確認してください。失敗が続く場合は5分後に再試行してください")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "ncc_session", Value: id, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 8 * 3600})
		s.audit("login", "accepted")
		jsonOut(w, 200, session)
	})
	s.mux.HandleFunc("GET /api/v1/auth/session", func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.NetworkTrust {
			v, ok := s.auth.Bootstrap(w, r)
			if !ok {
				fail(w, 429, "SESSION_LIMIT", "接続数の上限です")
				return
			}
			jsonOut(w, 200, v)
			return
		}
		v, _ := s.auth.Get(r)
		jsonOut(w, 200, v)
	})
	s.mux.HandleFunc("POST /api/v1/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		s.auth.Revoke(r)
		http.SetCookie(w, &http.Cookie{Name: "ncc_session", Value: "", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
		s.audit("logout", "accepted")
		jsonOut(w, 200, map[string]bool{"ok": true})
	})
	s.mux.HandleFunc("GET /api/v1/system/summary", s.summary)
	s.mux.HandleFunc("GET /api/v1/system/services", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/system/services") })
	s.mux.HandleFunc("POST /api/v1/system/services/{id}/actions", s.controlStockService)
	s.mux.HandleFunc("PUT /api/v1/vpn/tailscale/name", func(w http.ResponseWriter, r *http.Request) {
		s.forwardControl(w, r, "/tailscale/name", "tailscale.name.update")
	})
	s.registerWiFiRoutes()
	s.mux.HandleFunc("GET /api/v1/traffic/usage", s.usage)
	s.mux.HandleFunc("GET /api/v1/network/cellular/apn", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/apn") })
	s.mux.HandleFunc("PUT /api/v1/network/cellular/apn", func(w http.ResponseWriter, r *http.Request) { s.forwardControl(w, r, "/apn", "apn.save") })
	s.registerAPNApply()
	s.mux.HandleFunc("GET /api/v1/radio/logger", s.loggerStatus)
	s.mux.HandleFunc("GET /api/v1/trips", s.journeys.history)
	s.mux.HandleFunc("GET /api/v1/trips/archive", s.journeys.status)
	s.mux.HandleFunc("GET /api/v1/device/native-settings", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/native-settings") })
	s.mux.HandleFunc("GET /api/v1/device/native-operations", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/native-operations") })
	s.mux.HandleFunc("GET /api/v1/device/recorder-advanced", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/recorder-advanced") })
	s.mux.HandleFunc("PUT /api/v1/device/recorder-advanced", func(w http.ResponseWriter, r *http.Request) {
		s.forwardControlLimit(w, r, "/recorder-advanced", "recorder.advanced", 4096)
	})
	s.mux.HandleFunc("GET /api/v1/device/native-operations/state/{group}", func(w http.ResponseWriter, r *http.Request) {
		s.proxy(w, r, "/native-operations/state/"+url.PathEscape(r.PathValue("group")))
	})
	s.mux.HandleFunc("PUT /api/v1/device/native-operations/settings/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.forwardControlLimit(w, r, "/native-operations/settings/"+url.PathEscape(r.PathValue("id")), "native.operation.setting", 2048)
	})
	s.mux.HandleFunc("GET /api/v1/device/native-operations/actions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.proxy(w, r, "/native-operations/actions/"+url.PathEscape(r.PathValue("id")))
	})
	s.mux.HandleFunc("POST /api/v1/device/native-operations/actions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.forwardControlLimit(w, r, "/native-operations/actions/"+url.PathEscape(r.PathValue("id")), "native.operation.action", 8192)
	})
	for _, action := range []string{"prepare", "execute"} {
		s.mux.HandleFunc("POST /api/v1/device/native-operations/sd-format/"+action, func(w http.ResponseWriter, r *http.Request) {
			if action == "execute" {
				s.audit("native.operation.sd-format.execute", "requested")
			}
			s.forwardControlLimit(w, r, "/native-operations/sd-format/"+action, "native.operation.sd-format."+action, 2048)
		})
	}
	s.mux.HandleFunc("GET /api/v1/device/native-audio", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/native-audio") })
	s.mux.HandleFunc("PUT /api/v1/device/native-audio/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if id != "mute" && id != "volume-correction" {
			fail(w, 404, "UNKNOWN_NATIVE_AUDIO_SETTING", "未対応の音声設定です")
			return
		}
		s.forwardControlLimit(w, r, "/native-audio/"+id, "native.audio."+id+".update", 1024)
	})
	s.mux.HandleFunc("PUT /api/v1/device/native-settings/{id}", s.updateNative)
	s.mux.HandleFunc("GET /api/v1/device/alexa", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/alexa") })
	s.mux.HandleFunc("PUT /api/v1/device/alexa", func(w http.ResponseWriter, r *http.Request) { s.forwardControl(w, r, "/alexa", "alexa.setting.update") })
	s.mux.HandleFunc("GET /api/v1/device/ota-policy", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/device/ota-policy") })
	s.updateRoutes()
	s.mux.HandleFunc("PUT /api/v1/device/ota-policy", func(w http.ResponseWriter, r *http.Request) {
		s.forwardControl(w, r, "/device/ota-policy", "ota.policy.update")
	})
	for path, key := range map[string]string{"/network/wan": "routes", "/network/modem": "modem", "/network/apn": "modem", "/network/wifi-sta": "wifi", "/network/traffic": "traffic", "/storage/sd": "sd", "/device/usb": "usb", "/device/gps": "gps", "/device/sensors": "temperatures", "/vpn/tailscale/status": "tailscale"} {
		s.mux.HandleFunc("GET /api/v1"+path, s.observation(key))
	}
	s.mux.HandleFunc("GET /api/v1/device/gps/live", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/gps") })
	s.mux.HandleFunc("GET /api/v1/device/led", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/led") })
	s.registerAudio()
	s.registerScreenLEDRoutes()
	s.registerLEDTestRoutes()
	s.registerPlate()
	s.registerPICS()
	s.registerNumberShare()
	s.mux.HandleFunc("PUT /api/v1/device/led", func(w http.ResponseWriter, r *http.Request) { s.forwardControl(w, r, "/led", "led.update") })
	s.mux.HandleFunc("POST /api/v1/vpn/tailscale/login", func(w http.ResponseWriter, r *http.Request) {
		v, _ := s.auth.Get(r)
		if v.Role != "admin" {
			fail(w, 403, "PERMISSION_DENIED", "管理者権限が必要です")
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), "POST", "http://broker/tailscale/login", nil)
		resp, e := s.client.Do(req)
		if e != nil {
			fail(w, 503, "VPN_UNAVAILABLE", "Tailscale状態を確認してください")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			fail(w, 503, "VPN_UNAVAILABLE", "Tailscale導入とWAN疎通を確認してください")
			return
		}
		s.audit("tailscale.login", "requested")
		w.Header().Set("Content-Type", "application/json")
		io.Copy(w, io.LimitReader(resp.Body, 8192))
	})
	s.mux.HandleFunc("GET /api/v1/capabilities", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/capabilities") })
	s.mux.HandleFunc("GET /api/v1/storage/files", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/files?"+r.URL.Query().Encode()) })
	s.mux.HandleFunc("GET /api/v1/storage/file", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/file?"+r.URL.Query().Encode()) })
	s.mux.HandleFunc("GET /api/v1/recordings", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/recordings?"+r.URL.Query().Encode()) })
	s.mux.HandleFunc("GET /api/v1/recordings/days", func(w http.ResponseWriter, r *http.Request) { s.proxy(w, r, "/recordings/days") })
	s.mux.HandleFunc("GET /api/v1/recordings/track", func(w http.ResponseWriter, r *http.Request) {
		s.recordedTrack(w, r)
	})
	s.mux.HandleFunc("GET /api/v1/recordings/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		s.proxy(w, r, "/recordings/"+url.PathEscape(r.PathValue("id"))+"/stream")
	})
	s.mux.HandleFunc("GET /api/v1/recordings/{id}/download", func(w http.ResponseWriter, r *http.Request) {
		s.proxy(w, r, "/recordings/"+url.PathEscape(r.PathValue("id"))+"/download")
	})
	s.mux.HandleFunc("GET /api/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		jsonOut(w, 200, s.settings)
	})
	s.mux.HandleFunc("PUT /api/v1/settings", s.saveSettings)
	s.mux.HandleFunc("POST /api/v1/backup/export", s.exportFullBackup)
	s.mux.HandleFunc("POST /api/v1/backup/restore", s.restoreSettings)
	s.mux.HandleFunc("GET /api/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		s.auditMu.Lock()
		defer s.auditMu.Unlock()
		b, e := os.ReadFile(filepath.Join(s.cfg.StateDir, "audit.jsonl"))
		if e != nil {
			b = []byte{}
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write(b)
	})
	s.mux.HandleFunc("POST /api/v1/camera/sessions", func(w http.ResponseWriter, r *http.Request) {
		session, _ := s.auth.Get(r)
		if !auth.Allowed(session.Role, "camera") {
			fail(w, 403, "PERMISSION_DENIED", "カメラ権限が必要です")
			return
		}
		var v struct {
			Source     string `json:"source"`
			Color      string `json:"color"`
			Resolution string `json:"resolution"`
		}
		if !decode(w, r, &v) {
			return
		}
		if (v.Source != "front" && v.Source != "in") || (v.Color != "" && v.Color != "auto" && v.Color != "source") || (v.Resolution != "" && v.Resolution != "360p" && v.Resolution != "1080p") {
			fail(w, 400, "INVALID_CAMERA", "カメラと色調を確認してください")
			return
		}
		s.mu.Lock()
		stalePeers := make([]string, 0, 1)
		for k, c := range s.cameras {
			if c.stale(time.Now()) || (c.Owner == session.CSRF && c.Source == v.Source) {
				if c.PeerID != "" {
					stalePeers = append(stalePeers, c.PeerID)
				}
				delete(s.cameras, k)
			}
		}
		if len(s.cameras) >= 4 {
			// A browser that vanished without its DELETE keeps its session
			// although the broker has already dropped the peer. Free those
			// before refusing a viewer that is actually here.
			live := map[string]string{}
			for k, c := range s.cameras {
				if c.Active != 0 && c.PeerID != "" {
					live[k] = c.PeerID
				}
			}
			s.mu.Unlock()
			gone := s.goneCameraPeers(r.Context(), live)
			s.mu.Lock()
			for k, peerID := range gone {
				if c, exists := s.cameras[k]; exists && c.PeerID == peerID {
					delete(s.cameras, k)
				}
			}
		}
		if len(s.cameras) >= 4 {
			s.mu.Unlock()
			fail(w, 429, "RESOURCE_BUSY", "配信数の上限です")
			return
		}
		b := make([]byte, 16)
		_, e := rand.Read(b)
		if e != nil {
			s.mu.Unlock()
			fail(w, 500, "RANDOM_FAILED", "セッション生成失敗")
			return
		}
		id := hex.EncodeToString(b)
		if v.Color == "" {
			v.Color = "auto"
		}
		if v.Resolution == "" {
			v.Resolution = "360p"
		}
		width, height := 640, 360
		if v.Resolution == "1080p" {
			width, height = 1920, 1080
		}
		s.cameras[id] = cameraSession{Source: v.Source, Owner: session.CSRF, Color: v.Color, Resolution: v.Resolution, Expires: time.Now().Add(30 * time.Second)}
		s.mu.Unlock()
		for _, peerID := range stalePeers {
			s.closeCameraWebRTC(peerID)
		}
		s.audit("camera.start", "started")
		jsonOut(w, 201, map[string]any{"id": id, "idleTimeout": 30, "fps": 1, "width": width, "height": height})
	})
	s.mux.HandleFunc("POST /api/v1/camera/sessions/{id}/webrtc", s.cameraWebRTC)
	s.mux.HandleFunc("GET /api/v1/camera/sessions/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		session, _ := s.auth.Get(r)
		s.mu.Lock()
		c, ok := s.cameras[r.PathValue("id")]
		s.mu.Unlock()
		if !ok || c.Owner != session.CSRF || time.Now().After(c.Expires) {
			fail(w, 403, "CAMERA_SESSION_EXPIRED", "配信を再開してください")
			return
		}
		s.mu.Lock()
		if current, exists := s.cameras[r.PathValue("id")]; exists {
			current.Expires = time.Now().Add(30 * time.Second)
			s.cameras[r.PathValue("id")] = current
		}
		s.mu.Unlock()
		query := url.Values{"source": []string{c.Source}, "color": []string{c.Color}, "resolution": []string{c.Resolution}}
		s.proxy(w, r, "/snapshot?"+query.Encode())
	})
	s.mux.HandleFunc("DELETE /api/v1/camera/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		session, _ := s.auth.Get(r)
		s.mu.Lock()
		c, ok := s.cameras[r.PathValue("id")]
		if ok && c.Owner == session.CSRF {
			delete(s.cameras, r.PathValue("id"))
		}
		s.mu.Unlock()
		if ok && c.Owner == session.CSRF && c.PeerID != "" {
			s.closeCameraWebRTC(c.PeerID)
		}
		jsonOut(w, 200, map[string]bool{"ok": true})
	})
	s.mux.HandleFunc("GET /api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			fail(w, 500, "STREAM_UNAVAILABLE", "SSE非対応")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			if _, ok := s.auth.Get(r); !ok {
				return
			}
			fmt.Fprintf(w, "event: refresh\ndata: {\"observedAt\":%q}\n\n", time.Now().UTC().Format(time.RFC3339))
			f.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-t.C:
			}
		}
	})
	s.mux.HandleFunc("GET /api/v1/radio/history", s.radioHistory)
	s.mux.HandleFunc("GET /api/v1/radio/heatmap/legend", func(w http.ResponseWriter, r *http.Request) {
		v, e := radio.Legend(r.URL.Query().Get("metric"))
		if e != nil {
			fail(w, 400, "INVALID_METRIC", e.Error())
			return
		}
		jsonOut(w, 200, v)
	})
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		fail(w, 501, "NOT_VERIFIED", "この機能は実機制御経路の検証が完了していません。capabilitiesを確認してください")
	})
	files, _ := fs.Sub(webui.Files, "dist")
	s.mux.Handle("/", http.FileServer(http.FS(files)))
}
func validateSettings(v Settings) bool {
	for _, theme := range []string{v.MapThemes.Dashboard, v.MapThemes.Journey, v.MapThemes.Playback, v.MapThemes.Plates} {
		if theme != "" && theme != "auto" && theme != "mist" && theme != "night" && theme != "sage" && theme != "colorful" {
			return false
		}
	}
	if v.CellularLimitBytes != "" {
		limit, e := strconv.ParseUint(v.CellularLimitBytes, 10, 64)
		if e != nil || limit > 100_000_000_000_000 || strconv.FormatUint(limit, 10) != v.CellularLimitBytes {
			return false
		}
	}
	if v.Theme != "system" && v.Theme != "light" && v.Theme != "dark" {
		return false
	}
	if v.Locale != "ja" && v.Locale != "en" {
		return false
	}
	if len(v.Favorites) > 14 {
		return false
	}
	for _, f := range v.Favorites {
		if len(f) > 32 || strings.ContainsAny(f, "/\\\x00") {
			return false
		}
	}
	return true
}
func (s *Server) commit(w http.ResponseWriter, v Settings, expected int) {
	v.MapThemes = normalizeMapThemes(v.MapThemes)
	if v.CellularLimitBytes == "" {
		v.CellularLimitBytes = "0"
	}
	if expected != s.settings.Revision {
		fail(w, 409, "REVISION_CONFLICT", "他の画面で設定が更新されました")
		return
	}
	if !validateSettings(v) {
		fail(w, 400, "INVALID_SETTINGS", "設定値を確認してください")
		return
	}
	v.Revision = s.settings.Revision + 1
	if e := config.Atomic(filepath.Join(s.cfg.StateDir, "settings.json"), v); e != nil {
		fail(w, 500, "STORE_ERROR", "設定の保存に失敗しました")
		return
	}
	s.settings = v
	s.audit("settings.update", "committed")
	jsonOut(w, 200, v)
}
func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	var v struct {
		ExpectedRevision int      `json:"expectedRevision"`
		Settings         Settings `json:"settings"`
	}
	if !decode(w, r, &v) {
		return
	}
	session, _ := s.auth.Get(r)
	if !auth.Allowed(session.Role, "settings") {
		fail(w, 403, "PERMISSION_DENIED", "管理者権限が必要です")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commit(w, v.Settings, v.ExpectedRevision)
}
func (s *Server) restoreSettings(w http.ResponseWriter, r *http.Request) {
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
	if e != nil {
		fail(w, 400, "INVALID_INPUT", "入力を確認してください")
		return
	}
	var head struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if json.Unmarshal(raw, &head) == nil && head.SchemaVersion == 2 {
		s.restoreFullBackup(w, r, raw)
		return
	}
	session, _ := s.auth.Get(r)
	if !auth.Allowed(session.Role, "settings") {
		fail(w, 403, "PERMISSION_DENIED", "管理者権限が必要です")
		return
	}
	var v struct {
		SchemaVersion    int      `json:"schemaVersion"`
		ExpectedRevision int      `json:"expectedRevision"`
		DryRun           bool     `json:"dryRun"`
		Settings         Settings `json:"settings"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&v) != nil {
		fail(w, 400, "INVALID_INPUT", "入力を確認してください")
		return
	}
	if v.SchemaVersion != 1 || !validateSettings(v.Settings) {
		fail(w, 400, "INVALID_BACKUP", "バックアップ形式を確認してください")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v.ExpectedRevision != s.settings.Revision {
		fail(w, 409, "REVISION_CONFLICT", "設定が更新されています")
		return
	}
	if v.DryRun {
		jsonOut(w, 200, map[string]any{"before": s.settings, "after": v.Settings, "dryRun": true})
		return
	}
	s.commit(w, v.Settings, v.ExpectedRevision)
}
