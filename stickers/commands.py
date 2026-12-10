import re
import shlex
import unicodedata
from urllib.parse import quote

import httpx

PREFIX = "!stickers"
SHORTCODE_RE = re.compile(r"[\w.+-]{1,64}")

HELP = """Sticker commands (power level 50+ only). <pack> = pack id or title, accents/case ignored; quote titles with spaces.
!stickers list                          packs in order, with counts
!stickers list <pack>                   shortcodes of a pack
!stickers rename <pack> <old> <new>     rename a sticker shortcode (body too)
!stickers move <pack> <shortcode> <target_pack>
!stickers delete <pack> <shortcode>
!stickers order <pack> <sc1> <sc2> ...  put these first, in this order
!stickers pack new <title>
!stickers pack rename <pack> <title>
!stickers pack delete <pack>
!stickers pack order <pack1> <pack2> ...  put these first, in this order
!stickers pack icon <pack> <shortcode>
Reply to a sticker or image with: !stickers rename <new> | move <pack> | delete | icon
Post any image, GIF, video or .wastickers/.zip to import it."""


class CmdError(Exception):
    pass


def norm(text: str) -> str:
    text = unicodedata.normalize("NFKD", text)
    return "".join(c for c in text if not unicodedata.combining(c)).casefold().strip()


def is_command(body: str) -> bool:
    first = body.strip().split(None, 1)[:1]
    return bool(first) and first[0].casefold() == PREFIX


def strip_reply_fallback(body: str) -> str:
    lines = body.split("\n")
    i = 0
    while i < len(lines) and lines[i].startswith(">"):
        i += 1
    if i and i < len(lines) and not lines[i].strip():
        i += 1
    return "\n".join(lines[i:] if i else lines).strip()


def user_power(power_levels: dict, user_id: str) -> int:
    users = power_levels.get("users") or {}
    return int(users.get(user_id, power_levels.get("users_default", 0)))


def tokenize(body: str) -> list[str]:
    rest = body.strip()[len(PREFIX):]
    rest = rest.translate({0x201C: '"', 0x201D: '"', 0x2018: "'", 0x2019: "'"})
    try:
        return shlex.split(rest)
    except ValueError:
        return rest.split()


def resolve_pack(packs: list[dict], query: str) -> dict:
    q = norm(query)
    for key in ("id", "title"):
        hits = [p for p in packs if norm(p[key]) == q]
        if len(hits) == 1:
            return hits[0]
        if len(hits) > 1:
            raise CmdError(f"'{query}' matches several packs ({', '.join(p['id'] for p in hits)}), use the pack id")
    raise CmdError(f"no pack '{query}' (try !stickers list)")


def resolve_sticker(pack: dict, query: str) -> dict:
    for s in pack["stickers"]:
        if s["id"] == query:
            return s
    hits = [s for s in pack["stickers"] if norm(s["id"]) == norm(query)]
    if len(hits) == 1:
        return hits[0]
    raise CmdError(f"no sticker '{query}' in {pack['title']} (try !stickers list {pack['id']})")


def find_by_url(packs: list[dict], mxc: str) -> list[tuple[dict, dict]]:
    return [(p, s) for p in packs for s in p["stickers"] if s["url"] == mxc]


def front_order(listed: list[str], current: list[str]) -> list[str]:
    out = []
    for x in [*listed, *current]:
        if x in current and x not in out:
            out.append(x)
    return out


def check_shortcode(sc: str) -> str:
    if not SHORTCODE_RE.fullmatch(sc):
        raise CmdError(f"bad shortcode '{sc}': letters, digits, _ . + - only, max 64")
    return sc


def format_list(packs: list[dict]) -> str:
    if not packs:
        return "No packs."
    return "\n".join(f"{i}. {p['title']} ({p['id']}): {len(p['stickers'])}" for i, p in enumerate(packs, 1))


class ManagerApi:
    def __init__(self, base: str):
        self.base = base.rstrip("/")
        self.http = httpx.AsyncClient(timeout=60)

    async def packs(self) -> list[dict]:
        return await self.call("GET", "/api/packs")

    async def call(self, method: str, path: str, body=None):
        r = await self.http.request(method, self.base + path, json=body)
        if r.status_code >= 400:
            try:
                detail = r.json().get("detail", r.text)
            except Exception:
                detail = r.text
            raise CmdError(f"manager refused: {detail}")
        return r.json()


def pq(x: str) -> str:
    return quote(x, safe="")


async def execute(api, body: str, reply_mxc: str | None = None) -> str:
    try:
        return await _execute(api, tokenize(body), reply_mxc)
    except CmdError as exc:
        return f"Error: {exc}"


def need(args: list[str], n: int, usage: str) -> None:
    if len(args) != n:
        raise CmdError(f"usage: {usage}")


