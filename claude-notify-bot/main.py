#!/usr/bin/env python3
"""claude-notify-bot — Matrix webhook relay for Claude Code session events."""

import asyncio
import base64
import html
import json
import logging
import os
import secrets
import time
from pathlib import Path

from aiohttp import web, ClientSession
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat
from nio import (AsyncClient, AsyncClientConfig, MegolmEvent, ReactionEvent, RoomCreateResponse,
                 RoomMessageText, RoomPreset, RoomSendResponse)

from seerr import SeerrRequests

LOG = logging.getLogger("claude-notify-bot")


def _setup_logging():
    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s %(levelname)s %(name)s — %(message)s",
    )


def _load_config() -> dict:
    path = os.environ.get("CONFIG_PATH", "/app/config.json")
    with open(path) as f:
        return json.load(f)


def _fmt_elapsed(secs: int) -> str:
    if secs < 60:
        return f"{secs}s"
    m, s = divmod(secs, 60)
    return f"{m}m{s:02d}s" if s else f"{m}m"


def _render(data: dict) -> tuple[str, str]:
    """Return (plain_body, html_body)."""
    event   = data.get("event", "stop")
    host    = data.get("host", "?")
    session = data.get("session_name", "")
    cwd     = data.get("cwd_basename", "")
    branch  = data.get("branch", "")
    elapsed = int(data.get("elapsed_seconds", 0))
    msg     = data.get("message", "")

    if event == "alert":
        title = html.escape(data.get("title") or host)
        return f"🔔 {data.get('title') or host}\n{msg}", f"🔔 <b>{title}</b><br>{html.escape(msg)}"

    if event == "agent":
        return f"🤖 {msg}", "🤖 " + html.escape(msg).replace("\n", "<br>")

    if event == "stop":
        tp = "✅ Claude done" + (f": {session}" if session else "")
        th = "✅ <b>Claude done</b>" + (f": <i>{session}</i>" if session else "")

        mp, mh = [f"💻 {host}"], [f"💻 <code>{host}</code>"]
        if cwd:
            mp.append(f"📁 {cwd}" + (f" ({branch})" if branch else ""))
            mh.append(f"📁 <code>{cwd}</code>" + (f" (<code>{branch}</code>)" if branch else ""))
        if elapsed:
            e = _fmt_elapsed(elapsed)
            mp.append(f"⏱ {e}"); mh.append(f"⏱ {e}")

        return tp + "\n" + " | ".join(mp), th + "<br>" + " | ".join(mh)

    else:  # notification / waiting
        tp = f"⏸ Claude waiting — {host}"
        th = f"⏸ <b>Claude waiting</b> — <code>{host}</code>"
        mp, mh = [], []
        if cwd:
            mp.append(f"📁 {cwd}"); mh.append(f"📁 <code>{cwd}</code>")
        if msg:
            mp.append(msg); mh.append(f"<i>{msg}</i>")
        sep_p = "\n" + " | ".join(mp) if mp else ""
        sep_h = "<br>" + " | ".join(mh) if mh else ""
        return tp + sep_p, th + sep_h


def _b64(b: bytes) -> str:
    return base64.b64encode(b).decode().rstrip("=")


def _canonical_json(obj: dict) -> bytes:
    return json.dumps(obj, ensure_ascii=False, separators=(",", ":"), sort_keys=True).encode("utf-8")


def _sign_key(key: Ed25519PrivateKey, obj: dict) -> str:
    stripped = {k: v for k, v in obj.items() if k not in ("signatures", "unsigned")}
    return _b64(key.sign(_canonical_json(stripped)))


