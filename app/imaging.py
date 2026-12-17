from __future__ import annotations

import io
import logging
from PIL import Image, ImageEnhance, ImageFilter, ImageOps

logger = logging.getLogger(__name__)

try:
    import pillow_heif

    pillow_heif.register_heif_opener()
except ImportError:
    logger.warning("pillow-heif not installed; HEIC/HEIF photos will not be supported")


def _compute_smart_crop_box(
    img: Image.Image,
    target_width: int,
    target_height: int,
) -> tuple[int, int, int, int]:
    """Find the best (left, top, right, bottom) crop box using edge-energy salience."""
    src_w, src_h = img.size
    target_ratio = target_width / target_height
    src_ratio = src_w / src_h

    # Already matches aspect ratio closely
    if abs(src_ratio - target_ratio) < 1e-3:
        return (0, 0, src_w, src_h)

    # Downscale for fast edge-energy analysis
    analysis_max = 160
    scale = min(1.0, analysis_max / max(src_w, src_h))
    aw = max(16, int(round(src_w * scale)))
    ah = max(16, int(round(src_h * scale)))

    gray = img.convert("L").resize((aw, ah), Image.Resampling.BILINEAR)
    edges = gray.filter(ImageFilter.FIND_EDGES)
    pixels = list(edges.getdata())

    if src_ratio > target_ratio:
        # Image is wider than target -> crop horizontally
        crop_w = int(round(src_h * target_ratio))
        crop_w = max(1, min(src_w, crop_w))
        win_w = max(1, min(aw, int(round(ah * target_ratio))))

        # Column energies
        col_energy = [0.0] * aw
        for y in range(ah):
            row_offset = y * aw
            for x in range(aw):
                col_energy[x] += pixels[row_offset + x]

        # Prefix sums for O(1) window energy
        prefix = [0.0] * (aw + 1)
        for x in range(aw):
            prefix[x + 1] = prefix[x] + col_energy[x]

        max_x = aw - win_w
        if max_x <= 0:
            left = (src_w - crop_w) // 2
            return (left, 0, left + crop_w, src_h)

        best_x = max_x // 2
        best_score = -1.0
        center_x = max_x / 2.0
        for x in range(max_x + 1):
            energy = prefix[x + win_w] - prefix[x]
            # Gentle center preference (up to 12% bonus at center)
            dist = abs(x - center_x) / max(1.0, center_x)
            score = energy * (1.0 + 0.12 * (1.0 - dist))
            if score > best_score:
                best_score = score
                best_x = x

        left = int(round((best_x / max_x) * (src_w - crop_w)))
        left = max(0, min(src_w - crop_w, left))
        return (left, 0, left + crop_w, src_h)

    else:
        # Image is taller than target -> crop vertically
        crop_h = int(round(src_w / target_ratio))
        crop_h = max(1, min(src_h, crop_h))
        win_h = max(1, min(ah, int(round(aw / target_ratio))))

        # Row energies
        row_energy = [0.0] * ah
        for y in range(ah):
            row_offset = y * aw
            row_energy[y] = sum(pixels[row_offset : row_offset + aw])

        prefix = [0.0] * (ah + 1)
        for y in range(ah):
            prefix[y + 1] = prefix[y] + row_energy[y]

        max_y = ah - win_h
        if max_y <= 0:
            top = (src_h - crop_h) // 2
            return (0, top, src_w, top + crop_h)

        # Slight upper-third preference (0.35) so portraits don't lose heads
        preferred_y = max_y * 0.35
        best_y = int(round(preferred_y))
        best_score = -1.0
        for y in range(max_y + 1):
            energy = prefix[y + win_h] - prefix[y]
            dist = abs(y - preferred_y) / max(1.0, max_y)
            score = energy * (1.0 + 0.15 * (1.0 - dist))
            if score > best_score:
                best_score = score
                best_y = y

        top = int(round((best_y / max_y) * (src_h - crop_h)))
        top = max(0, min(src_h - crop_h, top))
        return (0, top, src_w, top + crop_h)


def render_for_frame(
    raw_bytes: bytes,
    *,
    width: int,
    height: int,
    quality: int = 90,
    saturation_boost: float = 1.0,
    contrast_boost: float = 1.0,
) -> bytes:
    """Decode, EXIF-orient, smart-crop, resize, and encode a baseline JPEG for Bloomin8."""
    with Image.open(io.BytesIO(raw_bytes)) as img:
        img = ImageOps.exif_transpose(img)

        # Flatten alpha onto white if needed
        if img.mode in ("RGBA", "LA") or (img.mode == "P" and "transparency" in img.info):
            rgba = img.convert("RGBA")
            bg = Image.new("RGB", rgba.size, (255, 255, 255))
            bg.paste(rgba, mask=rgba.split()[-1])
            img = bg
        elif img.mode != "RGB":
            img = img.convert("RGB")

        box = _compute_smart_crop_box(img, width, height)
        cropped = img.crop(box)
        resized = cropped.resize((width, height), Image.Resampling.LANCZOS)

        if abs(saturation_boost - 1.0) > 1e-3:
            resized = ImageEnhance.Color(resized).enhance(saturation_boost)
        if abs(contrast_boost - 1.0) > 1e-3:
            resized = ImageEnhance.Contrast(resized).enhance(contrast_boost)

        out = io.BytesIO()
        resized.save(
            out,
            format="JPEG",
            quality=max(50, min(95, quality)),
            progressive=False,
            optimize=True,
        )
        return out.getvalue()
