from __future__ import annotations

import logging
from typing import Any

import httpx

logger = logging.getLogger(__name__)


class Bloomin8Error(RuntimeError):
    """Raised when communicating with the Bloomin8 frame fails."""


async def get_device_info(frame_ip: str, *, timeout: float = 10.0) -> dict[str, Any]:
    """Fetch GET /deviceInfo from an awake Bloomin8 frame."""
    url = f"http://{frame_ip.strip()}/deviceInfo"
    try:
        async with httpx.AsyncClient(timeout=timeout) as client:
            resp = await client.get(url)
            resp.raise_for_status()
            return resp.json()
    except Exception as exc:
        raise Bloomin8Error(
            f"Could not reach Bloomin8 at {url}. Make sure the frame is awake "
            f"(press its physical button once) and on the same network. ({exc})"
        ) from exc


async def get_pull_settings(frame_ip: str, *, timeout: float = 10.0) -> dict[str, Any]:
    """Fetch GET /upstream/pull_settings from an awake Bloomin8 frame."""
    url = f"http://{frame_ip.strip()}/upstream/pull_settings"
    try:
        async with httpx.AsyncClient(timeout=timeout) as client:
            resp = await client.get(url)
            resp.raise_for_status()
            return resp.json()
    except Exception as exc:
        raise Bloomin8Error(f"Failed to read pull settings from {url}: {exc}") from exc


async def configure_pull_settings(
    frame_ip: str,
    *,
    upstream_url: str,
    token: str,
    cron_time: str,
    upstream_on: bool = True,
    timeout: float = 10.0,
) -> str:
    """Configure PUT /upstream/pull_settings on an awake Bloomin8 frame."""
    url = f"http://{frame_ip.strip()}/upstream/pull_settings"
    payload = {
        "upstream_on": upstream_on,
        "upstream_url": upstream_url.rstrip("/"),
        "token": token,
        "cron_time": cron_time,
    }
    try:
        async with httpx.AsyncClient(timeout=timeout) as client:
            resp = await client.put(url, json=payload)
            resp.raise_for_status()
            return resp.text
    except Exception as exc:
        raise Bloomin8Error(
            f"Failed to configure Bloomin8 at {url}. Make sure the frame is awake. ({exc})"
        ) from exc
