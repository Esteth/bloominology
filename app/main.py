from __future__ import annotations

import asyncio
import logging
import re
import time
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

from fastapi import FastAPI, File, Header, HTTPException, Query, Request, UploadFile
from fastapi.responses import FileResponse, HTMLResponse, JSONResponse
from pydantic import BaseModel

from app.bloomin8 import Bloomin8Error, configure_pull_settings, get_device_info
from app.config import Settings
from app.imaging import render_for_frame
from app.rotation import RotationManager, compute_next_cron_time
from app.sources import PhotoItem, PhotoPool
from app.synology import IMAGE_EXTENSIONS

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
)
logger = logging.getLogger("bloominology")


def _server_timestamp() -> str:
    return str(int(datetime.now(timezone.utc).timestamp()))


def _bloomin8_json(payload: dict[str, Any], status_code: int = 200) -> JSONResponse:
    return JSONResponse(
        content=payload,
        status_code=status_code,
        headers={"X-Server-Timestamp": _server_timestamp()},
    )


def _sanitize_filename(name: str) -> str:
    base = Path(name).name
    clean = re.sub(r"[^A-Za-z0-9._-]+", "_", base).strip("._")
    return clean or f"upload_{int(time.time())}.jpg"


class SetupFrameRequest(BaseModel):
    frame_ip: str | None = None
    pull_in_seconds: int | None = None


