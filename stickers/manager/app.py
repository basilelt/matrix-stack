#!/usr/bin/env python3
import asyncio
import json
import re
import secrets
import subprocess
import tempfile
import time
import zipfile
from io import BytesIO
from pathlib import Path
from urllib.parse import quote, urlsplit

import httpx
from fastapi import FastAPI, File, Form, HTTPException, UploadFile
from fastapi.responses import FileResponse, Response
from PIL import Image, ImageSequence
from pillow_heif import register_heif_opener
from pydantic import BaseModel

import resync

register_heif_opener()

CONFIG_PATH = Path("/app/config.json")
PACKS_DIR = Path("/app/packs")
THUMBS_DIR = PACKS_DIR / "thumbs"
STATIC_DIR = Path(__file__).parent / "static"
EVENT_TYPES = resync.PACK_TYPES
MAX_SIDE = 512
MAX_BYTES = 2_000_000
MAX_SECONDS = 10
STATE_LIMIT = 60_000

cfg = json.loads(CONFIG_PATH.read_text())
HS = cfg["homeserver_url"].rstrip("/")
ROOM = cfg["stickers_room_id"]
TOKEN = cfg["stickers_import_access_token"]
AUTH = {"Authorization": f"Bearer {TOKEN}"}

app = FastAPI()
lock = asyncio.Lock()
state_cache: dict[tuple[str, str], dict] = {}
rev = 0
SID_RE = re.compile(r"[\w.+-]{1,64}")
http = httpx.AsyncClient(timeout=120, headers=AUTH)


def slugify(text: str) -> str:
    return re.sub(r"[^a-z0-9]+", "-", text.lower()).strip("-") or "sticker"


def read_index() -> list[str]:
    f = PACKS_DIR / "index.json"
    return json.loads(f.read_text()) if f.exists() else []


def write_json(path: Path, data) -> None:
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(data, ensure_ascii=False, indent=2))
    tmp.rename(path)


def read_pack(pack_id: str) -> dict:
    f = PACKS_DIR / f"{pack_id}.json"
    if not f.exists():
        raise HTTPException(404, f"pack {pack_id} not found")
    return json.loads(f.read_text())


def find_sticker(pack: dict, sid: str) -> dict:
    for s in pack["stickers"]:
        if s["id"] == sid:
            return s
    raise HTTPException(404, f"sticker {sid} not found")


state_content = resync.state_content


async def put_retry(url: str, content: dict) -> httpx.Response:
    for _ in range(5):
        r = await http.put(url, json=content)
        if r.status_code != 429:
            break
        await asyncio.sleep(min(r.json().get("retry_after_ms", 1000), 10_000) / 1000)
    return r


async def put_state(pack_id: str, content: dict) -> None:
    if len(json.dumps(content)) > STATE_LIMIT:
        raise HTTPException(413, "pack too large for one state event, split it into another pack")
    for event_type in EVENT_TYPES:
        r = await put_retry(f"{HS}/_matrix/client/v3/rooms/{quote(ROOM)}/state/{event_type}/{quote(pack_id)}",
                            content)
        if r.status_code != 200:
            raise HTTPException(502, f"synapse refused {event_type}: {r.status_code} {r.text}")


async def put_order(index: list[str]) -> None:
    content = {"order": index}
    key = (resync.ORDER_EVENT, "")
    if state_cache.get(key) == content:
        return
    r = await put_retry(f"{HS}/_matrix/client/v3/rooms/{quote(ROOM)}/state/{resync.ORDER_EVENT}/", content)
    if r.status_code != 200:
        raise HTTPException(502, f"synapse refused pack order: {r.status_code} {r.text}")
    state_cache[key] = content


async def save_index(index: list[str]) -> None:
    write_json(PACKS_DIR / "index.json", index)
    await put_order(index)


async def save_pack(pack: dict) -> None:
    await put_state(pack["id"], state_content(pack))
    write_json(PACKS_DIR / f"{pack['id']}.json", pack)
    index = read_index()
    if pack["id"] not in index:
        await save_index([*index, pack["id"]])