class NotifyBot:
    def __init__(self, cfg: dict):
        self.cfg = cfg
        self.room_id: str | None = None
        store = cfg["store_path"]
        Path(store).mkdir(parents=True, exist_ok=True)
        self._room_id_file = Path(store) / "dm_room_id"
        self.agent_room_id: str | None = None
        self._agent_room_file = Path(store) / "agent_room_id"
        self._seen: set[str] = set()
        self._started_ms = 0

        nio_cfg = AsyncClientConfig(store_sync_tokens=True, encryption_enabled=True)
        self.client = AsyncClient(
            cfg["homeserver"],
            cfg["user_id"],
            device_id=cfg["device_id"],
            store_path=store,
            config=nio_cfg,
        )
        self.seerr = SeerrRequests(self.client, cfg)

    async def _login(self):
        self.client.restore_login(
            user_id=self.cfg["user_id"],
            device_id=self.cfg["device_id"],
            access_token=self.cfg["access_token"],
        )
        self.client.load_store()
        LOG.info("Logged in as %s device=%s", self.cfg["user_id"], self.client.device_id)

    async def _ensure_dm_room(self):
        # Always sync first to populate client.rooms
        await self.client.sync(timeout=15_000, full_state=True)

        if self._room_id_file.exists():
            self.room_id = self._room_id_file.read_text().strip()
            # nio keeps client.rooms in memory only; it is never restored from the
            # store. If this startup sync didn't happen to return the (quiet) DM
            # room, room_send later raises "No such room" for the whole process
            # life. A tokenless initial sync is spec-guaranteed to return every
            # joined room, so force one before sync_forever takes over the token.
            if self.room_id not in self.client.rooms:
                LOG.warning("DM room %s absent after sync — forcing full initial sync", self.room_id)
                self.client.next_batch = None
                self.client.loaded_sync_token = None
                await self.client.sync(timeout=15_000, full_state=True)
            LOG.info("Restored DM room: %s (known=%s)", self.room_id, self.room_id in self.client.rooms)
            return

        owner = self.cfg["owner_user"]

        for rid, room in self.client.rooms.items():
            members = list(room.users.keys())
            if len(members) == 2 and owner in members and room.encrypted:
                LOG.info("Found existing encrypted DM: %s", rid)
                self.room_id = rid
                self._room_id_file.write_text(rid)
                return

        LOG.info("Creating encrypted DM room with %s", owner)
        resp = await self.client.room_create(
            is_direct=True,
            invite=[owner],
            preset=RoomPreset.trusted_private_chat,
            initial_state=[{
                "type": "m.room.encryption",
                "content": {"algorithm": "m.megolm.v1.aes-sha2"},
            }],
        )
        if not isinstance(resp, RoomCreateResponse):
            raise RuntimeError(f"Room create failed: {resp}")

        self.room_id = resp.room_id
        self._room_id_file.write_text(resp.room_id)
        LOG.info("Created DM room: %s", self.room_id)

    async def _ensure_agent_room(self):
        if not self.cfg.get("agent_forward_url"):
            return
        if self._agent_room_file.exists():
            self.agent_room_id = self._agent_room_file.read_text().strip()
            if self.agent_room_id not in self.client.rooms:
                LOG.warning("Agent room %s not in joined rooms", self.agent_room_id)
            return
        resp = await self.client.room_create(
            name=self.cfg.get("agent_room_name", "Ops agent"),
            topic="Questions from the autonomous ops agent (LXC 136). Reply here to answer or to give it a task.",
            invite=[self.cfg["owner_user"]],
            preset=RoomPreset.trusted_private_chat,
            initial_state=[{
                "type": "m.room.encryption",
                "content": {"algorithm": "m.megolm.v1.aes-sha2"},
            }],
        )
        if not isinstance(resp, RoomCreateResponse):
            raise RuntimeError(f"Agent room create failed: {resp}")
        self.agent_room_id = resp.room_id
        self._agent_room_file.write_text(resp.room_id)
        LOG.info("Created agent room: %s", self.agent_room_id)

    async def _forward(self, path: str, payload: dict):
        url = self.cfg.get("agent_forward_url")
        if not url:
            return
        try:
            async with ClientSession() as http:
                async with http.post(
                    url.rstrip("/") + path, json=payload, timeout=10,
                    headers={"Authorization": f"Bearer {self.cfg['agent_forward_token']}"},
                ) as r:
                    if r.status != 200:
                        LOG.warning("Agent forward %s -> %d", path, r.status)
        except Exception as e:
            LOG.warning("Agent forward %s failed: %s", path, e)

    async def _on_message(self, room, event):
        if room.room_id != self.agent_room_id or event.sender != self.cfg["owner_user"]:
            return
        if event.event_id in self._seen or event.server_timestamp < self._started_ms:
            return
        self._seen.add(event.event_id)
        if isinstance(event, MegolmEvent):
            LOG.warning("Undecryptable message %s in agent room", event.event_id)
            await self._send_room(self.agent_room_id, {"event": "agent", "message":
                "I could not decrypt that message. Please send it again."})
            return
        await self._forward("/reply", {"event_id": event.event_id, "body": event.body,
                                        "ts": event.server_timestamp})

    async def _send_room(self, room_id: str, data: dict):
        body, html = _render(data)
        content = {
            "msgtype": "m.text",
            "body": body,
            "format": "org.matrix.custom.html",
            "formatted_body": html,
        }
        await self.client.sync(timeout=5_000)
        return await self.client.room_send(
            room_id, "m.room.message", content,
            ignore_unverified_devices=True,
        )

    async def redact(self, event_ids: list[str], reason: str) -> dict:
        done = {}
        for eid in event_ids:
            resp = await self.client.room_redact(self.room_id, eid, reason=reason or None)
            done[eid] = getattr(resp, "event_id", None) is not None
        LOG.info("Redacted %s", done)
        return done

    async def send(self, data: dict):
        if data.get("event") == "agent":
            if not self.agent_room_id:
                LOG.warning("No agent room, dropping agent message")
                return
            resp = await self._send_room(self.agent_room_id, data)
            LOG.info("Sent agent event: %s", resp)
            return

        if not self.room_id:
            LOG.warning("No DM room, dropping notification")
            return

        body, html = _render(data)
        content = {
            "msgtype": "m.text",
            "body": body,
            "format": "org.matrix.custom.html",
            "formatted_body": html,
        }

        await self.client.sync(timeout=5_000)
        resp = await self.client.room_send(
            self.room_id, "m.room.message", content,
            ignore_unverified_devices=True,
        )
        LOG.info("Sent %s event: %s", data.get("event"), resp)
        if data.get("event") == "alert" and isinstance(resp, RoomSendResponse):
            await self._forward("/alert", {"event_id": resp.event_id, "title": data.get("title") or "",
                                           "message": data.get("message") or ""})

    async def _setup_cross_signing(self):
        try:
            store_path = Path(self.cfg["store_path"])
            keys_file = store_path / "cross_signing_keys.json"

            if keys_file.exists():
                saved = json.loads(keys_file.read_text())
                msk_seed = bytes.fromhex(saved["msk"])
                ssk_seed = bytes.fromhex(saved["ssk"])
            else:
                msk_seed = secrets.token_bytes(32)
                ssk_seed = secrets.token_bytes(32)
                keys_file.write_text(json.dumps({"msk": msk_seed.hex(), "ssk": ssk_seed.hex()}))
                LOG.info("Generated new cross-signing seeds")

            msk = Ed25519PrivateKey.from_private_bytes(msk_seed)
            ssk = Ed25519PrivateKey.from_private_bytes(ssk_seed)

            raw = PublicFormat.Raw
            enc = Encoding.Raw
            msk_pub = _b64(msk.public_key().public_bytes(enc, raw))
            ssk_pub = _b64(ssk.public_key().public_bytes(enc, raw))
            msk_key_id = f"ed25519:{msk_pub}"
            ssk_key_id = f"ed25519:{ssk_pub}"
            user_id = self.cfg["user_id"]
            device_id = self.client.device_id
            hs = self.cfg["homeserver"]
            hdrs = {"Authorization": f"Bearer {self.client.access_token}"}

            async with ClientSession() as http:
                # Check what's already on the server
                async with http.post(
                    f"{hs}/_matrix/client/v3/keys/query",
                    json={"device_keys": {user_id: []}},
                    headers=hdrs,
                ) as r:
                    keys_resp = await r.json()

                server_msk_keys = keys_resp.get("master_keys", {}).get(user_id, {}).get("keys", {})
                if msk_pub not in server_msk_keys.values():
                    LOG.info("Uploading cross-signing keys")
                    msk_obj = {"keys": {msk_key_id: msk_pub}, "usage": ["master"], "user_id": user_id}
                    msk_obj["signatures"] = {user_id: {msk_key_id: _sign_key(msk, msk_obj)}}
                    ssk_obj = {"keys": {ssk_key_id: ssk_pub}, "usage": ["self_signing"], "user_id": user_id}
                    ssk_obj["signatures"] = {user_id: {msk_key_id: _sign_key(msk, ssk_obj)}}
                    payload = {"master_key": msk_obj, "self_signing_key": ssk_obj}
                    upload_url = f"{hs}/_matrix/client/v3/keys/device_signing/upload"

                    async with http.post(upload_url, json=payload, headers=hdrs) as r:
                        if r.status == 401:
                            # Dormant since password login was retired: this UIA re-auth stage
                            # only fires the first time cross-signing keys are uploaded, which
                            # already happened historically (guarded by the msk_pub check above).
                            uiaa = await r.json()
                            auth_payload = {
                                **payload,
                                "auth": {
                                    "type": "m.login.password",
                                    "identifier": {"type": "m.id.user", "user": user_id},
                                    "password": self.cfg.get("password"),
                                    "session": uiaa.get("session", ""),
                                },
                            }
                            async with http.post(upload_url, json=auth_payload, headers=hdrs) as r2:
                                if r2.status != 200:
                                    LOG.error("Cross-signing upload failed %d: %s", r2.status, await r2.text())
                                    return
                        elif r.status != 200:
                            LOG.error("Cross-signing upload failed %d: %s", r.status, await r.text())
                            return
                    LOG.info("Cross-signing keys uploaded")

                    # Re-query after upload
                    async with http.post(
                        f"{hs}/_matrix/client/v3/keys/query",
                        json={"device_keys": {user_id: []}},
                        headers=hdrs,
                    ) as r:
                        keys_resp = await r.json()

                device_key = keys_resp.get("device_keys", {}).get(user_id, {}).get(device_id)
                if not device_key:
                    LOG.warning("Own device key not found in keys/query — skipping device signing")
                    return

                if ssk_key_id in device_key.get("signatures", {}).get(user_id, {}):
                    LOG.info("Device already signed by SSK")
                    return

                LOG.info("Signing device %s with SSK", device_id)
                device_sig = _sign_key(ssk, device_key)
                signed_device = dict(device_key)
                sigs = {k: dict(v) for k, v in signed_device.get("signatures", {}).items()}
                sigs.setdefault(user_id, {})[ssk_key_id] = device_sig
                signed_device["signatures"] = sigs

                async with http.post(
                    f"{hs}/_matrix/client/v3/keys/signatures/upload",
                    json={user_id: {device_id: signed_device}},
                    headers=hdrs,
                ) as r:
                    if r.status != 200:
                        LOG.error("signatures/upload failed %d: %s", r.status, await r.text())
                        return
                LOG.info("Device %s signed by SSK — cross-signing complete", device_id)

        except Exception:
            LOG.exception("Cross-signing setup failed — continuing without it")

    async def run(self):
        await self._login()
        await self._ensure_dm_room()
        await self._setup_cross_signing()
        await self._ensure_agent_room()
        if self.seerr.enabled:
            await self.seerr.start()
            self.client.add_event_callback(self.seerr.on_reaction, ReactionEvent)
        self._started_ms = int(time.time() * 1000)
        self.client.add_event_callback(self._on_message, (RoomMessageText, MegolmEvent))
        asyncio.create_task(self.client.sync_forever(timeout=30_000, full_state=False))
        LOG.info("Bot ready — DM room %s", self.room_id)
        if self.seerr.enabled:
            await self.seerr.reconcile()


