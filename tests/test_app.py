from __future__ import annotations

import io
import random
from datetime import datetime, timezone
from pathlib import Path

from fastapi.testclient import TestClient
from PIL import Image, ImageDraw

from app.config import Settings
from app.imaging import render_for_frame
from app.main import create_app
from app.rotation import RotationManager, compute_next_cron_time
from app.sources import PhotoItem


def _make_test_image(width: int, height: int, color: tuple[int, int, int] = (40, 120, 200)) -> bytes:
    img = Image.new("RGB", (width, height), color)
    draw = ImageDraw.Draw(img)
    # Put high-contrast detail on the right side to exercise smart-crop
    draw.rectangle([width - 80, 20, width - 20, height - 20], fill=(255, 255, 255), outline=(0, 0, 0), width=4)
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=90)
    return buf.getvalue()


def test_render_for_frame_exact_dimensions_and_baseline_jpeg() -> None:
    # Landscape source into portrait 120x160 target
    raw = _make_test_image(400, 200)
    out = render_for_frame(raw, width=120, height=160, quality=88)

    with Image.open(io.BytesIO(out)) as result:
        assert result.format == "JPEG"
        assert result.size == (120, 160)
        assert result.mode == "RGB"
        assert not result.info.get("progressive", False)


def test_render_for_frame_rgba_png() -> None:
    img = Image.new("RGBA", (200, 400), (255, 0, 0, 128))
    buf = io.BytesIO()
    img.save(buf, format="PNG")
    out = render_for_frame(buf.getvalue(), width=120, height=160)

    with Image.open(io.BytesIO(out)) as result:
        assert result.size == (120, 160)
        assert result.mode == "RGB"


def test_compute_next_cron_time_respects_timezone_and_drift_window() -> None:
    # 2026-12-17 07:45 UTC == 02:45 EST (America/New_York, UTC-5)
    # Schedule is 03:00 EST -> 15 min away (within 30 min drift window),
    # so it should skip to tomorrow's 03:00 EST (2026-12-18 08:00:00Z).
    now_utc = datetime(2026, 12, 17, 7, 45, 0, tzinfo=timezone.utc)
    nxt = compute_next_cron_time([(3, 0)], "America/New_York", now_utc=now_utc)
    assert nxt == "2026-12-18T08:00:00Z"

    # 2026-12-17 06:00 UTC == 01:00 EST -> 2 hours before 03:00 EST -> same day
    earlier_utc = datetime(2026, 12, 17, 6, 0, 0, tzinfo=timezone.utc)
    nxt2 = compute_next_cron_time([(3, 0)], "America/New_York", now_utc=earlier_utc)
    assert nxt2 == "2026-12-17T08:00:00Z"


def test_rotation_prioritizes_new_photos_and_avoids_repeats(tmp_path: Path) -> None:
    cfg = Settings(
        data_dir=tmp_path / "data",
        local_photos_dir=tmp_path / "photos",
        prioritize_new_photos=True,
    )
    mgr = RotationManager(cfg)
    rng = random.Random(42)

    pool = [
        PhotoItem(photo_id=f"local:p{i}.jpg", filename=f"p{i}.jpg", source="local")
        for i in range(4)
    ]

    first = mgr.choose_next(pool, rng=rng)
    second = mgr.choose_next(pool, rng=rng)
    assert first.photo_id != second.photo_id

    # Add a brand new photo -> should be picked immediately next
    new_photo = PhotoItem(photo_id="local:brand_new.jpg", filename="brand_new.jpg", source="local")
    pool.append(new_photo)
    third = mgr.choose_next(pool, rng=rng)
    assert third.photo_id == "local:brand_new.jpg"


def test_eink_pull_image_and_signal_end_to_end(tmp_path: Path) -> None:
    photos_dir = tmp_path / "photos"
    data_dir = tmp_path / "data"
    photos_dir.mkdir()

    cfg = Settings(
        tz="America/New_York",
        public_base_url="http://192.168.1.50:8765",
        access_token="secret-token",
        schedule_times="03:00",
        frame_width=120,
        frame_height=160,
        synology_enabled=False,
        local_photos_dir=photos_dir,
        data_dir=data_dir,
    )
    app = create_app(cfg)

    with TestClient(app) as client:
        # 1. Unauthorized pull is rejected with X-Server-Timestamp header
        r = client.get("/eink_pull?device_id=dev1&pull_id=p1")
        assert r.status_code == 401
        assert "X-Server-Timestamp" in r.headers

        # 2. Empty pool returns status=204 in envelope with next_cron_time
        r = client.get(
            "/eink_pull?device_id=dev1&pull_id=p1&battery=82",
            headers={"X-Access-Token": "secret-token"},
        )
        assert r.status_code == 200
        body = r.json()
        assert body["status"] == 204
        assert body["data"]["next_cron_time"].endswith("Z")

        # 3. Upload a photo via /api/upload
        img_bytes = _make_test_image(300, 200)
        up = client.post(
            "/api/upload",
            files={"file": ("vacation.jpg", img_bytes, "image/jpeg")},
        )
        assert up.status_code == 200
        assert up.json()["filename"] == "vacation.jpg"

        # 4. Pull now returns SHOW with image_url and next_cron_time
        r = client.get(
            "/eink_pull?device_id=dev1&pull_id=p2&battery=81",
            headers={"X-Access-Token": "secret-token"},
        )
        assert r.status_code == 200
        body = r.json()
        assert body["status"] == 200
        assert body["type"] == "SHOW"
        image_url = body["data"]["image_url"]
        assert image_url.startswith("http://192.168.1.50:8765/images/")
        assert body["data"]["next_cron_time"].endswith("Z")

        # 5. Fetch the rendered image
        img_path = image_url.replace("http://192.168.1.50:8765", "")
        img_resp = client.get(img_path)
        assert img_resp.status_code == 200
        assert img_resp.headers["content-type"] == "image/jpeg"
        with Image.open(io.BytesIO(img_resp.content)) as rendered:
            assert rendered.size == (120, 160)

        # 6. Send /eink_signal confirmation
        sig = client.get(
            "/eink_signal?pull_id=p2&success=1",
            headers={"X-Access-Token": "secret-token"},
        )
        assert sig.status_code == 200
        assert sig.json()["status"] == 200

        # 7. Verify dashboard status reflects telemetry
        st = client.get("/api/status").json()
        assert st["photos"]["local"] == 1
        assert st["devices"]["dev1"]["battery"] == 81
        assert st["devices"]["dev1"]["last_pull_success"] is True
