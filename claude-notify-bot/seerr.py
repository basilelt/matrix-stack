"""Seerr media requests: poster card in a dedicated room, owner reaction accepts or refuses."""

import asyncio
import html
import io
import json
import logging
from pathlib import Path

from aiohttp import ClientSession, ClientTimeout
from nio import RoomCreateResponse, RoomPreset, RoomSendResponse, UploadResponse
from nio.api import RelationshipType

LOG = logging.getLogger("claude-notify-bot.seerr")

APPROVE = "✅"
DECLINE = "❌"
ACTIONS = {APPROVE: "approve", "👍": "approve", DECLINE: "decline", "👎": "decline"}
POSTER_PREFIX = "https://image.tmdb.org/t/p/"
POSTER_MAX_BYTES = 5_000_000
PENDING = 1
OUTCOMES = {
    "MEDIA_APPROVED": "✅ Accepted",
    "MEDIA_DECLINED": "❌ Refused",
    "MEDIA_FAILED": "⚠️ Accepted, but Sonarr/Radarr rejected it",
}


def action_for(key: str) -> str | None:
    return ACTIONS.get(key.replace("\ufe0f", ""))


def render_card(data: dict, public_url: str) -> tuple[str, str]:
    media = data.get("media") or {}
    request = data.get("request") or {}
    is_tv = media.get("media_type") == "tv"
    kind = "📺 Series" if is_tv else "🎬 Movie"
    title = data.get("subject") or "?"
    who = request.get("requestedBy_username") or "?"
    overview = data.get("message") or ""
    link = f"{public_url.rstrip('/')}/{'tv' if is_tv else 'movie'}/{media.get('tmdbId', '')}"
    details = [f"{e['name']}: {e['value']}" for e in data.get("extra") or [] if e.get("value")]

    plain = [f"{kind}: {title}", f"👤 {who}", *details]
    rich = [f'{kind}: <b><a href="{html.escape(link)}">{html.escape(title)}</a></b>',
            f"👤 {html.escape(who)}", *map(html.escape, details)]
    if overview:
        plain.append(overview)
        rich.append(f"<i>{html.escape(overview)}</i>")
    hint = f"{APPROVE} accept   {DECLINE} refuse"
    return "\n".join([*plain, hint]), "<br>".join([*rich, hint])


