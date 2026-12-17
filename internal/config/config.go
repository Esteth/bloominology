package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type ScheduleTime struct {
	Hour   int
	Minute int
}

type Settings struct {
	TZ            string
	Port          int
	PublicBaseURL string
	AccessToken   string
	ScheduleTimes string

	Bloomin8IP      string
	FrameWidth      int
	FrameHeight     int
	JPEGQuality     int
	SaturationBoost float64
	ContrastBoost   float64

	SynologyEnabled             bool
	SynologyURL                 string
	SynologyUsername            string
	SynologyPassword            string
	SynologyVerifySSL           bool
	SynologyAlbumName           string
	SynologyAlbumID             *int
	SynologySpace               string
	SynologySyncIntervalMinutes int

	LocalPhotosDir      string
	DataDir             string
	PrioritizeNewPhotos bool
}

func Load() Settings {
	s := Settings{
		TZ:                          envStr("TZ", "America/New_York"),
		Port:                        envInt("PORT", 8765),
		PublicBaseURL:               strings.TrimRight(envStr("PUBLIC_BASE_URL", "http://localhost:8765"), "/"),
		AccessToken:                 envStr("ACCESS_TOKEN", "change-me-to-a-random-secret"),
		ScheduleTimes:               envStr("SCHEDULE_TIMES", "03:00"),
		Bloomin8IP:                  strings.TrimSpace(envStr("BLOOMIN8_IP", "")),
		FrameWidth:                  envInt("FRAME_WIDTH", 1200),
		FrameHeight:                 envInt("FRAME_HEIGHT", 1600),
		JPEGQuality:                 envInt("JPEG_QUALITY", 90),
		SaturationBoost:             envFloat("SATURATION_BOOST", 1.0),
		ContrastBoost:               envFloat("CONTRAST_BOOST", 1.0),
		SynologyEnabled:             envBool("SYNOLOGY_ENABLED", false),
		SynologyURL:                 strings.TrimRight(envStr("SYNOLOGY_URL", "http://192.168.1.50:5000"), "/"),
		SynologyUsername:            envStr("SYNOLOGY_USERNAME", ""),
		SynologyPassword:            envStr("SYNOLOGY_PASSWORD", ""),
		SynologyVerifySSL:           envBool("SYNOLOGY_VERIFY_SSL", false),
		SynologyAlbumName:           envStr("SYNOLOGY_ALBUM_NAME", "Bloomin8"),
		SynologySpace:               strings.ToLower(envStr("SYNOLOGY_SPACE", "both")),
		SynologySyncIntervalMinutes: envInt("SYNOLOGY_SYNC_INTERVAL_MINUTES", 60),
		LocalPhotosDir:              envStr("LOCAL_PHOTOS_DIR", "/photos"),
		DataDir:                     envStr("DATA_DIR", "/data"),
		PrioritizeNewPhotos:         envBool("PRIORITIZE_NEW_PHOTOS", true),
	}

	if rawID := strings.TrimSpace(os.Getenv("SYNOLOGY_ALBUM_ID")); rawID != "" {
		if id, err := strconv.Atoi(rawID); err == nil {
			s.SynologyAlbumID = &id
		}
	}
	return s
}

func (s Settings) CacheDir() string {
	return filepath.Join(s.DataDir, "cache")
}

func (s Settings) PublishedDir() string {
	return filepath.Join(s.DataDir, "published")
}

func (s Settings) StateFile() string {
	return filepath.Join(s.DataDir, "state.json")
}

func (s Settings) ParseScheduleTimes() ([]ScheduleTime, error) {
	seen := make(map[ScheduleTime]bool)
	var out []ScheduleTime

	for _, raw := range strings.Split(s.ScheduleTimes, ",") {
		part := strings.TrimSpace(raw)
		if part == "" {
			continue
		}
		var h, m int
		var err error
		if strings.Contains(part, ":") {
			bits := strings.SplitN(part, ":", 2)
			h, err = strconv.Atoi(strings.TrimSpace(bits[0]))
			if err == nil {
				m, err = strconv.Atoi(strings.TrimSpace(bits[1]))
			}
		} else {
			h, err = strconv.Atoi(part)
		}
		if err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return nil, fmt.Errorf("invalid schedule time: %q", part)
		}
		st := ScheduleTime{Hour: h, Minute: m}
		if !seen[st] {
			seen[st] = true
			out = append(out, st)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("SCHEDULE_TIMES must contain at least one HH:MM value")
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Hour != out[j].Hour {
			return out[i].Hour < out[j].Hour
		}
		return out[i].Minute < out[j].Minute
	})
	return out, nil
}

func envStr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}