def _make_app(bot: NotifyBot, token: str) -> web.Application:
    app = web.Application()

    async def handle_notify(req: web.Request) -> web.Response:
        if req.headers.get("Authorization") != f"Bearer {token}":
            return web.json_response({"error": "unauthorized"}, status=401)
        try:
            data = await req.json()
        except Exception:
            return web.json_response({"error": "bad json"}, status=400)
        asyncio.create_task(bot.send(data))
        return web.json_response({"ok": True})

    async def handle_redact(req: web.Request) -> web.Response:
        if req.headers.get("Authorization") != f"Bearer {token}":
            return web.json_response({"error": "unauthorized"}, status=401)
        try:
            data = await req.json()
            ids = [str(i) for i in data["event_ids"]][:200]
        except Exception:
            return web.json_response({"error": "bad json"}, status=400)
        return web.json_response({"redacted": await bot.redact(ids, data.get("reason", ""))})

    async def handle_seerr(req: web.Request) -> web.Response:
        if not bot.seerr.enabled:
            return web.json_response({"error": "seerr not configured"}, status=503)
        if req.headers.get("Authorization") != f"Bearer {bot.seerr.webhook_token}":
            return web.json_response({"error": "unauthorized"}, status=401)
        try:
            data = await req.json()
        except Exception:
            return web.json_response({"error": "bad json"}, status=400)
        asyncio.create_task(bot.seerr.handle(data))
        return web.json_response({"ok": True})

    app.router.add_post("/seerr", handle_seerr)
    app.router.add_post("/notify", handle_notify)
    app.router.add_post("/redact", handle_redact)
    return app


async def main():
    _setup_logging()
    cfg = _load_config()
    bot = NotifyBot(cfg)
    await bot.run()

    app = _make_app(bot, cfg["webhook_token"])
    runner = web.AppRunner(app)
    await runner.setup()
    port = cfg.get("listen_port", 8095)
    await web.TCPSite(runner, "0.0.0.0", port).start()
    LOG.info("Webhook listening on :%d", port)

    await asyncio.Event().wait()


if __name__ == "__main__":
    asyncio.run(main())
