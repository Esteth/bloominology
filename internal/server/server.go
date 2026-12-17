package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Esteth/bloominology/internal/bloomin8"
	"github.com/Esteth/bloominology/internal/config"
	"github.com/Esteth/bloominology/internal/imaging"
	"github.com/Esteth/bloominology/internal/rotation"
	"github.com/Esteth/bloominology/internal/sources"
	"github.com/Esteth/bloominology/internal/synology"
)

//go:embed dashboard.html
var dashboardHTML []byte

var errNoPhotos = errors.New("no photos available in Synology Photos album or local folder")
var unsafeNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

type Server struct {
	cfg      config.Settings
	pool     *sources.Pool
	rotation *rotation.Manager
	mux      *http.ServeMux
}

func New(cfg config.Settings, pool *sources.Pool, rot *rotation.Manager) *Server {
	s := &Server{
		cfg:      cfg,
		pool:     pool,
		rotation: rot,
		mux:      http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleDashboard)
	s.mux.HandleFunc("GET /eink_pull", s.handleEinkPull)
	s.mux.HandleFunc("GET /eink_signal", s.handleEinkSignal)
	s.mux.HandleFunc("GET /images/{filename}", s.handleServeImage)
	s.mux.HandleFunc("GET /api/status", s.handleStatus)
	s.mux.HandleFunc("POST /api/sync", s.handleSync)
	s.mux.HandleFunc("POST /api/rotate", s.handleRotate)
	s.mux.HandleFunc("POST /api/upload", s.handleUpload)
	s.mux.HandleFunc("POST /api/setup-frame", s.handleSetupFrame)
}

func writeBloomin8JSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Server-Timestamp", strconv.FormatInt(time.Now().UTC().Unix(), 10))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.PublicBaseURL != "" {
		return strings.TrimRight(s.cfg.PublicBaseURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, r.Host)
}

func (s *Server) nextCron() (string, error) {
	times, err := s.cfg.ParseScheduleTimes()
	if err != nil {
		return "", err
	}
	return rotation.ComputeNextCronTime(times, s.cfg.TZ, time.Now().UTC(), 30*time.Minute)
}

func (s *Server) publishNextPhoto(ctx context.Context, baseURL string) (sources.PhotoItem, string, string, error) {
	photos := s.pool.GetAllPhotos(ctx, true)
	if len(photos) == 0 {
		return sources.PhotoItem{}, "", "", errNoPhotos
	}

	chosen, err := s.rotation.ChooseNext(photos, nil)
	if err != nil {
		return sources.PhotoItem{}, "", "", err
	}
	raw, err := s.pool.LoadPhotoBytes(ctx, chosen)
	if err != nil {
		return sources.PhotoItem{}, "", "", err
	}
	rendered, err := imaging.RenderForFrame(raw, imaging.Options{
		Width:           s.cfg.FrameWidth,
		Height:          s.cfg.FrameHeight,
		Quality:         s.cfg.JPEGQuality,
		SaturationBoost: s.cfg.SaturationBoost,
		ContrastBoost:   s.cfg.ContrastBoost,
	})
	if err != nil {
		return sources.PhotoItem{}, "", "", err
	}

	pubDir := s.cfg.PublishedDir()
	if err := os.MkdirAll(pubDir, 0o755); err != nil {
		return sources.PhotoItem{}, "", "", err
	}
	if entries, err := os.ReadDir(pubDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				_ = os.Remove(filepath.Join(pubDir, e.Name()))
			}
		}
	}

	pubName := fmt.Sprintf("frame_%s.jpg", time.Now().UTC().Format("20060102_150405"))
	if err := os.WriteFile(filepath.Join(pubDir, pubName), rendered, 0o644); err != nil {
		return sources.PhotoItem{}, "", "", err
	}

	imageURL := fmt.Sprintf("%s/images/%s", strings.TrimRight(baseURL, "/"), pubName)
	s.rotation.SetCurrent(chosen, pubName, imageURL)
	log.Printf("Published %q (%s) -> %s", chosen.Filename, chosen.Source, imageURL)
	return chosen, pubName, imageURL, nil
}

func (s *Server) handleDashboard(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(dashboardHTML)
}