async def download(mxc: str) -> bytes:
    server, media_id = mxc.removeprefix("mxc://").split("/", 1)
    r = await http.get(f"{HS}/_matrix/client/v1/media/download/{server}/{media_id}", follow_redirects=True)
    r.raise_for_status()
    return r.content


def thumb_path(mxc: str) -> Path:
    THUMBS_DIR.mkdir(parents=True, exist_ok=True)
    return THUMBS_DIR / f"{mxc.rsplit('/', 1)[-1]}.webp"


async def ensure_thumb(sticker: dict) -> None:
    dest = thumb_path(sticker["url"])
    if dest.exists():
        return
    try:
        data = await download(sticker["url"])
    except httpx.HTTPError:
        return
    if sticker["info"].get("mimetype") == "image/webp":
        dest.write_bytes(data)
    else:
        write_webp_thumb(data, dest)


def write_webp_thumb(data: bytes, dest: Path) -> None:
    img = Image.open(BytesIO(data))
    frames = [f.convert("RGBA").copy() for f in ImageSequence.Iterator(img)]
    for f in frames:
        f.thumbnail((MAX_SIDE, MAX_SIDE))
    frames[0].save(dest, "WEBP", save_all=len(frames) > 1, append_images=frames[1:],
                   duration=img.info.get("duration", 100), loop=0)


def fit_static(data: bytes) -> bytes:
    img = Image.open(BytesIO(data))
    img = img.convert("RGBA")
    img.thumbnail((MAX_SIDE, MAX_SIDE), Image.LANCZOS)
    for quality in (90, 80, 70, 55, 40):
        out = BytesIO()
        img.save(out, "WEBP", quality=quality, method=6)
        if out.tell() <= MAX_BYTES:
            break
    return out.getvalue()


def _chunks(data: bytes, start: int = 12):
    i = start
    while i + 8 <= len(data):
        tag, size = data[i:i + 4], int.from_bytes(data[i + 4:i + 8], "little")
        yield tag, data[i + 8:i + 8 + size]
        i += 8 + size + (size & 1)


def _chunk(tag: bytes, payload: bytes) -> bytes:
    return tag + len(payload).to_bytes(4, "little") + payload + (b"\0" if len(payload) & 1 else b"")


def clean_webp(data: bytes) -> bytes:
    if data[:4] != b"RIFF" or data[8:12] != b"WEBP":
        return data
    chunks = list(_chunks(data))
    vp8x = next((p for t, p in chunks if t == b"VP8X"), None)
    if vp8x is None:
        return data
    frames = [p for t, p in chunks if t == b"ANMF"]
    if len(frames) == 1:
        inner = list(_chunks(frames[0], 16))
        has_alpha = any(t == b"ALPH" for t, _ in inner) or any(
            t == b"VP8L" and len(p) > 4 and (p[4] >> 4) & 1 for t, p in inner)
        flags = (vp8x[0] & 0x20) | (0x10 if has_alpha else 0)
        body = [_chunk(b"VP8X", bytes([flags]) + vp8x[1:4] + frames[0][6:12])]
        body += [_chunk(t, p) for t, p in chunks if t == b"ICCP"]
        body += [_chunk(t, p) for t, p in inner]
    else:
        flags = vp8x[0] & ~0x0C
        body = [_chunk(b"VP8X", bytes([flags]) + vp8x[1:])]
        body += [_chunk(t, p) for t, p in chunks if t not in (b"VP8X", b"EXIF", b"XMP ")]
    payload = b"WEBP" + b"".join(body)
    return b"RIFF" + len(payload).to_bytes(4, "little") + payload


