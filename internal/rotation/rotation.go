package rotation

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/Esteth/bloominology/internal/config"
	"github.com/Esteth/bloominology/internal/sources"
)

type CurrentPhoto struct {
	PhotoID           string `json:"photo_id"`
	Filename          string `json:"filename"`
	Source            string `json:"source"`
	PublishedFilename string `json:"published_filename"`
	ImageURL          string `json:"image_url"`
	UpdatedAt         string `json:"updated_at"`
}

type DeviceTelemetry struct {
	LastPullAt      string `json:"last_pull_at,omitempty"`
	LastSignalAt    string `json:"last_signal_at,omitempty"`
	LastPullSuccess *bool  `json:"last_pull_success,omitempty"`
	Battery         *int   `json:"battery,omitempty"`
	NextCronTime    string `json:"next_cron_time,omitempty"`
	LastImageURL    string `json:"last_image_url,omitempty"`
}

type State struct {
	KnownIDs     []string                    `json:"known_ids"`
	Recent       []string                    `json:"recent"`
	Current      *CurrentPhoto               `json:"current"`
	Devices      map[string]*DeviceTelemetry `json:"devices"`
	PendingPulls map[string]string           `json:"pending_pulls"`
}

type Manager struct {
	cfg   config.Settings
	mu    sync.Mutex
	state State
}

func NewManager(cfg config.Settings) *Manager {
	m := &Manager{
		cfg:   cfg,
		state: defaultState(),
	}
	m.load()
	return m
}

func defaultState() State {
	return State{
		KnownIDs:     []string{},
		Recent:       []string{},
		Devices:      map[string]*DeviceTelemetry{},
		PendingPulls: map[string]string{},
	}
}

func (m *Manager) load() {
	data, err := os.ReadFile(m.cfg.StateFile())
	if err != nil {
		return
	}
	var loaded State
	if err := json.Unmarshal(data, &loaded); err != nil {
		log.Printf("Could not parse state file %s: %v", m.cfg.StateFile(), err)
		return
	}
	if loaded.Devices == nil {
		loaded.Devices = map[string]*DeviceTelemetry{}
	}
	if loaded.PendingPulls == nil {
		loaded.PendingPulls = map[string]string{}
	}
	m.state = loaded
}