func (s *Server) handleEinkPull(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AccessToken == "" || r.Header.Get("X-Access-Token") != s.cfg.AccessToken {
		writeBloomin8JSON(w, http.StatusUnauthorized, map[string]any{
			"status": 401, "type": "ERROR", "message": "Unauthorized",
		})
		return
	}

	q := r.URL.Query()
	deviceID := q.Get("device_id")
	pullID := q.Get("pull_id")
	if deviceID == "" || pullID == "" {
		writeBloomin8JSON(w, http.StatusBadRequest, map[string]any{
			"status": 400, "type": "ERROR", "message": "device_id and pull_id are required",
		})
		return
	}

	var battPtr *int
	if bStr := q.Get("battery"); bStr != "" {
		if b, err := strconv.Atoi(bStr); err == nil {
			battPtr = &b
		}
	}

	nextCron, err := s.nextCron()
	if err != nil {
		writeBloomin8JSON(w, http.StatusInternalServerError, map[string]any{
			"status": 500, "type": "ERROR", "message": "Invalid schedule configuration",
		})
		return
	}

	log.Printf("eink_pull from device_id=%s pull_id=%s battery=%s -> next=%s", deviceID, pullID, q.Get("battery"), nextCron)

	if s.cfg.SynologyEnabled {
		s.pool.SyncSynology(r.Context())
	}

	_, _, imageURL, err := s.publishNextPhoto(r.Context(), s.baseURL(r))
	if errors.Is(err, errNoPhotos) {
		s.rotation.RecordPull(deviceID, pullID, battPtr, nextCron, "")
		writeBloomin8JSON(w, http.StatusOK, map[string]any{
			"status":  204,
			"message": "No photos available",
			"data":    map[string]any{"next_cron_time": nextCron},
		})
		return
	}
	if err != nil {
		log.Printf("Failed to prepare image for eink_pull: %v", err)
		writeBloomin8JSON(w, http.StatusInternalServerError, map[string]any{
			"status": 500, "type": "ERROR", "message": "Failed to prepare image",
		})
		return
	}

	s.rotation.RecordPull(deviceID, pullID, battPtr, nextCron, imageURL)
	writeBloomin8JSON(w, http.StatusOK, map[string]any{
		"status":  200,
		"type":    "SHOW",
		"message": "Image retrieved successfully",
		"data": map[string]any{
			"next_cron_time": nextCron,
			"image_url":      imageURL,
		},
	})
}

func (s *Server) handleEinkSignal(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AccessToken == "" || r.Header.Get("X-Access-Token") != s.cfg.AccessToken {
		writeBloomin8JSON(w, http.StatusUnauthorized, map[string]any{
			"status": 401, "type": "ERROR", "message": "Unauthorized",
		})
		return
	}

	q := r.URL.Query()
	pullID := q.Get("pull_id")
	if pullID == "" {
		writeBloomin8JSON(w, http.StatusBadRequest, map[string]any{
			"status": 400, "type": "ERROR", "message": "pull_id is required",
		})
		return
	}

	var successPtr *bool
	if sStr, ok := q["success"]; ok && len(sStr) > 0 {
		val := strings.TrimSpace(sStr[0]) == "1"
		successPtr = &val
	}

	deviceID, found := s.rotation.RecordSignal(pullID, successPtr)
	if !found {
		writeBloomin8JSON(w, http.StatusNotFound, map[string]any{
			"status": 404, "type": "ERROR", "message": "Unknown or expired pull_id",
		})
		return
	}

	log.Printf("eink_signal recorded: device_id=%s pull_id=%s", deviceID, pullID)
	writeBloomin8JSON(w, http.StatusOK, map[string]any{
		"status": 200, "message": "Feedback recorded",
	})
}