def ffmpeg_anim(src: Path, start: float, duration: float) -> bytes:
    duration = min(max(duration, 0.5), MAX_SECONDS)
    attempts = [(20, 512, 80), (15, 512, 70), (15, 512, 55), (12, 512, 45), (10, 384, 45), (8, 320, 35)]
    out = src.with_suffix(".out.webp")
    best = None
    for fps, side, q in attempts:
        vf = (f"fps={fps},scale={side}:{side}:force_original_aspect_ratio=decrease:flags=lanczos,"
              "format=yuva420p")
        cmd = ["ffmpeg", "-y", "-v", "error", "-ss", str(start), "-t", str(duration), "-i", str(src),
               "-vf", vf, "-an", "-c:v", "libwebp_anim", "-quality", str(q), "-compression_level", "6",
               "-loop", "0", str(out)]
        proc = subprocess.run(cmd, capture_output=True, timeout=180)
        if proc.returncode != 0:
            raise HTTPException(422, f"ffmpeg failed: {proc.stderr.decode()[-400:]}")
        best = out.read_bytes()
        if len(best) <= MAX_BYTES:
            break
    out.unlink(missing_ok=True)
    return best


def is_animated_image(data: bytes) -> bool | None:
    try:
        img = Image.open(BytesIO(data))
    except Exception:
        return None
    return getattr(img, "n_frames", 1) > 1


def pillow_anim(data: bytes, start: float, duration: float) -> bytes:
    img = Image.open(BytesIO(data))
    start_ms, end_ms = start * 1000, (start + min(max(duration, 0.5), MAX_SECONDS)) * 1000
    frames, durations, t = [], [], 0
    for f in ImageSequence.Iterator(img):
        d = f.info.get("duration") or 100
        if t + d > start_ms and t < end_ms:
            frames.append(f.convert("RGBA").copy())
            durations.append(d)
        t += d
    if not frames:
        raise HTTPException(422, "start offset is past the end of the animation")
    out = b""
    for step, side, q in [(1, 512, 80), (1, 512, 65), (1, 512, 50), (2, 512, 50), (2, 384, 45), (3, 320, 40)]:
        sel = frames[::step]
        durs = [sum(durations[i:i + step]) for i in range(0, len(durations), step)]
        resized = []
        for f in sel:
            f = f.copy()
            f.thumbnail((side, side), Image.LANCZOS)
            resized.append(f)
        buf = BytesIO()
        resized[0].save(buf, "WEBP", save_all=True, append_images=resized[1:], duration=durs, loop=0,
                        quality=q, method=4)
        out = buf.getvalue()
        if len(out) <= MAX_BYTES:
            break
    return out


def convert(data: bytes, filename: str, start: float, duration: float) -> bytes:
    animated = is_animated_image(data)
    if animated is False:
        return fit_static(data)
    if animated:
        return pillow_anim(data, start, duration)
    with tempfile.TemporaryDirectory() as tmp:
        src = Path(tmp) / f"src{Path(filename).suffix.lower() or '.bin'}"
        src.write_bytes(data)
        return ffmpeg_anim(src, start, duration)


async def upload(data: bytes, filename: str, mimetype: str = "image/webp") -> str:
    r = await http.post(f"{HS}/_matrix/media/v3/upload", params={"filename": filename},
                        headers={"Content-Type": mimetype}, content=data)
    if r.status_code != 200:
        raise HTTPException(502, f"upload failed: {r.status_code} {r.text}")
    return r.json()["content_uri"]


def unique_id(pack: dict, base: str, taken: set[str] | None = None) -> str:
    used = {s["id"] for s in pack["stickers"]} | (taken or set())
    sid = base
    while sid in used:
        sid = f"{base}-{secrets.token_hex(2)}"
    return sid


def load_manifests() -> dict[str, dict]:
    return {p: json.loads((PACKS_DIR / f"{p}.json").read_text()) for p in read_index()
            if (PACKS_DIR / f"{p}.json").exists()}


async def fetch_state() -> list[dict]:
    r = await http.get(f"{HS}/_matrix/client/v3/rooms/{quote(ROOM)}/state")
    r.raise_for_status()
    events = r.json()
    state_cache.clear()
    state_cache.update({(e["type"], e["state_key"]): e["content"] for e in events if e["type"] in resync.STATE_TYPES})
    return events