def create_app(settings: Settings | None = None) -> FastAPI:
    cfg = settings or Settings()
    pool = PhotoPool(cfg)
    rotation = RotationManager(cfg)

    async def _background_sync_loop() -> None:
        if not cfg.synology_enabled:
            return
        interval = max(60, cfg.synology_sync_interval_minutes * 60)
        while True:
            await pool.sync_synology()
            await asyncio.sleep(interval)

    @asynccontextmanager
    async def lifespan(_app: FastAPI):
        cfg.data_dir.mkdir(parents=True, exist_ok=True)
        cfg.published_dir.mkdir(parents=True, exist_ok=True)
        cfg.local_photos_dir.mkdir(parents=True, exist_ok=True)

        sync_task: asyncio.Task[None] | None = None
        if cfg.synology_enabled:
            sync_task = asyncio.create_task(_background_sync_loop())
        try:
            yield
        finally:
            if sync_task is not None:
                sync_task.cancel()
                try:
                    await sync_task
                except asyncio.CancelledError:
                    pass
            await pool.close()

    app = FastAPI(title="Bloominology", version="1.0.0", lifespan=lifespan)
    app.state.settings = cfg
    app.state.pool = pool
    app.state.rotation = rotation

    async def _publish_next_photo(base_url: str) -> tuple[PhotoItem, str, str]:
        photos = await pool.get_all_photos(refresh_if_stale=True)
        if not photos:
            raise LookupError("No photos available in Synology Photos album or local folder")

        chosen = rotation.choose_next(photos)
        raw_bytes = await pool.load_photo_bytes(chosen)
        rendered = await asyncio.to_thread(
            render_for_frame,
            raw_bytes,
            width=cfg.frame_width,
            height=cfg.frame_height,
            quality=cfg.jpeg_quality,
            saturation_boost=cfg.saturation_boost,
            contrast_boost=cfg.contrast_boost,
        )

        cfg.published_dir.mkdir(parents=True, exist_ok=True)
        # Keep only the latest published image (plus remove stale ones)
        for existing in cfg.published_dir.iterdir():
            if existing.is_file():
                try:
                    existing.unlink()
                except OSError:
                    pass

        stamp = datetime.now(timezone.utc).strftime("%Y%m%d_%H%M%S")
        pub_name = f"frame_{stamp}.jpg"
        (cfg.published_dir / pub_name).write_bytes(rendered)

        image_url = f"{base_url.rstrip('/')}/images/{pub_name}"
        rotation.set_current(chosen, pub_name, image_url)
        logger.info("Published '%s' (%s) -> %s", chosen.filename, chosen.source, image_url)
        return chosen, pub_name, image_url

    # ------------------------------------------------------------------
    # Bloomin8 Upstream Schedule Pull Endpoints
    # ------------------------------------------------------------------

    @app.get("/eink_pull")
    async def eink_pull(
        request: Request,
        device_id: str | None = Query(default=None),
        pull_id: str | None = Query(default=None),
        cron_time: str | None = Query(default=None),
        battery: str | None = Query(default=None),
        x_access_token: str = Header(default="", alias="X-Access-Token"),
    ) -> JSONResponse:
        if not cfg.access_token or x_access_token != cfg.access_token:
            return _bloomin8_json(
                {"status": 401, "type": "ERROR", "message": "Unauthorized"},
                status_code=401,
            )

        if not device_id or not pull_id:
            return _bloomin8_json(
                {
                    "status": 400,
                    "type": "ERROR",
                    "message": "device_id and pull_id are required",
                },
                status_code=400,
            )

        battery_val: int | None = None
        if battery is not None:
            try:
                battery_val = int(battery)
            except ValueError:
                battery_val = None

        next_cron = compute_next_cron_time(cfg.parse_schedule_times(), cfg.tz)
        logger.info(
            "eink_pull from device_id=%s pull_id=%s battery=%s cron_time=%s -> next=%s",
            device_id,
            pull_id,
            battery_val,
            cron_time,
            next_cron,
        )

        # Force a fresh Synology sync on pull so newly added photos are picked up immediately
        if cfg.synology_enabled:
            await pool.sync_synology()

        base_url = cfg.public_base_url.rstrip("/") or str(request.base_url).rstrip("/")

        try:
            _chosen, _pub_name, image_url = await _publish_next_photo(base_url)
        except LookupError:
            rotation.record_pull(
                device_id=device_id,
                pull_id=pull_id,
                battery=battery_val,
                next_cron_time=next_cron,
                image_url=None,
            )
            return _bloomin8_json(
                {
                    "status": 204,
                    "message": "No photos available",
                    "data": {"next_cron_time": next_cron},
                },
                status_code=200,
            )
        except Exception as exc:
            logger.exception("Failed to prepare image for eink_pull: %s", exc)
            return _bloomin8_json(
                {"status": 500, "type": "ERROR", "message": "Failed to prepare image"},
                status_code=500,
            )

        rotation.record_pull(
            device_id=device_id,
            pull_id=pull_id,
            battery=battery_val,
            next_cron_time=next_cron,
            image_url=image_url,
        )

        return _bloomin8_json(
            {
                "status": 200,
                "type": "SHOW",
                "message": "Image retrieved successfully",
                "data": {
                    "next_cron_time": next_cron,
                    "image_url": image_url,
                },
            },
            status_code=200,
        )

    @app.get("/eink_signal")
    async def eink_signal(
        pull_id: str | None = Query(default=None),
        success: str | None = Query(default=None),
        x_access_token: str = Header(default="", alias="X-Access-Token"),
    ) -> JSONResponse:
        if not cfg.access_token or x_access_token != cfg.access_token:
            return _bloomin8_json(
                {"status": 401, "type": "ERROR", "message": "Unauthorized"},
                status_code=401,
            )

        if not pull_id:
            return _bloomin8_json(
                {"status": 400, "type": "ERROR", "message": "pull_id is required"},
                status_code=400,
            )

        success_val = None if success is None else (str(success).strip() == "1")
        device_id = rotation.record_signal(pull_id=pull_id, success=success_val)
        if device_id is None:
            return _bloomin8_json(
                {"status": 404, "type": "ERROR", "message": "Unknown or expired pull_id"},
                status_code=404,
            )

        logger.info(
            "eink_signal recorded: device_id=%s pull_id=%s success=%s",
            device_id,
            pull_id,
            success_val,
        )
        return _bloomin8_json({"status": 200, "message": "Feedback recorded"}, status_code=200)

    @app.get("/images/{filename}")
    async def serve_image(filename: str) -> FileResponse:
        safe = Path(filename).name
        path = cfg.published_dir / safe
        if not path.exists() or not path.is_file():
            raise HTTPException(status_code=404, detail="Image not found")
        return FileResponse(path, media_type="image/jpeg")

    # ------------------------------------------------------------------
    # Management, Upload & Setup API
    # ------------------------------------------------------------------

    @app.get("/api/status")
    async def api_status() -> dict[str, Any]:
        photos = await pool.get_all_photos(refresh_if_stale=False)
        synology_count = sum(1 for p in photos if p.source == "synology")
        local_count = sum(1 for p in photos if p.source == "local")
        next_cron = compute_next_cron_time(cfg.parse_schedule_times(), cfg.tz)
        return {
            "schedule_times": cfg.schedule_times,
            "tz": cfg.tz,
            "next_scheduled_wake_utc": next_cron,
            "frame_resolution": f"{cfg.frame_width}x{cfg.frame_height}",
            "public_base_url": cfg.public_base_url,
            "bloomin8_ip": cfg.bloomin8_ip,
            "photos": {
                "total": len(photos),
                "synology": synology_count,
                "local": local_count,
            },
            "synology": {
                "enabled": cfg.synology_enabled,
                "album": (
                    {
                        "id": pool.synology_album.album_id,
                        "name": pool.synology_album.name,
                        "space": pool.synology_album.space,
                    }
                    if pool.synology_album
                    else None
                ),
                "last_sync_at": pool.last_sync_at or None,
                "last_sync_error": pool.last_sync_error,
            },
            "current": rotation.state.get("current"),
            "devices": rotation.state.get("devices", {}),
        }

    @app.post("/api/sync")
    async def api_sync() -> dict[str, Any]:
        if cfg.synology_enabled:
            await pool.sync_synology()
        photos = await pool.get_all_photos(refresh_if_stale=False)
        return {
            "total": len(photos),
            "synology": sum(1 for p in photos if p.source == "synology"),
            "local": sum(1 for p in photos if p.source == "local"),
            "error": pool.last_sync_error,
        }

    @app.post("/api/rotate")
    async def api_rotate(request: Request) -> dict[str, Any]:
        base_url = cfg.public_base_url.rstrip("/") or str(request.base_url).rstrip("/")
        try:
            chosen, pub_name, image_url = await _publish_next_photo(base_url)
        except LookupError as exc:
            raise HTTPException(status_code=404, detail=str(exc)) from exc
        return {
            "photo_id": chosen.photo_id,
            "filename": chosen.filename,
            "source": chosen.source,
            "published_filename": pub_name,
            "image_url": image_url,
        }

    @app.post("/api/upload")
    async def api_upload(file: UploadFile = File(...)) -> dict[str, Any]:
        if not file.filename:
            raise HTTPException(status_code=400, detail="Missing filename")
        clean_name = _sanitize_filename(file.filename)
        ext = Path(clean_name).suffix.lower()
        if ext not in IMAGE_EXTENSIONS:
            raise HTTPException(
                status_code=400,
                detail=f"Unsupported file type '{ext}'. Allowed: {sorted(IMAGE_EXTENSIONS)}",
            )

        cfg.local_photos_dir.mkdir(parents=True, exist_ok=True)
        dest = cfg.local_photos_dir / clean_name
        if dest.exists():
            dest = cfg.local_photos_dir / f"{dest.stem}_{int(time.time())}{dest.suffix}"

        content = await file.read()
        dest.write_bytes(content)
        logger.info("Uploaded local photo '%s' (%d bytes)", dest.name, len(content))
        return {"filename": dest.name, "size": len(content)}

    @app.post("/api/setup-frame")
    async def api_setup_frame(body: SetupFrameRequest) -> dict[str, Any]:
        frame_ip = (body.frame_ip or cfg.bloomin8_ip).strip()
        if not frame_ip:
            raise HTTPException(
                status_code=400,
                detail="Provide frame_ip in the request or set BLOOMIN8_IP in .env",
            )

        try:
            info = await get_device_info(frame_ip)
            if body.pull_in_seconds is not None and body.pull_in_seconds > 0:
                first_cron = (
                    (datetime.now(timezone.utc) + timedelta(seconds=body.pull_in_seconds))
                    .replace(microsecond=0)
                    .isoformat()
                    .replace("+00:00", "Z")
                )
            else:
                first_cron = compute_next_cron_time(cfg.parse_schedule_times(), cfg.tz)

            reply = await configure_pull_settings(
                frame_ip,
                upstream_url=cfg.public_base_url,
                token=cfg.access_token,
                cron_time=first_cron,
                upstream_on=True,
            )
        except Bloomin8Error as exc:
            raise HTTPException(status_code=502, detail=str(exc)) from exc

        return {
            "configured": True,
            "frame_ip": frame_ip,
            "upstream_url": cfg.public_base_url,
            "first_cron_time_utc": first_cron,
            "frame_reply": reply,
            "device_info": {
                "name": info.get("name"),
                "width": info.get("width"),
                "height": info.get("height"),
                "battery": info.get("battery"),
                "version": info.get("version"),
                "sn": info.get("sn"),
            },
        }

    # ------------------------------------------------------------------
    # Built-in LAN Dashboard
    # ------------------------------------------------------------------

    @app.get("/", response_class=HTMLResponse)
    async def dashboard() -> str:
        return DASHBOARD_HTML

    return app


