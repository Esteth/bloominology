from __future__ import annotations

import logging
import time
from dataclasses import dataclass
from pathlib import Path

from app.config import Settings
from app.synology import (
    IMAGE_EXTENSIONS,
    SynologyAlbum,
    SynologyPhoto,
    SynologyPhotosClient,
)

logger = logging.getLogger(__name__)


@dataclass(frozen=True)
class PhotoItem:
    photo_id: str
    filename: str
    source: str  # "synology" | "local"
    local_path: Path | None = None
    synology_photo: SynologyPhoto | None = None
    timestamp: int = 0


class PhotoPool:
    """Combines photos from a Synology Photos album and the local drop-in folder."""

    def __init__(self, settings: Settings) -> None:
        self.settings = settings
        self._synology: SynologyPhotosClient | None = None
        if settings.synology_enabled:
            self._synology = SynologyPhotosClient(
                base_url=settings.synology_url,
                username=settings.synology_username,
                password=settings.synology_password,
                verify_ssl=settings.synology_verify_ssl,
            )

        self._synology_album: SynologyAlbum | None = None
        self._synology_items: list[PhotoItem] = []
        self._last_sync_at: float = 0.0
        self._last_sync_error: str | None = None

    @property
    def last_sync_at(self) -> float:
        return self._last_sync_at

    @property
    def last_sync_error(self) -> str | None:
        return self._last_sync_error

    @property
    def synology_album(self) -> SynologyAlbum | None:
        return self._synology_album

    async def close(self) -> None:
        if self._synology is not None:
            await self._synology.close()

    def scan_local_folder(self) -> list[PhotoItem]:
        """List all supported images in the local drop-in folder."""
        folder = self.settings.local_photos_dir
        if not folder.exists() or not folder.is_dir():
            return []

        items: list[PhotoItem] = []
        for path in sorted(folder.iterdir()):
            if not path.is_file():
                continue
            if path.name.startswith("."):
                continue
            if path.suffix.lower() not in IMAGE_EXTENSIONS:
                continue
            stat = path.stat()
            items.append(
                PhotoItem(
                    photo_id=f"local:{path.name}",
                    filename=path.name,
                    source="local",
                    local_path=path,
                    timestamp=int(stat.st_mtime),
                )
            )
        return items

    async def sync_synology(self) -> list[PhotoItem]:
        """Refresh the Synology Photos album photo listing."""
        if not self._synology:
            self._synology_items = []
            self._last_sync_error = None
            return []

        try:
            album = await self._synology.find_album(
                album_name=self.settings.synology_album_name,
                album_id=self.settings.synology_album_id,
                space=self.settings.synology_space,
            )
            self._synology_album = album
            raw_photos = await self._synology.list_album_photos(album)
            self._synology_items = [
                PhotoItem(
                    photo_id=f"synology:{p.space}:{p.item_id}",
                    filename=p.filename,
                    source="synology",
                    synology_photo=p,
                    timestamp=p.time,
                )
                for p in raw_photos
            ]
            self._last_sync_at = time.time()
            self._last_sync_error = None
            self._prune_cache({p.photo_id for p in self._synology_items})
            logger.info(
                "Synced %d photos from Synology album '%s' (id=%d, space=%s)",
                len(self._synology_items),
                album.name,
                album.album_id,
                album.space,
            )
        except Exception as exc:
            self._last_sync_error = str(exc)
            logger.exception("Failed to sync Synology Photos album: %s", exc)
        return list(self._synology_items)

    async def get_all_photos(self, *, refresh_if_stale: bool = True) -> list[PhotoItem]:
        """Return combined list of Synology Photos + local drop-in folder photos."""
        if self._synology and refresh_if_stale:
            max_age = max(60, self.settings.synology_sync_interval_minutes * 60)
            if self._last_sync_at == 0.0 or (time.time() - self._last_sync_at) >= max_age:
                await self.sync_synology()

        local_items = self.scan_local_folder()
        return list(self._synology_items) + local_items

    def _cache_path(self, item: PhotoItem) -> Path:
        safe_id = item.photo_id.replace(":", "_")
        ext = Path(item.filename).suffix.lower() or ".jpg"
        return self.settings.cache_dir / f"{safe_id}{ext}"

    def _prune_cache(self, valid_ids: set[str]) -> None:
        cache_dir = self.settings.cache_dir
        if not cache_dir.exists():
            return
        valid_prefixes = {pid.replace(":", "_") for pid in valid_ids}
        for path in cache_dir.iterdir():
            if not path.is_file():
                continue
            if path.stem not in valid_prefixes:
                try:
                    path.unlink()
                except OSError:
                    pass

    async def load_photo_bytes(self, item: PhotoItem) -> bytes:
        """Load raw image bytes for a local or Synology photo (caching Synology downloads)."""
        if item.source == "local" and item.local_path is not None:
            return item.local_path.read_bytes()

        if item.source == "synology" and item.synology_photo is not None:
            cache_path = self._cache_path(item)
            if cache_path.exists():
                return cache_path.read_bytes()

            if self._synology is None:
                raise RuntimeError("Synology client is not enabled")
            raw = await self._synology.download_photo(item.synology_photo)
            cache_path.parent.mkdir(parents=True, exist_ok=True)
            cache_path.write_bytes(raw)
            return raw

        raise ValueError(f"Unsupported photo item: {item}")
