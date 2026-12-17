package server_test

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Esteth/bloominology/internal/config"
	"github.com/Esteth/bloominology/internal/imaging"
	"github.com/Esteth/bloominology/internal/rotation"
	"github.com/Esteth/bloominology/internal/server"
	"github.com/Esteth/bloominology/internal/sources"
)

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{R: 40, G: 120, B: 200, A: 255}
			if x > w-60 && x < w-10 && y > 10 && y < h-10 {
				c = color.RGBA{R: 255, G: 255, B: 255, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestRenderForFrameJPEGAndAlphaPNG(t *testing.T) {
	raw := makeTestJPEG(t, 400, 200)
	out, err := imaging.RenderForFrame(raw, imaging.Options{
		Width: 120, Height: 160, Quality: 88, SaturationBoost: 1.0, ContrastBoost: 1.0,
	})
	if err != nil {
		t.Fatalf("RenderForFrame jpeg failed: %v", err)
	}
	decoded, format, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode rendered jpeg: %v", err)
	}
	if format != "jpeg" {
		t.Fatalf("expected jpeg, got %s", format)
	}
	if decoded.Bounds().Dx() != 120 || decoded.Bounds().Dy() != 160 {
		t.Fatalf("expected 120x160, got %dx%d", decoded.Bounds().Dx(), decoded.Bounds().Dy())
	}

	// Transparent PNG -> flattened onto white & resized
	rgba := image.NewNRGBA(image.Rect(0, 0, 200, 400))
	for y := 0; y < 400; y++ {
		for x := 0; x < 200; x++ {
			rgba.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 0, A: 128})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, rgba); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	out2, err := imaging.RenderForFrame(pngBuf.Bytes(), imaging.Options{
		Width: 120, Height: 160, Quality: 90, SaturationBoost: 1.0, ContrastBoost: 1.0,
	})
	if err != nil {
		t.Fatalf("RenderForFrame png failed: %v", err)
	}
	dec2, _, err := image.Decode(bytes.NewReader(out2))
	if err != nil || dec2.Bounds().Dx() != 120 || dec2.Bounds().Dy() != 160 {
		t.Fatalf("unexpected png render result: err=%v bounds=%v", err, dec2.Bounds())
	}
}

func TestComputeNextCronTimeDriftWindow(t *testing.T) {
	times := []config.ScheduleTime{{Hour: 3, Minute: 0}}
	// 2026-12-17 07:45 UTC == 02:45 EST -> within 30m drift window of 03:00 EST -> skip to tomorrow
	now := time.Date(2026, 12, 17, 7, 45, 0, 0, time.UTC)
	nxt, err := rotation.ComputeNextCronTime(times, "America/New_York", now, 30*time.Minute)
	if err != nil {
		t.Fatalf("ComputeNextCronTime error: %v", err)
	}
	if nxt != "2026-12-18T08:00:00Z" {
		t.Fatalf("expected 2026-12-18T08:00:00Z, got %s", nxt)
	}

	// 2026-12-17 06:00 UTC == 01:00 EST -> 2h before 03:00 EST -> same day
	earlier := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC)
	nxt2, err := rotation.ComputeNextCronTime(times, "America/New_York", earlier, 30*time.Minute)
	if err != nil {
		t.Fatalf("ComputeNextCronTime error: %v", err)
	}
	if nxt2 != "2026-12-17T08:00:00Z" {
		t.Fatalf("expected 2026-12-17T08:00:00Z, got %s", nxt2)
	}
}

func TestRotationPrioritizesNewPhotos(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Settings{
		DataDir:             filepath.Join(tmp, "data"),
		LocalPhotosDir:      filepath.Join(tmp, "photos"),
		PrioritizeNewPhotos: true,
	}
	mgr := rotation.NewManager(cfg)
	rng := rand.New(rand.NewSource(42))

	pool := []sources.PhotoItem{
		{PhotoID: "local:p0.jpg", Filename: "p0.jpg", Source: "local"},
		{PhotoID: "local:p1.jpg", Filename: "p1.jpg", Source: "local"},
		{PhotoID: "local:p2.jpg", Filename: "p2.jpg", Source: "local"},
		{PhotoID: "local:p3.jpg", Filename: "p3.jpg", Source: "local"},
	}

	first, err := mgr.ChooseNext(pool, rng)
	if err != nil {
		t.Fatal(err)
	}
	second, err := mgr.ChooseNext(pool, rng)
	if err != nil {
		t.Fatal(err)
	}
	if first.PhotoID == second.PhotoID {
		t.Fatalf("expected non-repeating pick, got %s twice", first.PhotoID)
	}

	pool = append(pool, sources.PhotoItem{PhotoID: "local:brand_new.jpg", Filename: "brand_new.jpg", Source: "local"})
	third, err := mgr.ChooseNext(pool, rng)
	if err != nil {
		t.Fatal(err)
	}
	if third.PhotoID != "local:brand_new.jpg" {
		t.Fatalf("expected brand_new.jpg to be prioritized, got %s", third.PhotoID)
	}
}

