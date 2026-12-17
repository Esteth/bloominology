from __future__ import annotations

import logging
from dataclasses import dataclass
from typing import Any

import httpx

logger = logging.getLogger(__name__)

IMAGE_EXTENSIONS = {
    ".jpg",
    ".jpeg",
    ".png",
    ".webp",
    ".heic",
    ".heif",
    ".bmp",
    ".tif",
    ".tiff",
}


@dataclass(frozen=True)
class SynologyAlbum:
    album_id: int
    name: str
    space: str  # "personal", "shared_with_me", or "team"
    passphrase: str | None = None
    item_count: int = 0


@dataclass(frozen=True)
class SynologyPhoto:
    item_id: int
    filename: str
    space: str  # "personal", "shared_with_me", or "team"
    passphrase: str | None = None
    time: int = 0
    filesize: int = 0


class SynologyPhotosError(RuntimeError):
    """Raised when Synology Photos API calls fail."""


class SynologyPhotosClient:
    """Async client for Synology Photos (DSM 7+) Web API."""

    def __init__(
        self,
        base_url: str,
        username: str,
        password: str,
        verify_ssl: bool = False,
        timeout: float = 30.0,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.username = username
        self.password = password
        self.verify_ssl = verify_ssl
        self.timeout = timeout
        self._sid: str | None = None
        self._client: httpx.AsyncClient | None = None

    async def _get_client(self) -> httpx.AsyncClient:
        if self._client is None or self._client.is_closed:
            self._client = httpx.AsyncClient(
                base_url=self.base_url,
                verify=self.verify_ssl,
                timeout=self.timeout,
                follow_redirects=True,
            )
        return self._client

    async def close(self) -> None:
        if self._client is not None and not self._client.is_closed:
            await self._client.aclose()
        self._client = None
        self._sid = None

    async def login(self) -> str:
        """Authenticate with DSM and store the session ID."""
        client = await self._get_client()
        params = {
            "api": "SYNO.API.Auth",
            "version": "3",
            "method": "login",
            "account": self.username,
            "passwd": self.password,
            "session": "SynologyPhotos",
            "format": "cookie",
        }
        resp = await client.get("/webapi/auth.cgi", params=params)
        resp.raise_for_status()
        payload = resp.json()
        if not payload.get("success"):
            code = payload.get("error", {}).get("code")
            raise SynologyPhotosError(f"Synology login failed (error code: {code})")
        sid = payload.get("data", {}).get("sid")
        if not sid:
            raise SynologyPhotosError("Synology login succeeded without returning sid")
        self._sid = sid
        logger.info("Authenticated with Synology DSM at %s as %s", self.base_url, self.username)
        return sid

    async def _request_json(
        self,
        params: dict[str, Any],
        *,
        retry_auth: bool = True,
    ) -> dict[str, Any]:
        if not self._sid:
            await self.login()

        client = await self._get_client()
        req_params = dict(params)
        req_params["_sid"] = self._sid

        # Synology Photos endpoints live under /webapi/entry.cgi (and /photo/webapi/entry.cgi)
        resp = await client.get("/webapi/entry.cgi", params=req_params)
        resp.raise_for_status()
        payload = resp.json()

        if not payload.get("success"):
            code = payload.get("error", {}).get("code")
            # 105 = insufficient privilege, 106 = session timeout, 119 = SID not found
            if retry_auth and code in (106, 119):
                logger.info("Synology session expired (code %s); re-authenticating", code)
                self._sid = None
                await self.login()
                return await self._request_json(params, retry_auth=False)
            raise SynologyPhotosError(
                f"Synology API error for {params.get('api')}.{params.get('method')}: code={code}"
            )
        return payload

    async def list_albums(self, space: str = "both") -> list[SynologyAlbum]:
        """List accessible albums across Personal, Shared-with-me, and/or Shared Space."""
        albums: list[SynologyAlbum] = []
        seen: set[tuple[str, int]] = set()

        if space in ("personal", "both"):
            # 1. Personal albums (owned by this account)
            try:
                data = await self._request_json(
                    {
                        "api": "SYNO.Foto.Browse.Album",
                        "version": "2",
                        "method": "list",
                        "offset": 0,
                        "limit": 500,
                        "category": "normal",
                    }
                )
                for raw in data.get("data", {}).get("list", []):
                    aid = int(raw["id"])
                    key = ("personal", aid)
                    if key not in seen:
                        seen.add(key)
                        albums.append(
                            SynologyAlbum(
                                album_id=aid,
                                name=raw.get("name", ""),
                                space="personal",
                                passphrase=raw.get("passphrase") or None,
                                item_count=int(raw.get("item_count", 0)),
                            )
                        )
            except SynologyPhotosError as exc:
                logger.warning("Could not list personal albums: %s", exc)

            # 2. Albums shared with this account by other users (e.g. spouse's album)
            try:
                data = await self._request_json(
                    {
                        "api": "SYNO.Foto.Sharing.Misc",
                        "version": "2",
                        "method": "list_shared_with_me",
                        "offset": 0,
                        "limit": 500,
                    }
                )
                for raw in data.get("data", {}).get("list", []):
                    aid = int(raw["id"])
                    key = ("shared_with_me", aid)
                    if key not in seen:
                        seen.add(key)
                        albums.append(
                            SynologyAlbum(
                                album_id=aid,
                                name=raw.get("name", ""),
                                space="shared_with_me",
                                passphrase=raw.get("passphrase") or None,
                                item_count=int(raw.get("item_count", 0)),
                            )
                        )
            except SynologyPhotosError as exc:
                logger.debug("list_shared_with_me not available or failed: %s", exc)

        if space in ("shared", "both"):
            # 3. Shared Space (Team) albums
            try:
                data = await self._request_json(
                    {
                        "api": "SYNO.FotoTeam.Browse.Album",
                        "version": "2",
                        "method": "list",
                        "offset": 0,
                        "limit": 500,
                    }
                )
                for raw in data.get("data", {}).get("list", []):
                    aid = int(raw["id"])
                    key = ("team", aid)
                    if key not in seen:
                        seen.add(key)
                        albums.append(
                            SynologyAlbum(
                                album_id=aid,
                                name=raw.get("name", ""),
                                space="team",
                                passphrase=raw.get("passphrase") or None,
                                item_count=int(raw.get("item_count", 0)),
                            )
                        )
            except SynologyPhotosError as exc:
                logger.debug("Could not list Shared Space albums: %s", exc)

        return albums

    async def find_album(
        self,
        *,
        album_name: str = "",
        album_id: int | None = None,
        space: str = "both",
    ) -> SynologyAlbum:
        """Resolve an album by ID or case-insensitive name."""
        albums = await self.list_albums(space=space)
        if album_id is not None:
            for album in albums:
                if album.album_id == album_id:
                    return album
            raise SynologyPhotosError(
                f"Synology album ID {album_id} not found among {len(albums)} accessible albums"
            )

        target = album_name.strip().lower()
        for album in albums:
            if album.name.strip().lower() == target:
                return album

        available = ", ".join(f"'{a.name}' (id={a.album_id}, {a.space})" for a in albums) or "(none)"
        raise SynologyPhotosError(
            f"Synology album '{album_name}' not found. Accessible albums: {available}"
        )

    async def list_album_photos(self, album: SynologyAlbum) -> list[SynologyPhoto]:
        """List all photo items (excluding videos) in the given album."""
        api_name = (
            "SYNO.FotoTeam.Browse.Item"
            if album.space == "team"
            else "SYNO.Foto.Browse.Item"
        )
        photos: list[SynologyPhoto] = []
        offset = 0
        limit = 200

        while True:
            params: dict[str, Any] = {
                "api": api_name,
                "version": "1",
                "method": "list",
                "album_id": album.album_id,
                "offset": offset,
                "limit": limit,
                "type": "photo",
            }
            if album.passphrase:
                params["passphrase"] = album.passphrase

            data = await self._request_json(params)
            items = data.get("data", {}).get("list", [])
            if not items:
                break

            for raw in items:
                item_type = str(raw.get("type", "photo")).lower()
                filename = str(raw.get("filename", ""))
                if item_type != "photo":
                    continue
                ext = "." + filename.rsplit(".", 1)[-1].lower() if "." in filename else ""
                if ext and ext not in IMAGE_EXTENSIONS:
                    continue
                photos.append(
                    SynologyPhoto(
                        item_id=int(raw["id"]),
                        filename=filename or f"synology_{raw['id']}.jpg",
                        space=album.space,
                        passphrase=album.passphrase,
                        time=int(raw.get("time", 0)),
                        filesize=int(raw.get("filesize", 0)),
                    )
                )

            if len(items) < limit:
                break
            offset += limit

        return photos

    async def download_photo(self, photo: SynologyPhoto, *, retry_auth: bool = True) -> bytes:
        """Download original photo bytes from Synology Photos."""
        if not self._sid:
            await self.login()

        client = await self._get_client()
        api_name = (
            "SYNO.FotoTeam.Download"
            if photo.space == "team"
            else "SYNO.Foto.Download"
        )
        params: dict[str, Any] = {
            "api": api_name,
            "version": "1",
            "method": "download",
            "item_id": f"[{photo.item_id}]",
            "force_download": "true",
            "_sid": self._sid,
        }
        if photo.passphrase:
            params["passphrase"] = photo.passphrase

        resp = await client.get("/webapi/entry.cgi", params=params)
        resp.raise_for_status()

        # Synology returns JSON on error even for download endpoints
        content_type = resp.headers.get("content-type", "")
        if "application/json" in content_type:
            payload = resp.json()
            code = payload.get("error", {}).get("code")
            if retry_auth and code in (106, 119):
                self._sid = None
                await self.login()
                return await self.download_photo(photo, retry_auth=False)
            raise SynologyPhotosError(
                f"Failed to download Synology photo {photo.item_id} ({photo.filename}): code={code}"
            )

        return resp.content
