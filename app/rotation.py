from __future__ import annotations

import json
import logging
import random
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any
from zoneinfo import ZoneInfo

from app.config import Settings
from app.sources import PhotoItem

logger = logging.getLogger(__name__)


def compute_next_cron_time(
    schedule_times: list[tuple[int, int]],
    tz_name: str,
    *,
    now_utc: datetime | None = None,
    drift_window: timedelta = timedelta(minutes=30),
) -> str:
    """Compute the next wake-up time in UTC ISO 8601 ('...Z') with a drift window."""
    if not schedule_times:
        raise ValueError("schedule_times cannot be empty")

    tz = ZoneInfo(tz_name)
    now_local = (now_utc or datetime.now(timezone.utc)).astimezone(tz)

    def _next_after(ref_local: datetime) -> datetime:
        today = ref_local.date()
        candidates = [
            datetime(today.year, today.month, today.day, h, m, 0, tzinfo=tz)
            for h, m in sorted(schedule_times)
        ]
        for candidate in candidates:
            if candidate > ref_local:
                return candidate
        tomorrow = today + timedelta(days=1)
        h0, m0 = sorted(schedule_times)[0]
        return datetime(tomorrow.year, tomorrow.month, tomorrow.day, h0, m0, 0, tzinfo=tz)

    first = _next_after(now_local)
    # If we woke slightly early for a slot, skip to the following slot so we don't double-wake
    if timedelta(0) < (first - now_local) <= drift_window:
        first = _next_after(first + timedelta(seconds=1))

    return (
        first.astimezone(timezone.utc)
        .replace(microsecond=0)
        .isoformat()
        .replace("+00:00", "Z")
    )


class RotationManager:
    """Persists rotation history, newly added photo tracking, and device telemetry."""

    def __init__(self, settings: Settings) -> None:
        self.settings = settings
        self.state_path: Path = settings.state_file
        self.state: dict[str, Any] = self._load()

    def _default_state(self) -> dict[str, Any]:
        return {
            "known_ids": [],
            "recent": [],
            "current": None,
            "devices": {},
            "pending_pulls": {},
        }

    def _load(self) -> dict[str, Any]:
        if not self.state_path.exists():
            return self._default_state()
        try:
            data = json.loads(self.state_path.read_text(encoding="utf-8"))
            base = self._default_state()
            base.update(data)
            return base
        except Exception as exc:
            logger.warning("Could not load state file %s: %s", self.state_path, exc)
            return self._default_state()

    def save(self) -> None:
        self.state_path.parent.mkdir(parents=True, exist_ok=True)
        tmp = self.state_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.state, indent=2), encoding="utf-8")
        tmp.replace(self.state_path)

    def choose_next(self, pool: list[PhotoItem], *, rng: random.Random | None = None) -> PhotoItem:
        """Select the next photo, prioritizing newly added ones and avoiding recent repeats."""
        if not pool:
            raise ValueError("Photo pool is empty")

        rand = rng or random
        pool_by_id = {p.photo_id: p for p in pool}
        pool_ids = set(pool_by_id.keys())

        known_ids: set[str] = set(self.state.get("known_ids", []))
        recent: list[str] = [pid for pid in self.state.get("recent", []) if pid in pool_ids]

        # Detect newly added photos (only if we already have an established baseline)
        new_candidates: list[PhotoItem] = []
        if self.settings.prioritize_new_photos and known_ids:
            new_candidates = [p for p in pool if p.photo_id not in known_ids]

        if new_candidates:
            chosen = rand.choice(new_candidates)
        else:
            # Keep up to 60% of the pool (at most len-1) in recent history
            max_recent = min(max(1, int(round(len(pool) * 0.6))), max(0, len(pool) - 1))
            recent_window = set(recent[-max_recent:]) if max_recent > 0 else set()
            candidates = [p for p in pool if p.photo_id not in recent_window]
            chosen = rand.choice(candidates or pool)

        # Update tracking
        known_ids.update(pool_ids)
        # Keep only currently valid IDs in known_ids so re-added photos are detected again
        self.state["known_ids"] = sorted(known_ids & pool_ids)

        recent.append(chosen.photo_id)
        max_keep = max(10, len(pool))
        self.state["recent"] = recent[-max_keep:]
        self.save()
        return chosen

    def set_current(
        self,
        item: PhotoItem,
        published_filename: str,
        image_url: str,
    ) -> None:
        self.state["current"] = {
            "photo_id": item.photo_id,
            "filename": item.filename,
            "source": item.source,
            "published_filename": published_filename,
            "image_url": image_url,
            "updated_at": datetime.now(timezone.utc).replace(microsecond=0).isoformat(),
        }
        self.save()

    def record_pull(
        self,
        *,
        device_id: str,
        pull_id: str,
        battery: int | None,
        next_cron_time: str,
        image_url: str | None,
    ) -> None:
        devices = self.state.setdefault("devices", {})
        dev = devices.setdefault(device_id, {})
        dev["last_pull_at"] = datetime.now(timezone.utc).replace(microsecond=0).isoformat()
        dev["next_cron_time"] = next_cron_time
        if battery is not None:
            dev["battery"] = battery
        if image_url is not None:
            dev["last_image_url"] = image_url

        pending = self.state.setdefault("pending_pulls", {})
        pending[pull_id] = device_id
        # Cap pending pulls map to last 50 entries
        if len(pending) > 50:
            for old_key in list(pending.keys())[:-50]:
                pending.pop(old_key, None)
        self.save()

    def record_signal(self, *, pull_id: str, success: bool | None) -> str | None:
        pending = self.state.setdefault("pending_pulls", {})
        device_id = pending.pop(pull_id, None)
        if device_id is None:
            return None
        devices = self.state.setdefault("devices", {})
        dev = devices.setdefault(device_id, {})
        dev["last_signal_at"] = datetime.now(timezone.utc).replace(microsecond=0).isoformat()
        dev["last_pull_success"] = success
        self.save()
        return device_id
