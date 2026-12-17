# Bloominology

Automatically rotate photos from a **Synology Photos** album (and/or a local drop-in folder) onto your **Bloomin8 E-Ink Frame** every night — running 100% locally in **Synology Container Manager (Docker)** with zero cloud dependency and no Bluetooth wake needed.

## How It Works

Bloomin8 frames natively support **Schedule Pull** (`PUT /upstream/pull_settings`). Instead of trying to wake a sleeping battery-powered frame over Bluetooth:

1. You configure the frame **once** to point at this container on your Synology NAS (`http://<NAS_IP>:8765`).
2. The frame sleeps all day to maximize battery life.
3. Each night at your chosen time (default `03:00` local time), the frame wakes itself up, calls `GET /eink_pull`, receives a smart-cropped JPEG sized for its e-ink panel plus the next night's wake timestamp (`next_cron_time`), updates the display, reports status to `/eink_signal`, and goes back to sleep.

### Adding Photos (Both Workflows Supported)
- **Your wife (or you) in Synology Photos**: Tap **"Add to Album"** on any backed-up mobile photo in the Synology Photos app and pick your `Bloomin8` album. No files are duplicated. (iPhone HEIC photos are supported automatically via Synology Photos's pre-transcoded `xl` JPEG preview!)
- **Direct file upload**: Drop image files (`JPG`, `PNG`, `GIF`) into the NAS `/photos` folder **or** upload them directly from the built-in web UI at `http://<NAS_IP>:8765/`.
- **Smart rotation**: Newly added photos are automatically prioritized on the next rotation, and previously shown photos won't repeat until the album cycles through.
- **Zero dependencies (`FROM scratch`)**: Written in pure Go using only the standard library — ~10 MB static container image with no OS packages or third-party dependencies to patch.

---

## Setup Guide (Synology NAS + Container Manager)

### 1. Create the Album & Read-Only Synology User
1. Open **Synology Photos** (mobile or web) and create an album named **`Bloomin8`** (in Personal Space or Shared Space).
2. In **DSM Control Panel → User & Group**, create a dedicated user (e.g. `bloomin8`) with a strong password and **Synology Photos** application permission. *(No admin privileges needed.)*
3. In **Synology Photos**, open the `Bloomin8` album → **Share** → add the `bloomin8` user with **Viewer** (read-only) access.
   - *(Tip: If you and your wife both want to add photos to the same album from your phones, also share the album with each other as **Provider**!)*

### 2. Deploy in Synology Container Manager
Pre-built multi-arch (`linux/amd64` + `linux/arm64`) OCI images are automatically published to GitHub Container Registry at:

```text
ghcr.io/esteth/bloominology:latest
```

1. Create a folder on your NAS (e.g. `/volume1/docker/bloominology`).
2. Place [`docker-compose.yml`](docker-compose.yml) and a `.env` file (copied from [`.env.example`](.env.example)) in that folder, and edit the key values in `.env`:
   - `TZ`: your timezone (e.g. `America/Los_Angeles`, `America/New_York`, `Europe/London`)
   - `PUBLIC_BASE_URL`: `http://<YOUR_NAS_LAN_IP>:8765`
   - `ACCESS_TOKEN`: any random secret string
   - `SCHEDULE_TIMES`: e.g. `03:00` (3:00 AM nightly)
   - `BLOOMIN8_IP`: your Bloomin8 frame's LAN IP (reserve a static DHCP lease in your router!)
   - `FRAME_WIDTH` / `FRAME_HEIGHT`: match your Bloomin8 size & orientation (e.g. `1200` × `1600` for 13.3" portrait, `1600` × `1200` for 13.3" landscape)
   - `SYNOLOGY_URL`, `SYNOLOGY_USERNAME`, `SYNOLOGY_PASSWORD`, `SYNOLOGY_ALBUM_NAME`
3. In **Synology Container Manager → Project → Create**:
   - Point to `/volume1/docker/bloominology` (uses `docker-compose.yml`).
   - Start the project — Synology will pull `ghcr.io/esteth/bloominology:latest` automatically (no local build needed).

### 3. Verify & Bind Your Bloomin8 Frame (One-Time)
1. Open `http://<YOUR_NAS_LAN_IP>:8765/` in your browser.
2. Click **Sync Album Now** to confirm your Synology Photos album is found and photos are listed.
3. Click **Preview Next Photo** to see how smart-cropping looks at your frame's exact resolution.
4. **Press the physical button on your Bloomin8 frame once** to wake it up.
5. In the **One-Time Frame Setup** card on the dashboard:
   - Click **Test Pull in 60s** to verify the frame wakes up and displays a photo in 1 minute, **or**
   - Click **Configure (Nightly)** to immediately set it on your nightly schedule.
   - *(Once the frame completes its first pull, Bloominology automatically returns tomorrow's nightly `next_cron_time`!)*

---

## API Endpoints

| Endpoint | Method | Purpose |
| --- | --- | --- |
| `/` | `GET` | Built-in LAN dashboard (status, preview, upload, one-click frame setup) |
| `/eink_pull` | `GET` | Bloomin8 Schedule Pull endpoint (`X-Access-Token`) |
| `/eink_signal` | `GET` | Bloomin8 pull confirmation webhook (`X-Access-Token`) |
| `/images/{filename}` | `GET` | Serves the rendered baseline JPEG to the frame |
| `/api/status` | `GET` | JSON status, photo counts, and frame battery/pull telemetry |
| `/api/sync` | `POST` | Trigger an immediate Synology Photos album sync |
| `/api/rotate` | `POST` | Pick and render the next photo immediately (for previewing) |
| `/api/upload` | `POST` | Upload an image file into the `/photos` drop-in folder |
| `/api/setup-frame` | `POST` | Send `PUT /upstream/pull_settings` to an awake Bloomin8 frame |

---

## Local Development & Tests

```bash
go vet ./...
go test -v ./...
go run ./cmd/bloominology
```