async def refresh() -> bool:
    global rev
    _, preview = resync.build(await fetch_state(), read_index(), load_manifests())
    for pack in preview.values():
        for s in pack["stickers"]:
            try:
                await ensure_thumb(s)
            except Exception as exc:
                print(f"thumb {s['url']}: {exc}", flush=True)
    async with lock:
        events = await fetch_state()
        if not resync.live_packs(events) and read_index():
            print("resync: room has no packs, keeping manifests", flush=True)
            return False
        old_index, old_packs = read_index(), load_manifests()
        index, packs = resync.build(events, old_index, old_packs)
        changed = False
        for pid, pack in packs.items():
            if old_packs.get(pid) != pack:
                write_json(PACKS_DIR / f"{pid}.json", pack)
                changed = True
        for pid in old_index:
            if pid not in packs:
                (PACKS_DIR / f"{pid}.json").unlink(missing_ok=True)
                changed = True
        if index != old_index:
            write_json(PACKS_DIR / "index.json", index)
            changed = True
        if changed:
            rev += 1
            print(f"resync: {len(index)} packs updated from room state", flush=True)
        return changed


async def bootstrap_order() -> None:
    async with lock:
        events = await fetch_state()
        live = resync.live_packs(events)
        index = read_index()
        if resync.order_event(events) is None:
            await put_order(index)
        for pid, pack in load_manifests().items():
            if pid in live and resync.image_order(live[pid]) != [s["id"] for s in pack["stickers"]]:
                try:
                    await put_state(pid, state_content(pack))
                except HTTPException as exc:
                    print(f"bootstrap {pid}: {exc.detail}", flush=True)


async def sync_loop() -> None:
    flt = json.dumps({
        "presence": {"not_types": ["*"]}, "account_data": {"not_types": ["*"]},
        "room": {"rooms": [ROOM], "timeline": {"limit": 0}, "ephemeral": {"not_types": ["*"]},
                 "account_data": {"not_types": ["*"]}, "state": {"types": resync.STATE_TYPES}},
    })
    url = f"{HS}/_matrix/client/v3/sync"
    since = None
    last_full = 0.0
    while True:
        try:
            if since is None:
                since = (await http.get(url, params={"filter": flt, "timeout": 0})).json()["next_batch"]
                await refresh()
                await bootstrap_order()
                last_full = time.time()
                continue
            r = await http.get(url, params={"filter": flt, "since": since, "timeout": 30000})
            r.raise_for_status()
            data = r.json()
            since = data["next_batch"]
            if ROOM in data.get("rooms", {}).get("join", {}) or time.time() - last_full > 300:
                await refresh()
                last_full = time.time()
        except Exception as exc:
            print(f"resync: {exc!r}", flush=True)
            since = None
            await asyncio.sleep(5)


@app.on_event("startup")
async def start_background() -> None:
    app.state.sync = asyncio.create_task(sync_loop())
    app.state.backfill = asyncio.create_task(backfill_thumbs())


@app.get("/api/rev")
async def get_rev():
    return {"rev": rev}


async def backfill_thumbs() -> None:
    while True:
        for pack_id in read_index():
            if (PACKS_DIR / f"{pack_id}.json").exists():
                for s in read_pack(pack_id)["stickers"]:
                    try:
                        await ensure_thumb(s)
                    except Exception as exc:
                        print(f"thumb {s['url']}: {exc}", flush=True)
        await asyncio.sleep(300)


@app.get("/")
async def index_page():
    return FileResponse(STATIC_DIR / "index.html")


@app.get("/api/packs")
async def list_packs():
    packs = []
    for pack_id in read_index():
        f = PACKS_DIR / f"{pack_id}.json"
        if f.exists():
            packs.append(json.loads(f.read_text()))
    return packs


@app.get("/thumb/{media_id}")
async def thumb(media_id: str):
    f = THUMBS_DIR / f"{Path(media_id).name}.webp"
    if not f.exists():
        raise HTTPException(404)
    return FileResponse(f, media_type="image/webp", headers={"Cache-Control": "max-age=86400"})