class SeerrRequests:
    def __init__(self, client, cfg: dict):
        self.client = client
        self.owner = cfg["owner_user"]
        self.url = cfg.get("seerr_url", "").rstrip("/")
        self.public_url = cfg.get("seerr_public_url", "")
        self.api_key = cfg.get("seerr_api_key", "")
        self.webhook_token = cfg.get("seerr_webhook_token", "")
        store = Path(cfg["store_path"])
        self._room_file = store / "seerr_room_id"
        self._cards_file = store / "seerr_cards.json"
        self.room_id: str | None = None
        self.cards: dict[str, str] = {}
        self._lock = asyncio.Lock()

    @property
    def enabled(self) -> bool:
        # render-configs.sh leaves an unset variable as a literal ${NAME}
        values = (self.url, self.public_url, self.api_key, self.webhook_token)
        return all(v and not v.startswith("${") for v in values)

    async def start(self):
        if self._cards_file.exists():
            self.cards = json.loads(self._cards_file.read_text())
        if self._room_file.exists():
            self.room_id = self._room_file.read_text().strip()
            return
        resp = await self.client.room_create(
            name="Seerr requests",
            topic=f"New movie and series requests. React {APPROVE} to accept, {DECLINE} to refuse.",
            invite=[self.owner],
            preset=RoomPreset.private_chat,
            initial_state=[{
                "type": "m.room.encryption",
                "content": {"algorithm": "m.megolm.v1.aes-sha2"},
            }],
        )
        if not isinstance(resp, RoomCreateResponse):
            raise RuntimeError(f"Seerr room create failed: {resp}")
        self.room_id = resp.room_id
        self._room_file.write_text(resp.room_id)
        LOG.info("Created Seerr room: %s", self.room_id)

    def _save_cards(self):
        tmp = self._cards_file.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.cards))
        tmp.replace(self._cards_file)

    async def _send(self, msg_type: str, content: dict) -> str:
        resp = await self.client.room_send(self.room_id, msg_type, content,
                                           ignore_unverified_devices=True)
        if not isinstance(resp, RoomSendResponse):
            raise RuntimeError(f"Seerr room send failed: {resp}")
        return resp.event_id

    async def _reply(self, event_id: str | None, text: str):
        content = {"msgtype": "m.text", "body": text}
        if event_id:
            content["m.relates_to"] = {"m.in_reply_to": {"event_id": event_id}}
        await self._send("m.room.message", content)

    async def _poster(self, url: str) -> dict | None:
        if not url.startswith(POSTER_PREFIX) or url.endswith(("null", "undefined")):
            return None
        try:
            async with ClientSession(timeout=ClientTimeout(total=20)) as http:
                async with http.get(url, allow_redirects=False) as r:
                    if r.status != 200 or not r.content_type.startswith("image/"):
                        LOG.warning("Poster %s -> %d", url, r.status)
                        return None
                    mimetype = r.content_type
                    raw = bytearray()
                    async for chunk in r.content.iter_chunked(65536):
                        raw += chunk
                        if len(raw) > POSTER_MAX_BYTES:
                            LOG.warning("Poster %s too large", url)
                            return None
            resp, keys = await self.client.upload(
                io.BytesIO(bytes(raw)), content_type=mimetype, filename="poster.jpg",
                encrypt=True, filesize=len(raw))
            if not isinstance(resp, UploadResponse):
                LOG.warning("Poster upload failed: %s", resp)
                return None
        except Exception as e:
            LOG.warning("Poster %s failed: %r", url, e)
            return None
        return {
            "msgtype": "m.image",
            "filename": "poster.jpg",
            "file": {**keys, "url": resp.content_uri},
            "info": {"mimetype": mimetype, "size": len(raw), "w": 600, "h": 900},
        }

    async def handle(self, data: dict):
        try:
            await self._handle(data)
        except Exception:
            LOG.exception("Seerr event %s failed", data.get("notification_type"))

    async def _handle(self, data: dict):
        kind = data.get("notification_type")
        request_id = str((data.get("request") or {}).get("request_id") or "")
        await self.client.sync(timeout=5_000)

        if kind == "TEST_NOTIFICATION":
            await self._reply(None, "🔔 Seerr test notification")
        elif kind == "MEDIA_PENDING" and request_id.isdigit():
            await self._post_card(request_id, data)
        elif kind in OUTCOMES:
            card = next((e for e, r in self.cards.items() if r == request_id), None)
            await self._reply(card, f"{OUTCOMES[kind]}: {data.get('subject')}")
            if card and kind != "MEDIA_FAILED":
                self.cards.pop(card, None)
                self._save_cards()

    async def _post_card(self, request_id: str, data: dict):
        body, formatted = render_card(data, self.public_url)
        content = await self._poster(data.get("image") or "") or {"msgtype": "m.text"}
        content |= {"body": body, "format": "org.matrix.custom.html", "formatted_body": formatted}
        event_id = await self._send("m.room.message", content)
        self.cards[event_id] = request_id
        self._save_cards()
        for key in (APPROVE, DECLINE):
            await self._send("m.reaction", {"m.relates_to": {
                "rel_type": "m.annotation", "event_id": event_id, "key": key}})
        LOG.info("Posted request %s as %s", request_id, event_id)

    async def on_reaction(self, room, event):
        if room.room_id != self.room_id or event.sender != self.owner:
            return
        await self._react(event.reacts_to, event.key)

    async def _react(self, event_id: str, key: str):
        action = action_for(key)
        if not action:
            return
        async with self._lock:
            request_id = self.cards.get(event_id)
            if not request_id:
                return
            try:
                await self._decide(event_id, request_id, action)
            except Exception as e:
                LOG.exception("Request %s: %s failed", request_id, action)
                await self._reply(event_id, f"⚠️ Could not {action} this request ({type(e).__name__}). "
                                            "Remove your reaction and react again to retry.")

    async def _decide(self, event_id: str, request_id: str, action: str):
        base = f"{self.url}/api/v1/request/{request_id}"
        async with ClientSession(headers={"X-Api-Key": self.api_key},
                                 timeout=ClientTimeout(total=30)) as http:
            async with http.get(base) as r:
                status = None if r.status == 404 else (await self._json(r))["status"]
            if status != PENDING:
                self.cards.pop(event_id, None)
                self._save_cards()
                await self._reply(event_id, "ℹ️ This request was already handled or deleted in Seerr.")
                return
            async with http.post(f"{base}/{action}") as r:
                await self._json(r)
        LOG.info("Request %s: %s", request_id, action)

    @staticmethod
    async def _json(r) -> dict:
        r.raise_for_status()
        return await r.json()

    async def reconcile(self):
        """Apply reactions the owner left while the bot was down."""
        for event_id in list(self.cards):
            try:
                key = None
                async for ev in self.client.room_get_event_relations(
                        self.room_id, event_id, RelationshipType.annotation, "m.reaction"):
                    # newest first
                    if ev.sender == self.owner and action_for(getattr(ev, "key", "")):
                        key = ev.key
                        break
                if key:
                    await self._react(event_id, key)
            except Exception:
                LOG.exception("Reconcile of %s failed", event_id)
