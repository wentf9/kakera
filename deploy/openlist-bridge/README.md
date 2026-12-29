# Kakera OpenList Bridge

`kakera openlist-bridge` watches BitTorrent tasks in Kakera whose backing files live under an OpenList/aria2 temporary download prefix (for example `/tmp/temp/aria2`) and automatically repoints Kakera to the moved destination directory once OpenList finishes moving the files.

Because it calls `POST /kakera/api/v1/tasks/{id}/location` with `move_files: false, auto_resume: true, resume: true`, seeding resumes directly from the final storage path with **zero duplicate disk space**.

## How It Works

1. When OpenList moves a finished BitTorrent download out of `/tmp/temp/aria2/<uuid>`, Kakera's seeding health check detects the missing file, releases any unlinked file handles (preventing `.fuse_hidden` leaks), and transitions the task to `error` (`error_kind: "not_found"`) without losing completion progress.
2. `kakera openlist-bridge` polls Kakera for BT tasks in `seeding` or `error` (`not_found`) whose `dir` is under `--temp-prefix`.
3. It verifies that the task is ready to repoint (either `error` (`not_found`), or at least one selected file is already gone from the temp directory — never relocating prematurely while all files are still in temp). For multi-file torrents, matching starts as soon as `error(not_found)` or any selected file leaves temp, so avoid preallocating destination files with their final sizes before the move completes.
4. It locates the destination directory:
   - **O(1) fast path** (when `--openlist-url` and `--storage-map` are set): queries `GET <openlist-url>/api/task/offline_download_transfer/done` and maps OpenList virtual paths to local paths.
   - **Fallback bounded scan** (when `--scan-root` is set): walks up to `--max-depth` levels under each scan root.
5. **Fail-closed verification**: every selected file of the torrent must exist at the candidate directory with the exact relative path and exact byte size. If `0` directories match, the bridge silently skips the task for retry on a later poll; if `>1` distinct directories match (ambiguous), it logs a warning and skips rather than guessing.
6. On a unique match, it repoints Kakera (`move_files: false, auto_resume: true, resume: true`) so seeding resumes immediately from the final storage directory.

## Unraid / Docker Volume Mapping

Ensure the Kakera container and the `kakera openlist-bridge` container (or sidecar) see the **same container paths** for both the OpenList temp directory and the target media/storage share:

```text
Host (Unraid)                  Container Path (Kakera & Bridge)
-----------------------------  --------------------------------
/mnt/cache/openlist/temp       /tmp/temp/aria2
/mnt/user/media                /data
```

> Both Kakera (`kakera serve`) and `kakera openlist-bridge` must mount the final storage share at the exact same path (for example `/data`), because the bridge passes the local path it finds to Kakera's `/location` API.

## One-Shot & Dry-Run Usage

Preview candidate relocations without modifying Kakera:

```sh
kakera openlist-bridge \
  --api-url http://127.0.0.1:6800 \
  --token YOUR_KAKERA_SECRET \
  --temp-prefix /tmp/temp/aria2 \
  --scan-root /data \
  --once --dry-run
```

Run a single reconciliation pass with OpenList O(1) lookup plus `--scan-root` fallback:

```sh
OPENLIST_TOKEN=YOUR_OPENLIST_TOKEN kakera openlist-bridge \
  --api-url http://127.0.0.1:6800 \
  --token YOUR_KAKERA_SECRET \
  --temp-prefix /tmp/temp/aria2 \
  --openlist-url http://127.0.0.1:5244 \
  --storage-map /unraid=/data \
  --scan-root /data \
  --once
```

You can also relocate a single task manually at any time:

```sh
kakera relocate --dir /data/Movies --resume <task-id>
```

## Docker Compose Sidecar Example

```yaml
services:
  kakera:
    image: ghcr.io/example/kakera:latest
    command: ["serve", "--state-dir", "/state", "--listen-addr", "0.0.0.0", "--listen-port", "6800", "--secret", "${KAKERA_SECRET}"]
    volumes:
      - /mnt/user/appdata/kakera:/state
      - /mnt/cache/openlist/temp:/tmp/temp/aria2
      - /mnt/user/media:/data

  kakera-openlist-bridge:
    image: ghcr.io/example/kakera:latest
    depends_on:
      - kakera
    environment:
      KAKERA_API_URL: "http://kakera:6800"
      KAKERA_SECRET: "${KAKERA_SECRET}"
      OPENLIST_TOKEN: "${OPENLIST_TOKEN}"
    command:
      - openlist-bridge
      - --temp-prefix=/tmp/temp/aria2
      - --openlist-url=http://openlist:5244
      - --storage-map=/unraid=/data
      - --scan-root=/data
      - --interval=15s
      - --max-depth=6
    volumes:
      - /mnt/cache/openlist/temp:/tmp/temp/aria2:ro
      - /mnt/user/media:/data:ro
    restart: unless-stopped
```

Notice the bridge only needs **read-only (`:ro`)** mounts for both `/tmp/temp/aria2` and `/data` because it never writes or moves files itself — it only verifies file presence/sizes and calls Kakera's API.
