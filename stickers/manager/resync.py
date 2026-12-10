import re

SAFE_ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,127}")
RESERVED_IDS = {"index", "thumbs"}
PACK_TYPES = ("m.room.image_pack", "im.ponies.room_emotes")
ORDER_EVENT = "io.github.basilelt.hairychat.pack_order"
ORDER_KEY = "io.github.basilelt.hairychat.order"
STATE_TYPES = [*PACK_TYPES, ORDER_EVENT]


def live_packs(events: list[dict]) -> dict[str, dict]:
    by_type: dict[str, dict[str, dict]] = {t: {} for t in PACK_TYPES}
    for e in events:
        if e.get("type") in by_type and isinstance(e.get("content"), dict):
            by_type[e["type"]][e["state_key"]] = e["content"]
    stable, legacy = by_type.values()
    packs = {}
    for key in {*stable, *legacy}:
        if not SAFE_ID.fullmatch(key) or key in RESERVED_IDS:
            continue
        content = stable[key] if key in stable else legacy[key]
        if content.get("pack") is not None or content.get("images") is not None:
            packs[key] = content
    return packs


def order_event(events: list[dict]) -> list[str] | None:
    for e in events:
        if e.get("type") == ORDER_EVENT and e.get("state_key") == "":
            order = e.get("content", {}).get("order")
            if isinstance(order, list):
                return [x for x in order if isinstance(x, str)]
    return None


def merge_order(listed: list[str] | None, current: list[str], available) -> list[str]:
    available = list(available)
    out = []
    for key in [*(listed or []), *current, *available]:
        if key in available and key not in out:
            out.append(key)
    return out


def image_order(content: dict) -> list[str] | None:
    pack_meta = content.get("pack") or {}
    order = pack_meta.get(ORDER_KEY, content.get(ORDER_KEY))
    return [x for x in order if isinstance(x, str)] if isinstance(order, list) else None


def to_manifest(pack_id: str, content: dict, current: dict | None) -> dict:
    meta = content.get("pack") or {}
    images = {k: v for k, v in (content.get("images") or {}).items()
              if isinstance(v, dict) and isinstance(v.get("url"), str)}
    current_ids = [s["id"] for s in (current or {}).get("stickers", [])]
    ids = merge_order(image_order(content), current_ids, images)
    stickers = []
    for sid in ids:
        v = images[sid]
        s = {"id": sid, "body": v.get("body") or sid, "url": v["url"], "info": v.get("info") or {}}
        if v.get("usage") and v["usage"] != ["sticker"]:
            s["usage"] = v["usage"]
        stickers.append(s)
    pack = {"title": meta.get("display_name") or pack_id, "id": pack_id, "stickers": stickers}
    if meta.get("avatar_url"):
        pack["avatar_url"] = meta["avatar_url"]
    if meta.get("usage") and meta["usage"] != ["sticker"]:
        pack["usage"] = meta["usage"]
    return pack


def build(events: list[dict], old_index: list[str], old_packs: dict[str, dict]) -> tuple[list[str], dict[str, dict]]:
    live = live_packs(events)
    index = merge_order(order_event(events), old_index, sorted(live))
    packs = {pid: to_manifest(pid, live[pid], old_packs.get(pid)) for pid in index}
    return index, packs


def state_content(pack: dict) -> dict:
    meta = {"display_name": pack["title"], "usage": pack.get("usage") or ["sticker"],
            ORDER_KEY: [s["id"] for s in pack["stickers"]]}
    if pack.get("avatar_url"):
        meta["avatar_url"] = pack["avatar_url"]
    images = {}
    for s in pack["stickers"]:
        images[s["id"]] = {"url": s["url"], "body": s["body"], "usage": s.get("usage") or ["sticker"],
                           "info": s["info"]}
    return {"pack": meta, "images": images}