class NewPack(BaseModel):
    title: str


@app.post("/api/packs")
async def create_pack(body: NewPack):
    async with lock:
        index = read_index()
        pack_id = slugify(body.title)
        while pack_id in index or pack_id == "index" or (PACKS_DIR / f"{pack_id}.json").exists():
            pack_id = f"{slugify(body.title)}-{secrets.token_hex(2)}"
        pack = {"title": body.title.strip() or pack_id, "id": pack_id, "stickers": []}
        await save_pack(pack)
        return pack


class PackPatch(BaseModel):
    title: str | None = None
    avatar_sticker: str | None = None


@app.patch("/api/packs/{pack_id}")
async def patch_pack(pack_id: str, body: PackPatch):
    async with lock:
        pack = read_pack(pack_id)
        if body.title is not None and body.title.strip():
            pack["title"] = body.title.strip()
        if body.avatar_sticker is not None:
            pack["avatar_url"] = find_sticker(pack, body.avatar_sticker)["url"]
        await save_pack(pack)
        return pack


@app.delete("/api/packs/{pack_id}")
async def delete_pack(pack_id: str):
    async with lock:
        pack = read_pack(pack_id)
        await put_state(pack_id, {})
        (PACKS_DIR / f"{pack_id}.json").unlink()
        await save_index([p for p in read_index() if p != pack_id])
        return {"deleted": pack_id, "stickers": len(pack["stickers"])}


@app.put("/api/order")
async def order_packs(ids: list[str]):
    async with lock:
        index = read_index()
        if sorted(ids) != sorted(index):
            raise HTTPException(409, "pack list changed, reload")
        await save_index(ids)
        return ids


@app.put("/api/packs/{pack_id}/order")
async def order_stickers(pack_id: str, ids: list[str]):
    async with lock:
        pack = read_pack(pack_id)
        by_id = {s["id"]: s for s in pack["stickers"]}
        if sorted(ids) != sorted(by_id):
            raise HTTPException(409, "sticker list changed, reload")
        pack["stickers"] = [by_id[i] for i in ids]
        await save_pack(pack)
        return pack


async def convert_upload(raw: bytes, filename: str, start: float, duration: float) -> dict:
    try:
        data = await asyncio.to_thread(convert, raw, filename, start, duration)
    except subprocess.TimeoutExpired:
        raise HTTPException(422, f"{filename}: conversion timed out")
    except HTTPException:
        raise
    except Exception as exc:
        raise HTTPException(422, f"{filename}: not a supported image or video ({exc})")
    data = clean_webp(data)
    stem = Path(filename).stem or "sticker"
    mxc = await upload(data, f"{slugify(stem)}.webp")
    thumb_path(mxc).write_bytes(data)
    img = Image.open(BytesIO(data))
    return {"stem": stem, "url": mxc,
            "info": {"mimetype": "image/webp", "size": len(data), "w": img.width, "h": img.height}}


async def append_stickers(pack: dict, converted: list[dict]) -> list[dict]:
    added = []
    for c in converted:
        sticker = {"id": unique_id(pack, slugify(c["stem"]).replace("-", "_")), "body": c["stem"],
                   "url": c["url"], "info": c["info"]}
        pack["stickers"].append(sticker)
        added.append(sticker)
    await save_pack(pack)
    return added


async def new_pack(title: str) -> dict:
    index = read_index()
    base = slugify(title)
    pack_id = base
    while pack_id in index or pack_id == "index" or (PACKS_DIR / f"{pack_id}.json").exists():
        pack_id = f"{base}-{secrets.token_hex(2)}"
    pack = {"title": title.strip() or pack_id, "id": pack_id, "stickers": []}
    await save_pack(pack)
    return pack


PACK_EXTS = {".wastickers", ".zip"}
MEDIA_EXTS = {".png", ".jpg", ".jpeg", ".webp", ".gif", ".heic", ".heif", ".avif", ".bmp", ".tif", ".tiff",
              ".mp4", ".webm", ".mov", ".mkv", ".m4v", ".avi"}
