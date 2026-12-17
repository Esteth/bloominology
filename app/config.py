from __future__ import annotations

from pathlib import Path
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(
        env_file=".env",
        env_file_encoding="utf-8",
        extra="ignore",
    )

    # Server & Schedule
    tz: str = "America/New_York"
    port: int = 8765
    public_base_url: str = "http://localhost:8765"
    access_token: str = "change-me-to-a-random-secret"
    schedule_times: str = "03:00"

    # Bloomin8 frame
    bloomin8_ip: str = ""
    frame_width: int = 1200
    frame_height: int = 1600
    jpeg_quality: int = 90
    saturation_boost: float = 1.0
    contrast_boost: float = 1.0

    # Synology Photos
    synology_enabled: bool = False
    synology_url: str = "http://192.168.1.50:5000"
    synology_username: str = ""
    synology_password: str = ""
    synology_verify_ssl: bool = False
    synology_album_name: str = "Bloomin8"
    synology_album_id: int | None = None
    synology_space: str = "both"  # "personal", "shared", or "both"
    synology_sync_interval_minutes: int = 60

    # Paths & Rotation
    local_photos_dir: Path = Path("/photos")
    data_dir: Path = Path("/data")
    prioritize_new_photos: bool = True

    @property
    def cache_dir(self) -> Path:
        return self.data_dir / "cache"

    @property
    def published_dir(self) -> Path:
        return self.data_dir / "published"

    @property
    def state_file(self) -> Path:
        return self.data_dir / "state.json"

    def parse_schedule_times(self) -> list[tuple[int, int]]:
        """Parse SCHEDULE_TIMES like '03:00' or '03:00,15:30' into sorted (hour, minute) tuples."""
        result: list[tuple[int, int]] = []
        for raw in self.schedule_times.split(","):
            part = raw.strip()
            if not part:
                continue
            if ":" in part:
                h_str, m_str = part.split(":", 1)
                hour, minute = int(h_str), int(m_str)
            else:
                hour, minute = int(part), 0
            if not (0 <= hour <= 23 and 0 <= minute <= 59):
                raise ValueError(f"Invalid schedule time: {part!r}")
            result.append((hour, minute))
        if not result:
            raise ValueError("SCHEDULE_TIMES must contain at least one HH:MM time")
        return sorted(set(result))
