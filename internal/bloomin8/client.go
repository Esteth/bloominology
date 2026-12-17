package bloomin8

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type DeviceInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	SN      string `json:"sn"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Battery int    `json:"battery"`
}

func GetDeviceInfo(ctx context.Context, frameIP string) (DeviceInfo, error) {
	url := fmt.Sprintf("http://%s/deviceInfo", strings.TrimSpace(frameIP))
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return DeviceInfo{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return DeviceInfo{}, fmt.Errorf("could not reach Bloomin8 at %s (make sure the frame is awake by pressing its physical button once): %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return DeviceInfo{}, fmt.Errorf("Bloomin8 %s returned HTTP %d", url, resp.StatusCode)
	}
	var info DeviceInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return DeviceInfo{}, fmt.Errorf("decode deviceInfo: %w", err)
	}
	return info, nil
}

func ConfigurePullSettings(ctx context.Context, frameIP, upstreamURL, token, cronTime string, upstreamOn bool) (string, error) {
	url := fmt.Sprintf("http://%s/upstream/pull_settings", strings.TrimSpace(frameIP))
	payload := map[string]any{
		"upstream_on":  upstreamOn,
		"upstream_url": strings.TrimRight(upstreamURL, "/"),
		"token":        token,
		"cron_time":    cronTime,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to configure Bloomin8 at %s (make sure the frame is awake): %w", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Bloomin8 %s returned HTTP %d: %s", url, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return strings.TrimSpace(string(body)), nil
}