SKIP_STEMS = {"tray", "tray_image", "tray_animated", "tray_icon"}
INBOX_ID, INBOX_TITLE = "new", "New"


def read_pack_archive(raw: bytes, filename: str) -> tuple[str, list[tuple[str, bytes]]]:
    with zipfile.ZipFile(BytesIO(raw)) as zf:
        title = Path(filename).stem
        if "metadata.json" in zf.namelist():
            try:
                meta = json.loads(zf.read("metadata.json"))
                title = meta.get("name") or meta.get("title") or title
            except Exception:
                pass
        entries = []
        for name in sorted(zf.namelist()):
            path = Path(name)
            if name.endswith("/") or "__MACOSX" in path.parts or path.name.startswith("."):
                continue
            if path.suffix.lower() in MEDIA_EXTS and path.stem.lower() not in SKIP_STEMS:
                entries.append((path.name, zf.read(name)))
    return title, entries


def is_pack_file(raw: bytes, filename: str) -> bool:
    return Path(filename).suffix.lower() in PACK_EXTS or (
        Path(filename).suffix.lower() not in MEDIA_EXTS and zipfile.is_zipfile(BytesIO(raw)))


@app.post("/api/packs/{pack_id}/stickers")
async def add_stickers(pack_id: str, files: list[UploadFile] = File(...),
                       start: float = Form(0), duration: float = Form(MAX_SECONDS)):
    read_pack(pack_id)
    converted = [await convert_upload(await f.read(), f.filename or "sticker", start, duration) for f in files]
    async with lock:
        return await append_stickers(read_pack(pack_id), converted)


@app.post("/api/import")
async def import_file(file: UploadFile = File(...), target: str = Form(""),
                      start: float = Form(0), duration: float = Form(MAX_SECONDS)):
    raw = await file.read()
    filename = file.filename or "sticker"
    if is_pack_file(raw, filename):
        try:
            title, entries = read_pack_archive(raw, filename)
        except zipfile.BadZipFile:
            raise HTTPException(422, f"{filename}: not a valid sticker pack archive")
        if not entries:
            raise HTTPException(422, f"{filename}: no images or videos inside")
        converted, failed = [], []
        for name, data in entries:
            try:
                converted.append(await convert_upload(data, name, 0, MAX_SECONDS))
            except HTTPException as exc:
                failed.append(f"{name}: {exc.detail}")
        if not converted:
            raise HTTPException(422, "; ".join(failed))
        async with lock:
            pack = await new_pack(title)
            added = await append_stickers(pack, converted)
        return {"kind": "pack", "pack": pack["id"], "title": pack["title"], "added": len(added), "failed": failed}
    converted = await convert_upload(raw, filename, start, duration)
    async with lock:
        pack_id = target or INBOX_ID
        if (PACKS_DIR / f"{pack_id}.json").exists():
            pack = read_pack(pack_id)
        elif pack_id == INBOX_ID:
            pack = {"title": INBOX_TITLE, "id": INBOX_ID, "stickers": []}
        else:
            raise HTTPException(404, f"pack {pack_id} not found")
        added = await append_stickers(pack, [converted])
    return {"kind": "sticker", "pack": pack["id"], "title": pack["title"], "added": 1, "sticker": added[0]}


class StickerPatch(BaseModel):
    id: str | None = None
    body: str | None = None
    move_to: str | None = None


@app.patch("/api/packs/{pack_id}/stickers/{sid}")
async def patch_sticker(pack_id: str, sid: str, body: StickerPatch):
    async with lock:
        pack = read_pack(pack_id)
        sticker = find_sticker(pack, sid)
        if body.id and body.id != sid:
            if not SID_RE.fullmatch(body.id):
                raise HTTPException(422, "shortcode may only use letters, digits, _ . + - (max 64)")
            if any(s["id"] == body.id for s in pack["stickers"]):
                raise HTTPException(409, f"shortcode {body.id} already exists in {pack['title']}")
            sticker["id"] = body.id
        if body.body is not None and body.body.strip():
            sticker["body"] = body.body.strip()
        if body.move_to and body.move_to != pack_id:
            target = read_pack(body.move_to)
            pack["stickers"].remove(sticker)
            sticker["id"] = unique_id(target, sid)
            target["stickers"].append(sticker)
            await save_pack(target)
        await save_pack(pack)
        return sticker