async def _execute(api, tokens: list[str], reply_mxc: str | None) -> str:
    if not tokens or tokens[0].casefold() == "help":
        return HELP
    verb, args = tokens[0].casefold(), tokens[1:]
    if verb == "pack":
        return await _pack(api, args)
    packs = await api.packs()

    if verb == "list":
        if not args:
            return format_list(packs)
        pack = resolve_pack(packs, " ".join(args))
        return f"{pack['title']} ({pack['id']}), {len(pack['stickers'])}: " + (", ".join(s["id"] for s in pack["stickers"]) or "empty")

    if verb == "order":
        if not args:
            raise CmdError("usage: order <pack> <shortcode> ...")
        pack = resolve_pack(packs, args[0])
        listed = [resolve_sticker(pack, a)["id"] for a in args[1:]]
        ids = front_order(listed, [s["id"] for s in pack["stickers"]])
        await api.call("PUT", f"/api/packs/{pq(pack['id'])}/order", ids)
        return f"{pack['title']}: {', '.join(ids)}"

    if verb in ("rename", "move", "delete", "icon"):
        reply_form = reply_mxc is not None and len(args) == {"rename": 1, "move": 1, "delete": 0, "icon": 0}[verb]
        if reply_form:
            hits = find_by_url(packs, reply_mxc)
            if not hits:
                raise CmdError("that message's sticker is not in any pack")
            if len(hits) > 1:
                raise CmdError("that sticker is in several packs: " + ", ".join(p["id"] for p, _ in hits)
                               + "; use the full form")
            pack, sticker = hits[0]
            extra = args
        else:
            shape = {"rename": (3, "rename <pack> <shortcode> <new_shortcode>"),
                     "move": (3, "move <pack> <shortcode> <target_pack>"),
                     "delete": (2, "delete <pack> <shortcode>"),
                     "icon": (2, "icon <pack> <shortcode>")}[verb]
            need(args, *shape)
            pack = resolve_pack(packs, args[0])
            sticker = resolve_sticker(pack, args[1])
            extra = args[2:]
        sid = pq(sticker["id"])
        base = f"/api/packs/{pq(pack['id'])}/stickers/{sid}"
        if verb == "rename":
            new = check_shortcode(extra[0])
            await api.call("PATCH", base, {"id": new, "body": new})
            return f"Renamed {sticker['id']} to {new} in {pack['title']}"
        if verb == "move":
            target = resolve_pack(packs, extra[0])
            if target["id"] == pack["id"]:
                raise CmdError(f"already in {pack['title']}")
            moved = await api.call("PATCH", base, {"move_to": target["id"]})
            return f"Moved {sticker['id']} from {pack['title']} to {target['title']} as {moved['id']}"
        if verb == "icon":
            await api.call("PATCH", f"/api/packs/{pq(pack['id'])}", {"avatar_sticker": sticker["id"]})
            return f"{pack['title']} icon is now {sticker['id']}"
        await api.call("DELETE", base)
        return f"Deleted {sticker['id']} from {pack['title']}"

    raise CmdError(f"unknown command '{verb}', try !stickers help")


async def _pack(api, args: list[str]) -> str:
    if not args:
        raise CmdError("usage: pack new|rename|delete|order|icon ...")
    sub, args = args[0].casefold(), args[1:]
    if sub == "new":
        title = " ".join(args).strip()
        if not title:
            raise CmdError("usage: pack new <title>")
        pack = await api.call("POST", "/api/packs", {"title": title})
        return f"Created pack {pack['title']} ({pack['id']})"
    packs = await api.packs()
    if sub == "order":
        if not args:
            raise CmdError("usage: pack order <pack1> <pack2> ...")
        listed = [resolve_pack(packs, a)["id"] for a in args]
        ids = front_order(listed, [p["id"] for p in packs])
        await api.call("PUT", "/api/order", ids)
        return format_list([next(p for p in packs if p["id"] == i) for i in ids])
    if sub == "rename":
        if len(args) < 2:
            raise CmdError("usage: pack rename <pack> <title>")
        pack = resolve_pack(packs, args[0])
        title = " ".join(args[1:]).strip()
        await api.call("PATCH", f"/api/packs/{pq(pack['id'])}", {"title": title})
        return f"Renamed pack {pack['title']} to {title}"
    if sub == "delete":
        need(args, 1, "pack delete <pack>")
        pack = resolve_pack(packs, args[0])
        await api.call("DELETE", f"/api/packs/{pq(pack['id'])}")
        return f"Deleted pack {pack['title']} ({len(pack['stickers'])} stickers; media kept)"
    if sub == "icon":
        need(args, 2, "pack icon <pack> <shortcode>")
        pack = resolve_pack(packs, args[0])
        sticker = resolve_sticker(pack, args[1])
        await api.call("PATCH", f"/api/packs/{pq(pack['id'])}", {"avatar_sticker": sticker["id"]})
        return f"{pack['title']} icon is now {sticker['id']}"
    raise CmdError(f"unknown pack command '{sub}', try !stickers help")