DASHBOARD_HTML = """<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>Bloominology — Bloomin8 + Synology Photos</title>
  <style>
    :root {
      --bg: #f6f5f0; --card: #ffffff; --text: #1f2328; --muted: #59636e;
      --border: #e1dfd8; --accent: #2c6e49; --accent-hover: #215437; --danger: #b42318;
    }
    * { box-sizing: border-box; }
    body {
      margin: 0; font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif;
      background: var(--bg); color: var(--text); line-height: 1.5;
    }
    .wrap { max-width: 960px; margin: 0 auto; padding: 24px 16px 48px; }
    h1 { margin: 0 0 4px; font-size: 1.6rem; }
    .sub { color: var(--muted); margin: 0 0 24px; font-size: 0.95rem; }
    .grid { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; }
    @media (max-width: 720px) { .grid { grid-template-columns: 1fr; } }
    .card {
      background: var(--card); border: 1px solid var(--border);
      border-radius: 12px; padding: 18px;
    }
    .card h2 { margin: 0 0 12px; font-size: 1.05rem; }
    .stat { display: flex; justify-content: space-between; padding: 6px 0; border-bottom: 1px solid #f0eee8; font-size: 0.92rem; }
    .stat:last-child { border-bottom: none; }
    .muted { color: var(--muted); }
    .err { color: var(--danger); font-size: 0.88rem; margin-top: 8px; }
    .ok { color: var(--accent); font-size: 0.88rem; margin-top: 8px; }
    .btn {
      display: inline-block; background: var(--accent); color: #fff; border: none;
      border-radius: 8px; padding: 8px 14px; font-size: 0.9rem; cursor: pointer;
    }
    .btn:hover { background: var(--accent-hover); }
    .btn.sec { background: #e8e6df; color: var(--text); }
    .btn.sec:hover { background: #dcd9cf; }
    .row { display: flex; gap: 8px; flex-wrap: wrap; margin-top: 12px; align-items: center; }
    input[type="text"], input[type="number"] {
      padding: 8px 10px; border: 1px solid var(--border); border-radius: 8px; font-size: 0.9rem;
    }
    .preview-box {
      margin-top: 12px; text-align: center; background: #efede6;
      border-radius: 10px; padding: 12px; min-height: 200px;
      display: flex; align-items: center; justify-content: center;
    }
    .preview-box img { max-width: 100%; max-height: 420px; border-radius: 6px; box-shadow: 0 4px 16px rgba(0,0,0,0.12); }
    code { background: #efede6; padding: 2px 5px; border-radius: 4px; font-size: 0.85rem; }
  </style>
</head>
<body>
  <div class="wrap">
    <h1>Bloominology</h1>
    <p class="sub">Nightly Synology Photos rotation for your Bloomin8 E-Ink Frame</p>

    <div class="grid">
      <div class="card">
        <h2>Status &amp; Photo Pool</h2>
        <div id="status-rows">Loading...</div>
        <div class="row">
          <button class="btn" onclick="syncNow()">Sync Album Now</button>
          <button class="btn sec" onclick="rotateNow()">Preview Next Photo</button>
        </div>
        <div id="sync-msg"></div>
      </div>

      <div class="card">
        <h2>Current Rendered Photo</h2>
        <div id="current-meta" class="muted" style="font-size:0.9rem;">None yet</div>
        <div class="preview-box" id="preview-box">
          <span class="muted">Click "Preview Next Photo" or wait for the next pull</span>
        </div>
      </div>

      <div class="card">
        <h2>Upload Photo to Drop-in Folder</h2>
        <p class="muted" style="font-size:0.9rem;margin-top:0;">
          Add extra photos directly into the rotation pool (JPG, PNG, HEIC, WebP).
        </p>
        <form id="upload-form" class="row">
          <input type="file" id="photo-file" accept=".jpg,.jpeg,.png,.webp,.heic,.heif" required />
          <button type="submit" class="btn">Upload</button>
        </form>
        <div id="upload-msg"></div>
      </div>

      <div class="card">
        <h2>One-Time Frame Setup</h2>
        <p class="muted" style="font-size:0.9rem;margin-top:0;">
          Press the physical button on your Bloomin8 frame to wake it, then click Configure to bind it to this NAS.
        </p>
        <div class="row">
          <input type="text" id="frame-ip" placeholder="Bloomin8 IP (e.g. 192.168.1.128)" style="flex:1;" />
          <button class="btn" onclick="setupFrame(null)">Configure (Nightly)</button>
          <button class="btn sec" onclick="setupFrame(60)">Test Pull in 60s</button>
        </div>
        <div id="setup-msg"></div>
      </div>
    </div>
  </div>

  <script>
    async function loadStatus() {
      const res = await fetch('/api/status');
      const d = await res.json();
      if (d.bloomin8_ip && !document.getElementById('frame-ip').value) {
        document.getElementById('frame-ip').value = d.bloomin8_ip;
      }
      const devices = Object.entries(d.devices || {});
      const devSummary = devices.length
        ? devices.map(([id, s]) => `${id}: ${s.battery ?? '?'}% batt, last pull ${s.last_pull_at || 'never'}`).join('<br>')
        : 'Waiting for first pull';

      const albumTxt = d.synology.enabled
        ? (d.synology.album ? `${d.synology.album.name} (${d.synology.album.space})` : 'Not synced yet')
        : 'Disabled (local folder only)';

      document.getElementById('status-rows').innerHTML = `
        <div class="stat"><span class="muted">Schedule (${d.tz})</span><span><code>${d.schedule_times}</code></span></div>
        <div class="stat"><span class="muted">Next Wake (UTC)</span><span><code>${d.next_scheduled_wake_utc}</code></span></div>
        <div class="stat"><span class="muted">Frame Resolution</span><span>${d.frame_resolution}</span></div>
        <div class="stat"><span class="muted">Synology Album</span><span>${albumTxt}</span></div>
        <div class="stat"><span class="muted">Photos in Pool</span><span>${d.photos.total} (${d.photos.synology} Synology + ${d.photos.local} local)</span></div>
        <div class="stat"><span class="muted">Frame Telemetry</span><span style="text-align:right">${devSummary}</span></div>
        ${d.synology.last_sync_error ? `<div class="err">Sync error: ${d.synology.last_sync_error}</div>` : ''}
      `;

      if (d.current && d.current.published_filename) {
        document.getElementById('current-meta').textContent =
          `${d.current.filename} (${d.current.source}) — rendered ${d.current.updated_at}`;
        document.getElementById('preview-box').innerHTML =
          `<img src="/images/${encodeURIComponent(d.current.published_filename)}?t=${Date.now()}" alt="Current frame photo" />`;
      }
    }

    async function syncNow() {
      const el = document.getElementById('sync-msg');
      el.className = 'muted'; el.textContent = 'Syncing...';
      const res = await fetch('/api/sync', { method: 'POST' });
      const d = await res.json();
      el.className = d.error ? 'err' : 'ok';
      el.textContent = d.error ? `Error: ${d.error}` : `Synced! ${d.total} photos ready (${d.synology} Synology, ${d.local} local).`;
      loadStatus();
    }

    async function rotateNow() {
      const el = document.getElementById('sync-msg');
      el.className = 'muted'; el.textContent = 'Rendering next photo...';
      const res = await fetch('/api/rotate', { method: 'POST' });
      const d = await res.json();
      if (!res.ok) { el.className = 'err'; el.textContent = d.detail || 'Failed'; return; }
      el.className = 'ok'; el.textContent = `Rendered: ${d.filename}`;
      loadStatus();
    }

    document.getElementById('upload-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const el = document.getElementById('upload-msg');
      const fileInput = document.getElementById('photo-file');
      if (!fileInput.files.length) return;
      const fd = new FormData();
      fd.append('file', fileInput.files[0]);
      el.className = 'muted'; el.textContent = 'Uploading...';
      const res = await fetch('/api/upload', { method: 'POST', body: fd });
      const d = await res.json();
      if (!res.ok) { el.className = 'err'; el.textContent = d.detail || 'Upload failed'; return; }
      el.className = 'ok'; el.textContent = `Uploaded ${d.filename}! It will be prioritized in rotation.`;
      fileInput.value = '';
      loadStatus();
    });

    async function setupFrame(pullInSeconds) {
      const el = document.getElementById('setup-msg');
      const frameIp = document.getElementById('frame-ip').value.trim();
      el.className = 'muted'; el.textContent = 'Contacting Bloomin8 frame...';
      const res = await fetch('/api/setup-frame', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ frame_ip: frameIp || null, pull_in_seconds: pullInSeconds })
      });
      const d = await res.json();
      if (!res.ok) { el.className = 'err'; el.textContent = d.detail || 'Setup failed'; return; }
      const info = d.device_info || {};
      el.className = 'ok';
      el.textContent = `Configured ${info.name || frameIp} (${info.width}x${info.height}, ${info.battery ?? '?'}% batt). First pull: ${d.first_cron_time_utc}`;
    }

    loadStatus();
  </script>
</body>
</html>
"""

app = create_app()