@app.delete("/api/packs/{pack_id}/stickers/{sid}")
async def delete_sticker(pack_id: str, sid: str):
    async with lock:
        pack = read_pack(pack_id)
        sticker = find_sticker(pack, sid)
        pack["stickers"].remove(sticker)
        if pack.get("avatar_url") == sticker["url"]:
            pack.pop("avatar_url")
        await save_pack(pack)
        return {"deleted": sid}


GIF_HOSTS = {"static.klipy.com"}
GIF_MAX_BYTES = 8_000_000
plain = httpx.AsyncClient(timeout=30)
openid_cache: dict[str, tuple[str, float]] = {}
gif_cache: dict[str, dict] = {}


class GifSend(BaseModel):
    openid: str
    url: str
    mp4: str = ""
    gif: str = ""
    title: str = ""


def klipy_url(url: str, ext: str) -> bool:
    parts = urlsplit(url)
    return parts.scheme == "https" and parts.hostname in GIF_HOSTS and parts.path.endswith(ext)


async def fetch_capped(url: str, cap: int) -> bytes:
    async with plain.stream("GET", url, follow_redirects=False) as r:
        if r.status_code != 200:
            raise HTTPException(502, f"klipy fetch failed: {r.status_code}")
        data = b""
        async for chunk in r.aiter_bytes():
            data += chunk
            if len(data) > cap:
                raise HTTPException(413, "gif too large")
    return data


async def openid_user(token: str) -> str:
    hit = openid_cache.get(token)
    if hit and hit[1] > time.time():
        return hit[0]
    r = await plain.get(f"{HS}/_matrix/federation/v1/openid/userinfo", params={"access_token": token})
    sub = r.json().get("sub", "") if r.status_code == 200 else ""
    if not sub.endswith(f":{cfg['matrix_domain']}"):
        raise HTTPException(403, "not a local Matrix user")
    openid_cache[token] = (sub, time.time() + 3000)
    return sub


@app.post("/api/gif")
async def send_gif(body: GifSend):
    await openid_user(body.openid)
    if (not klipy_url(body.url, ".webp") or (body.mp4 and not klipy_url(body.mp4, ".mp4"))
            or (body.gif and not klipy_url(body.gif, ".gif"))):
        raise HTTPException(400, "unsupported gif url")
    if body.gif and body.gif not in gif_cache:
        data = await fetch_capped(body.gif, GIF_MAX_BYTES)
        with Image.open(BytesIO(data)) as im:
            if im.format != "GIF":
                raise HTTPException(422, "klipy file is not a gif")
            w, h = im.size
        url = await upload(data, "gif.gif", "image/gif")
        gif_cache[body.gif] = {"url": url, "info": {"mimetype": "image/gif", "size": len(data), "w": w, "h": h}}
    title = (body.title or "gif").strip()[:100]
    if body.gif:
        return {**gif_cache[body.gif], "body": title}
    if body.url not in gif_cache:
        data = await fetch_capped(body.url, MAX_BYTES)
        if not is_animated_image(data) and body.mp4:
            video = await fetch_capped(body.mp4, 20_000_000)
            data = await asyncio.to_thread(convert, video, "gif.mp4", 0, MAX_SECONDS)
        data = clean_webp(data)
        with Image.open(BytesIO(data)) as im:
            w, h = im.size
        url = await upload(data, "gif.webp")
        gif_cache[body.url] = {"url": url, "info": {"mimetype": "image/webp", "size": len(data), "w": w, "h": h}}
    return {**gif_cache[body.url], "body": title}


@app.get("/healthz")
async def healthz():
    return Response("ok")