func (s *Server) handleServeImage(w http.ResponseWriter, r *http.Request) {
	safe := filepath.Base(r.PathValue("filename"))
	path := filepath.Join(s.cfg.PublishedDir(), safe)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	http.ServeFile(w, r, path)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	photos := s.pool.GetAllPhotos(r.Context(), false)
	synoCount, localCount := 0, 0
	for _, p := range photos {
		if p.Source == "synology" {
			synoCount++
		} else {
			localCount++
		}
	}
	nextCron, _ := s.nextCron()
	album, lastSync, lastErr := s.pool.Status()
	cur, devs := s.rotation.Snapshot()

	var lastSyncVal any
	if !lastSync.IsZero() {
		lastSyncVal = lastSync.Format(time.RFC3339)
	}
	var lastErrVal any
	if lastErr != "" {
		lastErrVal = lastErr
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"schedule_times":          s.cfg.ScheduleTimes,
		"tz":                      s.cfg.TZ,
		"next_scheduled_wake_utc": nextCron,
		"frame_resolution":        fmt.Sprintf("%dx%d", s.cfg.FrameWidth, s.cfg.FrameHeight),
		"public_base_url":         s.cfg.PublicBaseURL,
		"bloomin8_ip":             s.cfg.Bloomin8IP,
		"photos": map[string]int{
			"total":    len(photos),
			"synology": synoCount,
			"local":    localCount,
		},
		"synology": map[string]any{
			"enabled":         s.cfg.SynologyEnabled,
			"album":           album,
			"last_sync_at":    lastSyncVal,
			"last_sync_error": lastErrVal,
		},
		"current": cur,
		"devices": devs,
	})
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SynologyEnabled {
		s.pool.SyncSynology(r.Context())
	}
	photos := s.pool.GetAllPhotos(r.Context(), false)
	synoCount, localCount := 0, 0
	for _, p := range photos {
		if p.Source == "synology" {
			synoCount++
		} else {
			localCount++
		}
	}
	_, _, lastErr := s.pool.Status()
	var errVal any
	if lastErr != "" {
		errVal = lastErr
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total":    len(photos),
		"synology": synoCount,
		"local":    localCount,
		"error":    errVal,
	})
}

func (s *Server) handleRotate(w http.ResponseWriter, r *http.Request) {
	chosen, pubName, imageURL, err := s.publishNextPhoto(r.Context(), s.baseURL(r))
	if errors.Is(err, errNoPhotos) {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"photo_id":           chosen.PhotoID,
		"filename":           chosen.Filename,
		"source":             chosen.Source,
		"published_filename": pubName,
		"image_url":          imageURL,
	})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"detail": "Invalid multipart upload"})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"detail": "Missing file field"})
		return
	}
	defer file.Close()

	clean := sanitizeFilename(header.Filename)
	ext := strings.ToLower(filepath.Ext(clean))
	if !synology.NativeImageExtensions[ext] {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"detail": fmt.Sprintf("Unsupported file type %q (allowed: .jpg, .jpeg, .png, .gif)", ext),
		})
		return
	}

	if err := os.MkdirAll(s.cfg.LocalPhotosDir, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": err.Error()})
		return
	}

	dest := filepath.Join(s.cfg.LocalPhotosDir, clean)
	if _, err := os.Stat(dest); err == nil {
		stem := strings.TrimSuffix(clean, ext)
		clean = fmt.Sprintf("%s_%d%s", stem, time.Now().Unix(), ext)
		dest = filepath.Join(s.cfg.LocalPhotosDir, clean)
	}

	data, err := io.ReadAll(file)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": err.Error()})
		return
	}
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": err.Error()})
		return
	}
	log.Printf("Uploaded local photo %q (%d bytes)", clean, len(data))
	writeJSON(w, http.StatusOK, map[string]any{
		"filename": clean,
		"size":     len(data),
	})
}

func (s *Server) handleSetupFrame(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FrameIP       *string `json:"frame_ip"`
		PullInSeconds *int    `json:"pull_in_seconds"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	frameIP := s.cfg.Bloomin8IP
	if body.FrameIP != nil && strings.TrimSpace(*body.FrameIP) != "" {
		frameIP = strings.TrimSpace(*body.FrameIP)
	}
	if frameIP == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"detail": "Provide frame_ip in the request or set BLOOMIN8_IP in .env",
		})
		return
	}

	info, err := bloomin8.GetDeviceInfo(r.Context(), frameIP)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"detail": err.Error()})
		return
	}

	var firstCron string
	if body.PullInSeconds != nil && *body.PullInSeconds > 0 {
		firstCron = time.Now().UTC().Add(time.Duration(*body.PullInSeconds) * time.Second).Truncate(time.Second).Format(time.RFC3339)
	} else {
		firstCron, err = s.nextCron()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": err.Error()})
			return
		}
	}

	reply, err := bloomin8.ConfigurePullSettings(r.Context(), frameIP, s.cfg.PublicBaseURL, s.cfg.AccessToken, firstCron, true)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"detail": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"configured":          true,
		"frame_ip":            frameIP,
		"upstream_url":        s.cfg.PublicBaseURL,
		"first_cron_time_utc": firstCron,
		"frame_reply":         reply,
		"device_info":         info,
	})
}

func sanitizeFilename(name string) string {
	base := filepath.Base(name)
	clean := strings.Trim(unsafeNameRe.ReplaceAllString(base, "_"), "._")
	if clean == "" {
		return fmt.Sprintf("upload_%d.jpg", time.Now().Unix())
	}
	return clean
}