func (m *Manager) saveLocked() {
	path := m.cfg.StateFile()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	data, err := json.MarshalIndent(m.state, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func (m *Manager) Snapshot() (*CurrentPhoto, map[string]*DeviceTelemetry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur *CurrentPhoto
	if m.state.Current != nil {
		cp := *m.state.Current
		cur = &cp
	}
	devs := make(map[string]*DeviceTelemetry, len(m.state.Devices))
	for k, v := range m.state.Devices {
		cp := *v
		devs[k] = &cp
	}
	return cur, devs
}

func (m *Manager) ChooseNext(pool []sources.PhotoItem, rng *rand.Rand) (sources.PhotoItem, error) {
	if len(pool) == 0 {
		return sources.PhotoItem{}, fmt.Errorf("photo pool is empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	pick := func(items []sources.PhotoItem) sources.PhotoItem {
		if rng != nil {
			return items[rng.Intn(len(items))]
		}
		return items[rand.Intn(len(items))]
	}

	poolIDs := make(map[string]bool, len(pool))
	for _, p := range pool {
		poolIDs[p.PhotoID] = true
	}

	known := make(map[string]bool, len(m.state.KnownIDs))
	for _, id := range m.state.KnownIDs {
		known[id] = true
	}

	var recent []string
	for _, id := range m.state.Recent {
		if poolIDs[id] {
			recent = append(recent, id)
		}
	}

	var newCandidates []sources.PhotoItem
	if m.cfg.PrioritizeNewPhotos && len(known) > 0 {
		for _, p := range pool {
			if !known[p.PhotoID] {
				newCandidates = append(newCandidates, p)
			}
		}
	}

	var chosen sources.PhotoItem
	if len(newCandidates) > 0 {
		chosen = pick(newCandidates)
	} else {
		maxRecent := min(max(1, int(math.Round(float64(len(pool))*0.6))), max(0, len(pool)-1))
		recentWindow := make(map[string]bool)
		if maxRecent > 0 && len(recent) > 0 {
			start := max(0, len(recent)-maxRecent)
			for _, id := range recent[start:] {
				recentWindow[id] = true
			}
		}
		var candidates []sources.PhotoItem
		for _, p := range pool {
			if !recentWindow[p.PhotoID] {
				candidates = append(candidates, p)
			}
		}
		if len(candidates) > 0 {
			chosen = pick(candidates)
		} else {
			chosen = pick(pool)
		}
	}

	knownList := make([]string, 0, len(poolIDs))
	for id := range poolIDs {
		knownList = append(knownList, id)
	}
	sort.Strings(knownList)
	m.state.KnownIDs = knownList

	recent = append(recent, chosen.PhotoID)
	maxKeep := max(10, len(pool))
	if len(recent) > maxKeep {
		recent = recent[len(recent)-maxKeep:]
	}
	m.state.Recent = recent
	m.saveLocked()
	return chosen, nil
}

func (m *Manager) SetCurrent(item sources.PhotoItem, publishedFilename, imageURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Current = &CurrentPhoto{
		PhotoID:           item.PhotoID,
		Filename:          item.Filename,
		Source:            item.Source,
		PublishedFilename: publishedFilename,
		ImageURL:          imageURL,
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
	}
	m.saveLocked()
}

func (m *Manager) RecordPull(deviceID, pullID string, battery *int, nextCron, imageURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dev, ok := m.state.Devices[deviceID]
	if !ok {
		dev = &DeviceTelemetry{}
		m.state.Devices[deviceID] = dev
	}
	dev.LastPullAt = time.Now().UTC().Format(time.RFC3339)
	dev.NextCronTime = nextCron
	if battery != nil {
		b := *battery
		dev.Battery = &b
	}
	if imageURL != "" {
		dev.LastImageURL = imageURL
	}
	m.state.PendingPulls[pullID] = deviceID
	if len(m.state.PendingPulls) > 50 {
		for k := range m.state.PendingPulls {
			if k != pullID {
				delete(m.state.PendingPulls, k)
				if len(m.state.PendingPulls) <= 50 {
					break
				}
			}
		}
	}
	m.saveLocked()
}

func (m *Manager) RecordSignal(pullID string, success *bool) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	deviceID, ok := m.state.PendingPulls[pullID]
	if !ok {
		return "", false
	}
	delete(m.state.PendingPulls, pullID)
	dev, exists := m.state.Devices[deviceID]
	if !exists {
		dev = &DeviceTelemetry{}
		m.state.Devices[deviceID] = dev
	}
	dev.LastSignalAt = time.Now().UTC().Format(time.RFC3339)
	dev.LastPullSuccess = success
	m.saveLocked()
	return deviceID, true
}

// ComputeNextCronTime returns the next scheduled wake-up time in UTC RFC3339 ('...Z'),
// skipping any slot within driftWindow so early wakes don't double-trigger.
func ComputeNextCronTime(times []config.ScheduleTime, tzName string, nowUTC time.Time, driftWindow time.Duration) (string, error) {
	if len(times) == 0 {
		return "", fmt.Errorf("schedule times cannot be empty")
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return "", fmt.Errorf("load timezone %q: %w", tzName, err)
	}
	nowLocal := nowUTC.In(loc)

	nextAfter := func(ref time.Time) time.Time {
		y, mo, d := ref.Date()
		for _, st := range times {
			cand := time.Date(y, mo, d, st.Hour, st.Minute, 0, 0, loc)
			if cand.After(ref) {
				return cand
			}
		}
		tomorrow := ref.AddDate(0, 0, 1)
		ty, tmo, td := tomorrow.Date()
		return time.Date(ty, tmo, td, times[0].Hour, times[0].Minute, 0, 0, loc)
	}

	first := nextAfter(nowLocal)
	if delta := first.Sub(nowLocal); delta > 0 && delta <= driftWindow {
		first = nextAfter(first.Add(time.Second))
	}
	return first.UTC().Truncate(time.Second).Format(time.RFC3339), nil
}
