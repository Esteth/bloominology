package synology

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var NativeImageExtensions = map[string]bool{
	".jpg":  true,
	".jpeg": true,
	".png":  true,
	".gif":  true,
}

var SynologyPhotoExtensions = map[string]bool{
	".jpg":  true,
	".jpeg": true,
	".png":  true,
	".gif":  true,
	".heic": true,
	".heif": true,
	".webp": true,
	".bmp":  true,
	".tif":  true,
	".tiff": true,
}

type Album struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Space      string `json:"space"` // "personal", "shared_with_me", "team"
	Passphrase string `json:"passphrase,omitempty"`
	ItemCount  int    `json:"item_count"`
}

type Photo struct {
	ItemID    int
	UnitID    int
	CacheKey  string
	Filename  string
	Space     string // "personal", "shared_with_me", "team"
	Passphrase string
	Time      int64
	Filesize  int64
}

type Client struct {
	baseURL  string
	username string
	password string
	http     *http.Client

	mu        sync.Mutex
	sid       string
	synoToken string
}

func NewClient(baseURL, username, password string, verifySSL bool) *Client {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: !verifySSL}, //nolint:gosec
	}
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: tr,
		},
	}
}

type apiEnvelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *struct {
		Code int `json:"code"`
	} `json:"error"`
}