func TestEndToEndPullUploadAndSignal(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Settings{
		TZ:                  "America/New_York",
		PublicBaseURL:       "http://192.168.1.50:8765",
		AccessToken:         "secret-token",
		ScheduleTimes:       "03:00",
		FrameWidth:          120,
		FrameHeight:         160,
		JPEGQuality:         90,
		SaturationBoost:     1.0,
		ContrastBoost:       1.0,
		SynologyEnabled:     false,
		LocalPhotosDir:      filepath.Join(tmp, "photos"),
		DataDir:             filepath.Join(tmp, "data"),
		PrioritizeNewPhotos: true,
	}
	pool := sources.NewPool(cfg)
	rot := rotation.NewManager(cfg)
	srv := server.New(cfg, pool, rot)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Unauthorized pull
	resp, err := http.Get(ts.URL + "/eink_pull?device_id=dev1&pull_id=p1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Server-Timestamp") == "" {
		t.Fatalf("missing X-Server-Timestamp header")
	}

	// 2. Empty pool -> status 204 in JSON envelope
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/eink_pull?device_id=dev1&pull_id=p1&battery=82", nil)
	req.Header.Set("X-Access-Token", "secret-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&env)
	resp.Body.Close()
	if int(env["status"].(float64)) != 204 {
		t.Fatalf("expected status 204 in envelope, got %v", env)
	}

	// 3. Upload a photo via /api/upload
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	fw, _ := mw.CreateFormFile("file", "vacation.jpg")
	_, _ = fw.Write(makeTestJPEG(t, 300, 200))
	mw.Close()

	upResp, err := http.Post(ts.URL+"/api/upload", mw.FormDataContentType(), &mp)
	if err != nil {
		t.Fatal(err)
	}
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		t.Fatalf("upload failed with %d", upResp.StatusCode)
	}

	// 4. Pull now returns SHOW + image_url
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/eink_pull?device_id=dev1&pull_id=p2&battery=81", nil)
	req2.Header.Set("X-Access-Token", "secret-token")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var env2 struct {
		Status int    `json:"status"`
		Type   string `json:"type"`
		Data   struct {
			NextCronTime string `json:"next_cron_time"`
			ImageURL     string `json:"image_url"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&env2)
	resp2.Body.Close()
	if env2.Status != 200 || env2.Type != "SHOW" {
		t.Fatalf("unexpected pull response: %+v", env2)
	}
	if !strings.HasPrefix(env2.Data.ImageURL, "http://192.168.1.50:8765/images/") {
		t.Fatalf("unexpected image_url: %s", env2.Data.ImageURL)
	}

	// 5. Fetch the rendered image
	imgPath := strings.TrimPrefix(env2.Data.ImageURL, "http://192.168.1.50:8765")
	imgResp, err := http.Get(ts.URL + imgPath)
	if err != nil {
		t.Fatal(err)
	}
	dec, _, err := image.Decode(imgResp.Body)
	imgResp.Body.Close()
	if err != nil || dec.Bounds().Dx() != 120 || dec.Bounds().Dy() != 160 {
		t.Fatalf("rendered image invalid: err=%v bounds=%v", err, dec.Bounds())
	}

	// 6. Send /eink_signal
	sigReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/eink_signal?pull_id=p2&success=1", nil)
	sigReq.Header.Set("X-Access-Token", "secret-token")
	sigResp, err := http.DefaultClient.Do(sigReq)
	if err != nil {
		t.Fatal(err)
	}
	sigResp.Body.Close()
	if sigResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on eink_signal, got %d", sigResp.StatusCode)
	}

	// 7. Check /api/status telemetry
	stResp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&st)
	stResp.Body.Close()
	devs := st["devices"].(map[string]any)
	dev1 := devs["dev1"].(map[string]any)
	if int(dev1["battery"].(float64)) != 81 || dev1["last_pull_success"] != true {
		t.Fatalf("unexpected telemetry: %+v", dev1)
	}
}
