package sources

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Esteth/bloominology/internal/config"
	"github.com/Esteth/bloominology/internal/synology"
)

type PhotoItem struct {
	PhotoID   string
	Filename  string
	Source    string // "synology" or "local"
	LocalPath string
	Synology  *synology.Photo
	Timestamp int64
}

type Pool struct {
	cfg      config.Settings
	synology *synology.Client

	mu            sync.RWMutex
	synologyAlbum *synology.Album
	synologyItems []PhotoItem
	lastSyncAt    time.Time
	lastSyncError string
}

func NewPool(cfg config.Settings) *Pool {
	p := &Pool{cfg: cfg}
	if cfg.SynologyEnabled {
		p.synology = synology.NewClient(
			cfg.SynologyURL,
			cfg.SynologyUsername,
			cfg.SynologyPassword,
			cfg.SynologyVerifySSL,
		)
	}
	return p
}

func (p *Pool) Status() (album *synology.Album, lastSync time.Time, lastErr string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.synologyAlbum != nil {
		cp := *p.synologyAlbum
		album = &cp
	}
	return album, p.lastSyncAt, p.lastSyncError
}

func (p *Pool) ScanLocalFolder() []PhotoItem {
	entries, err := os.ReadDir(p.cfg.LocalPhotosDir)
	if err != nil {
		return nil
	}
	var items []PhotoItem
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if !synology.NativeImageExtensions[ext] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		items = append(items, PhotoItem{
			PhotoID:   "local:" + entry.Name(),
			Filename:  entry.Name(),
			Source:    "local",
			LocalPath: filepath.Join(p.cfg.LocalPhotosDir, entry.Name()),
			Timestamp: info.ModTime().Unix(),
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Filename < items[j].Filename })
	return items
}

func (p *Pool) SyncSynology(ctx context.Context) []PhotoItem {
	if p.synology == nil {
		p.mu.Lock()
		p.synologyItems = nil
		p.lastSyncError = ""
		p.mu.Unlock()
		return nil
	}

	album, err := p.synology.FindAlbum(ctx, p.cfg.SynologyAlbumName, p.cfg.SynologyAlbumID, p.cfg.SynologySpace)
	if err != nil {
		p.mu.Lock()
		p.lastSyncError = err.Error()
		p.mu.Unlock()
		log.Printf("Failed to find Synology album: %v", err)
		return p.cachedSynologyItems()
	}

	rawPhotos, err := p.synology.ListAlbumPhotos(ctx, album)
	if err != nil {
		p.mu.Lock()
		p.lastSyncError = err.Error()
		p.mu.Unlock()
		log.Printf("Failed to list Synology album photos: %v", err)
		return p.cachedSynologyItems()
	}

	items := make([]PhotoItem, 0, len(rawPhotos))
	validPrefixes := make(map[string]bool, len(rawPhotos))
	for _, sp := range rawPhotos {
		spCopy := sp
		id := fmt.Sprintf("synology:%s:%d", sp.Space, sp.ItemID)
		validPrefixes[strings.ReplaceAll(id, ":", "_")] = true
		items = append(items, PhotoItem{
			PhotoID:   id,
			Filename:  sp.Filename,
			Source:    "synology",
			Synology:  &spCopy,
			Timestamp: sp.Time,
		})
	}

	p.mu.Lock()
	p.synologyAlbum = &album
	p.synologyItems = items
	p.lastSyncAt = time.Now().UTC()
	p.lastSyncError = ""
	p.mu.Unlock()

	p.pruneCache(validPrefixes)
	log.Printf("Synced %d photos from Synology album %q (id=%d, space=%s)", len(items), album.Name, album.ID, album.Space)
	return items
}

func (p *Pool) cachedSynologyItems() []PhotoItem {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]PhotoItem, len(p.synologyItems))
	copy(out, p.synologyItems)
	return out
}

func (p *Pool) GetAllPhotos(ctx context.Context, refreshIfStale bool) []PhotoItem {
	if p.synology != nil && refreshIfStale {
		p.mu.RLock()
		last := p.lastSyncAt
		p.mu.RUnlock()
		maxAge := time.Duration(max(1, p.cfg.SynologySyncIntervalMinutes)) * time.Minute
		if last.IsZero() || time.Since(last) >= maxAge {
			p.SyncSynology(ctx)
		}
	}

	syno := p.cachedSynologyItems()
	local := p.ScanLocalFolder()
	all := make([]PhotoItem, 0, len(syno)+len(local))
	all = append(all, syno...)
	all = append(all, local...)
	return all
}

func (p *Pool) cachePath(item PhotoItem) string {
	safe := strings.ReplaceAll(item.PhotoID, ":", "_")
	return filepath.Join(p.cfg.CacheDir(), safe+".img")
}

func (p *Pool) pruneCache(validPrefixes map[string]bool) {
	entries, err := os.ReadDir(p.cfg.CacheDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if !validPrefixes[stem] {
			_ = os.Remove(filepath.Join(p.cfg.CacheDir(), e.Name()))
		}
	}
}

func (p *Pool) LoadPhotoBytes(ctx context.Context, item PhotoItem) ([]byte, error) {
	if item.Source == "local" && item.LocalPath != "" {
		return os.ReadFile(item.LocalPath)
	}
	if item.Source == "synology" && item.Synology != nil {
		cp := p.cachePath(item)
		if data, err := os.ReadFile(cp); err == nil {
			return data, nil
		}
		if p.synology == nil {
			return nil, fmt.Errorf("synology client not enabled")
		}
		data, err := p.synology.DownloadPhoto(ctx, *item.Synology)
		if err != nil {
			return nil, err
		}
		_ = os.MkdirAll(p.cfg.CacheDir(), 0o755)
		_ = os.WriteFile(cp, data, 0o644)
		return data, nil
	}
	return nil, fmt.Errorf("unsupported photo item: %+v", item)
}