func (c *Client) Login(ctx context.Context) (string, error) {
	// Use SYNO.API.Auth v6 on /webapi/entry.cgi without a restrictive session scope
	// so non-admin Synology Photos users authenticate cleanly without 402 errors.
	form := url.Values{
		"api":               {"SYNO.API.Auth"},
		"version":           {"6"},
		"method":            {"login"},
		"account":           {c.username},
		"passwd":            {c.password},
		"format":            {"sid"},
		"enable_syno_token": {"yes"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/webapi/entry.cgi", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach Synology DSM at %s: %w", c.baseURL, err)
	}
	defer resp.Body.Close()

	var env apiEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return "", fmt.Errorf("decode synology auth response: %w", err)
	}
	if !env.Success {
		code := 0
		if env.Error != nil {
			code = env.Error.Code
		}
		return "", fmt.Errorf("synology login failed (error code %d)", code)
	}
	var data struct {
		SID       string `json:"sid"`
		SynoToken string `json:"synotoken"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || data.SID == "" {
		return "", fmt.Errorf("synology login succeeded without sid")
	}

	c.mu.Lock()
	c.sid = data.SID
	c.synoToken = data.SynoToken
	c.mu.Unlock()
	log.Printf("Authenticated with Synology DSM at %s as %s", c.baseURL, c.username)
	return data.SID, nil
}

func (c *Client) getAuth(ctx context.Context) (string, string, error) {
	c.mu.Lock()
	sid, tok := c.sid, c.synoToken
	c.mu.Unlock()
	if sid != "" {
		return sid, tok, nil
	}
	if _, err := c.Login(ctx); err != nil {
		return "", "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sid, c.synoToken, nil
}

func (c *Client) clearSID() {
	c.mu.Lock()
	c.sid = ""
	c.synoToken = ""
	c.mu.Unlock()
}

func (c *Client) callJSON(ctx context.Context, params url.Values, retryAuth bool) (json.RawMessage, error) {
	sid, synoToken, err := c.getAuth(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	for k, v := range params {
		q[k] = v
	}
	q.Set("_sid", sid)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/webapi/entry.cgi?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if synoToken != "" {
		req.Header.Set("X-SYNO-TOKEN", synoToken)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var env apiEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("decode synology API response: %w", err)
	}
	if !env.Success {
		code := 0
		if env.Error != nil {
			code = env.Error.Code
		}
		if retryAuth && (code == 106 || code == 119) {
			c.clearSID()
			if _, err := c.Login(ctx); err != nil {
				return nil, err
			}
			return c.callJSON(ctx, params, false)
		}
		return nil, fmt.Errorf("synology API error for %s.%s: code=%d", params.Get("api"), params.Get("method"), code)
	}
	return env.Data, nil
}

type albumListResp struct {
	List []struct {
		ID         int    `json:"id"`
		Name       string `json:"name"`
		Passphrase string `json:"passphrase"`
		ItemCount  int    `json:"item_count"`
	} `json:"list"`
}

func (c *Client) ListAlbums(ctx context.Context, space string) ([]Album, error) {
	// Authenticate upfront so connection/credential errors surface immediately
	if _, _, err := c.getAuth(ctx); err != nil {
		return nil, err
	}

	var albums []Album
	seen := make(map[string]bool)

	addList := func(spaceLabel string, raw json.RawMessage) {
		var parsed albumListResp
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return
		}
		for _, a := range parsed.List {
			key := fmt.Sprintf("%s:%d", spaceLabel, a.ID)
			if seen[key] {
				continue
			}
			seen[key] = true
			albums = append(albums, Album{
				ID:         a.ID,
				Name:       a.Name,
				Space:      spaceLabel,
				Passphrase: a.Passphrase,
				ItemCount:  a.ItemCount,
			})
		}
	}

	if space == "personal" || space == "both" {
		// 1. Personal + shared-with-me albums (DSM 7.2+ category=normal_share_with_me)
		if raw, err := c.callJSON(ctx, url.Values{
			"api":      {"SYNO.Foto.Browse.Album"},
			"version":  {"2"},
			"method":   {"list"},
			"offset":   {"0"},
			"limit":    {"500"},
			"category": {"normal_share_with_me"},
		}, true); err == nil {
			addList("personal", raw)
		} else {
			log.Printf("SYNO.Foto.Browse.Album (v2, normal_share_with_me): %v", err)
		}

		// 2. Fallback: SYNO.Foto.Browse.Album v1 without category filter
		if raw, err := c.callJSON(ctx, url.Values{
			"api":     {"SYNO.Foto.Browse.Album"},
			"version": {"1"},
			"method":  {"list"},
			"offset":  {"0"},
			"limit":   {"500"},
		}, true); err == nil {
			addList("personal", raw)
		} else {
			log.Printf("SYNO.Foto.Browse.Album (v1): %v", err)
		}

		// 3. Explicitly list albums shared with this user (e.g. spouse/admin shared album)
		if raw, err := c.callJSON(ctx, url.Values{
			"api":     {"SYNO.Foto.Sharing.Misc"},
			"version": {"1"},
			"method":  {"list_shared_with_me_album"},
			"offset":  {"0"},
			"limit":   {"500"},
		}, true); err == nil {
			addList("shared_with_me", raw)
		} else {
			log.Printf("SYNO.Foto.Sharing.Misc (list_shared_with_me_album): %v", err)
		}
	}

	if space == "shared" || space == "both" {
		if raw, err := c.callJSON(ctx, url.Values{
			"api":     {"SYNO.FotoTeam.Browse.Album"},
			"version": {"1"},
			"method":  {"list"},
			"offset":  {"0"},
			"limit":   {"500"},
		}, true); err == nil {
			addList("team", raw)
		} else {
			log.Printf("SYNO.FotoTeam.Browse.Album (v1): %v", err)
		}
	}

	return albums, nil
}

func (c *Client) FindAlbum(ctx context.Context, albumName string, albumID *int, space string) (Album, error) {
	albums, err := c.ListAlbums(ctx, space)
	if err != nil {
		return Album{}, err
	}
	if albumID != nil {
		for _, a := range albums {
			if a.ID == *albumID {
				return a, nil
			}
		}
		return Album{}, fmt.Errorf("synology album ID %d not found among %d accessible albums", *albumID, len(albums))
	}

	target := strings.ToLower(strings.TrimSpace(albumName))
	for _, a := range albums {
		if strings.ToLower(strings.TrimSpace(a.Name)) == target {
			return a, nil
		}
	}

	var names []string
	for _, a := range albums {
		names = append(names, fmt.Sprintf("'%s' (id=%d, %s)", a.Name, a.ID, a.Space))
	}
	if len(names) == 0 {
		return Album{}, fmt.Errorf("synology album %q not found (no accessible albums)", albumName)
	}
	return Album{}, fmt.Errorf("synology album %q not found; accessible: %s", albumName, strings.Join(names, ", "))
}

type itemListResp struct {
	List []struct {
		ID         int    `json:"id"`
		Filename   string `json:"filename"`
		Type       string `json:"type"`
		Time       int64  `json:"time"`
		Filesize   int64  `json:"filesize"`
		Additional *struct {
			Thumbnail *struct {
				UnitID   int    `json:"unit_id"`
				CacheKey string `json:"cache_key"`
			} `json:"thumbnail"`
		} `json:"additional"`
	} `json:"list"`
}

func (c *Client) ListAlbumPhotos(ctx context.Context, album Album) ([]Photo, error) {
	apiName := "SYNO.Foto.Browse.Item"
	if album.Space == "team" {
		apiName = "SYNO.FotoTeam.Browse.Item"
	}

	var photos []Photo
	const limit = 200
	for offset := 0; ; offset += limit {
		params := url.Values{
			"api":        {apiName},
			"version":    {"1"},
			"method":     {"list"},
			"offset":     {strconv.Itoa(offset)},
			"limit":      {strconv.Itoa(limit)},
			"additional": {`["thumbnail"]`},
		}
		// In Synology Photos, passphrase and album_id are mutually exclusive:
		// shared albums must be queried by passphrase alone (passing both returns code=120).
		if album.Passphrase != "" {
			params.Set("passphrase", album.Passphrase)
		} else {
			params.Set("album_id", strconv.Itoa(album.ID))
		}

		raw, err := c.callJSON(ctx, params, true)
		if err != nil {
			return nil, err
		}
		var parsed itemListResp
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		if len(parsed.List) == 0 {
			break
		}

		for _, it := range parsed.List {
			itemType := strings.ToLower(it.Type)
			if itemType == "video" {
				continue
			}
			ext := strings.ToLower(filepath.Ext(it.Filename))
			if ext != "" && !SynologyPhotoExtensions[ext] {
				continue
			}
			p := Photo{
				ItemID:     it.ID,
				Filename:   it.Filename,
				Space:      album.Space,
				Passphrase: album.Passphrase,
				Time:       it.Time,
				Filesize:   it.Filesize,
			}
			if p.Filename == "" {
				p.Filename = fmt.Sprintf("synology_%d.jpg", it.ID)
			}
			if it.Additional != nil && it.Additional.Thumbnail != nil {
				p.UnitID = it.Additional.Thumbnail.UnitID
				p.CacheKey = it.Additional.Thumbnail.CacheKey
			}
			photos = append(photos, p)
		}

		if len(parsed.List) < limit {
			break
		}
	}
	return photos, nil
}

// DownloadPhoto fetches original bytes for JPEG/PNG/GIF, or Synology's pre-transcoded
// XL JPEG preview for HEIC/WebP/RAW so iPhone photos work with zero C dependencies.
func (c *Client) DownloadPhoto(ctx context.Context, photo Photo) ([]byte, error) {
	ext := strings.ToLower(filepath.Ext(photo.Filename))
	if NativeImageExtensions[ext] {
		return c.downloadOriginal(ctx, photo, true)
	}
	if photo.UnitID != 0 && photo.CacheKey != "" {
		return c.downloadXLThumbnail(ctx, photo, true)
	}
	return c.downloadOriginal(ctx, photo, true)
}

func (c *Client) downloadOriginal(ctx context.Context, photo Photo, retryAuth bool) ([]byte, error) {
	sid, synoToken, err := c.getAuth(ctx)
	if err != nil {
		return nil, err
	}
	apiName := "SYNO.Foto.Download"
	if photo.Space == "team" {
		apiName = "SYNO.FotoTeam.Download"
	}
	params := url.Values{
		"api":            {apiName},
		"version":        {"1"},
		"method":         {"download"},
		"item_id":        {fmt.Sprintf("[%d]", photo.ItemID)},
		"force_download": {"true"},
		"_sid":           {sid},
	}
	if photo.Passphrase != "" {
		params.Set("passphrase", photo.Passphrase)
	}
	return c.downloadBytes(ctx, params, synoToken, retryAuth, func() ([]byte, error) {
		return c.downloadOriginal(ctx, photo, false)
	})
}

func (c *Client) downloadXLThumbnail(ctx context.Context, photo Photo, retryAuth bool) ([]byte, error) {
	sid, synoToken, err := c.getAuth(ctx)
	if err != nil {
		return nil, err
	}
	apiName := "SYNO.Foto.Thumbnail"
	if photo.Space == "team" {
		apiName = "SYNO.FotoTeam.Thumbnail"
	}
	params := url.Values{
		"api":       {apiName},
		"version":   {"2"},
		"method":    {"get"},
		"mode":      {"download"},
		"id":        {strconv.Itoa(photo.UnitID)},
		"type":      {"unit"},
		"size":      {"xl"},
		"cache_key": {photo.CacheKey},
		"_sid":      {sid},
	}
	if photo.Passphrase != "" {
		params.Set("passphrase", photo.Passphrase)
	}
	return c.downloadBytes(ctx, params, synoToken, retryAuth, func() ([]byte, error) {
		return c.downloadXLThumbnail(ctx, photo, false)
	})
}

func (c *Client) downloadBytes(
	ctx context.Context,
	params url.Values,
	synoToken string,
	retryAuth bool,
	retryFn func() ([]byte, error),
) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/webapi/entry.cgi?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if synoToken != "" {
		req.Header.Set("X-SYNO-TOKEN", synoToken)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		var env apiEnvelope
		if err := json.Unmarshal(body, &env); err == nil && !env.Success {
			code := 0
			if env.Error != nil {
				code = env.Error.Code
			}
			if retryAuth && (code == 106 || code == 119) {
				c.clearSID()
				if _, err := c.Login(ctx); err != nil {
					return nil, err
				}
				return retryFn()
			}
			return nil, fmt.Errorf("synology download failed (%s): code=%d", params.Get("api"), code)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("synology download HTTP %d", resp.StatusCode)
	}
	return body, nil
}
