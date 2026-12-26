import asyncio
import json
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest
from aiohttp import web
from aiohttp.test_utils import TestServer
from nio import RoomCreateResponse, RoomSendResponse, UploadResponse

sys.path.insert(0, str(Path(__file__).parent.parent))
import seerr
from main import _make_app

OWNER = "@owner:x"
ROOM = "!r:x"


class FakeClient:
    def __init__(self):
        self.sent, self.uploads, self.relations = [], [], []

    async def sync(self, timeout=0):
        pass

    async def room_create(self, **kw):
        self.created = kw
        return RoomCreateResponse(ROOM)

    async def room_send(self, room_id, msg_type, content, ignore_unverified_devices=False):
        self.sent.append((msg_type, content))
        return RoomSendResponse(f"$e{len(self.sent)}", room_id)

    async def upload(self, provider, content_type, filename, encrypt, filesize):
        self.uploads.append((content_type, encrypt, filesize))
        return UploadResponse("mxc://x/poster"), {"key": {"k": "k"}, "iv": "i", "hashes": {}, "v": "v2"}

    async def room_get_event_relations(self, *a):
        for r in self.relations:
            yield r

    def texts(self):
        return [c["body"] for t, c in self.sent if t == "m.room.message"]


def pending(kind="tv", image=""):
    return {
        "notification_type": "MEDIA_PENDING", "subject": "A <b> Show (2020)", "message": "Plot", "image": image,
        "media": {"media_type": kind, "tmdbId": "42"},
        "request": {"request_id": "7", "requestedBy_username": "bob"},
        "extra": [{"name": "Requested Seasons", "value": "1, 2"}],
    }


def reaction(event_id, key="✅", sender=OWNER):
    return SimpleNamespace(sender=sender, reacts_to=event_id, key=key)


def run(tmp_path, scenario, status=1, fail=False):
    async def go():
        calls = []

        async def get(req):
            assert req.headers["X-Api-Key"] == "k"
            return web.json_response({"status": status})

        async def post(req):
            calls.append((req.match_info["id"], req.match_info["action"]))
            return web.json_response({}, status=500 if fail else 200)

        async def poster(req):
            return web.Response(body=b"jpeg", content_type="image/jpeg")

        app = web.Application()
        app.router.add_get("/api/v1/request/{id}", get)
        app.router.add_post("/api/v1/request/{id}/{action}", post)
        app.router.add_get("/p.jpg", poster)
        async with TestServer(app) as srv:
            url = str(srv.make_url("/"))
            client = FakeClient()
            s = seerr.SeerrRequests(client, {
                "owner_user": OWNER, "store_path": str(tmp_path), "seerr_url": url,
                "seerr_public_url": "https://seer.example", "seerr_api_key": "k", "seerr_webhook_token": "w"})
            await s.start()
            await scenario(SimpleNamespace(s=s, client=client, calls=calls, url=url,
                                           room=SimpleNamespace(room_id=ROOM)))
    asyncio.run(go())


def test_room_is_encrypted_and_only_owner_invited(tmp_path):
    async def scenario(t):
        assert t.client.created["invite"] == [OWNER]
        assert t.client.created["initial_state"][0]["type"] == "m.room.encryption"
    run(tmp_path, scenario)


def test_card_has_encrypted_poster_and_seed_reactions(tmp_path, monkeypatch):
    async def scenario(t):
        monkeypatch.setattr(seerr, "POSTER_PREFIX", t.url)
        await t.s.handle(pending(image=t.url + "p.jpg"))
        kind, card = t.client.sent[0]
        assert card["msgtype"] == "m.image" and card["file"]["url"] == "mxc://x/poster" and "url" not in card
        assert t.client.uploads == [("image/jpeg", True, 4)]
        assert "A &lt;b&gt; Show" in card["formatted_body"] and "https://seer.example/tv/42" in card["formatted_body"]
        assert card["body"] == "📺 Series: A <b> Show (2020)\n👤 bob\nRequested Seasons: 1, 2"
        assert [c["m.relates_to"]["key"] for k, c in t.client.sent[1:]] == ["✅", "❌"]
        assert json.loads((tmp_path / "seerr_cards.json").read_text()) == {"$e1": "7"}
    run(tmp_path, scenario)


@pytest.mark.parametrize("image", ["", "http://192.168.1.1/x.jpg", "https://image.tmdb.org/t/p/w600null"])
def test_card_falls_back_to_text(tmp_path, image):
    async def scenario(t):
        await t.s.handle(pending(image=image))
        assert t.client.sent[0][1]["msgtype"] == "m.text" and t.client.uploads == []
    run(tmp_path, scenario)


@pytest.mark.parametrize("key,action", [("✅", "approve"), ("👍", "approve"), ("❌\ufe0f", "decline")])
def test_owner_reaction_decides(tmp_path, key, action):
    async def scenario(t):
        await t.s.handle(pending())
        await t.s.on_reaction(t.room, reaction("$e1", key))
        assert t.calls == [("7", action)]
    run(tmp_path, scenario)


def test_other_reactions_are_ignored(tmp_path):
    async def scenario(t):
        await t.s.handle(pending())
        await t.s.on_reaction(t.room, reaction("$e1", sender="@claude-notify:x"))
        await t.s.on_reaction(t.room, reaction("$e1", "🎉"))
        await t.s.on_reaction(t.room, reaction("$other"))
        await t.s.on_reaction(SimpleNamespace(room_id="!else:x"), reaction("$e1"))
        assert t.calls == []
    run(tmp_path, scenario)


def test_already_handled_request_is_not_decided_again(tmp_path):
    async def scenario(t):
        await t.s.handle(pending())
        await t.s.on_reaction(t.room, reaction("$e1"))
        assert t.calls == [] and "already handled" in t.client.texts()[-1] and t.s.cards == {}
    run(tmp_path, scenario, status=2)


def test_api_failure_is_reported_and_retryable(tmp_path):
    async def scenario(t):
        await t.s.handle(pending())
        await t.s.on_reaction(t.room, reaction("$e1"))
        assert "Could not approve" in t.client.texts()[-1] and t.s.cards == {"$e1": "7"}
    run(tmp_path, scenario, fail=True)


def test_outcome_replies_to_card(tmp_path):
    async def scenario(t):
        await t.s.handle(pending())
        await t.s.handle({**pending(), "notification_type": "MEDIA_APPROVED"})
        content = t.client.sent[-1][1]
        assert content["body"].startswith("✅ Accepted") and t.s.cards == {}
        assert content["m.relates_to"]["m.in_reply_to"]["event_id"] == "$e1"
    run(tmp_path, scenario)


def test_reconcile_applies_reaction_left_while_down(tmp_path):
    async def scenario(t):
        await t.s.handle(pending())
        t.client.relations = [reaction("$e1", "✅", "@claude-notify:x"), reaction("$e1", "❌")]
        await t.s.reconcile()
        assert t.calls == [("7", "decline")]
    run(tmp_path, scenario)


@pytest.mark.parametrize("missing", ["", "${SEERR_API_KEY}"])
def test_disabled_without_config(tmp_path, missing):
    s = seerr.SeerrRequests(None, {
        "owner_user": OWNER, "store_path": str(tmp_path), "seerr_url": "http://s", "seerr_public_url": "https://s",
        "seerr_api_key": missing, "seerr_webhook_token": "w"})
    assert not s.enabled


def test_webhook_uses_its_own_token(tmp_path):
    async def go():
        got = []

        async def handle(data):
            got.append(data)

        bot = SimpleNamespace(seerr=SimpleNamespace(enabled=True, webhook_token="w", handle=handle))
        async with TestServer(_make_app(bot, "main")) as srv:
            from aiohttp import ClientSession
            async with ClientSession() as http:
                for token, code in (("main", 401), ("w", 200)):
                    r = await http.post(srv.make_url("/seerr"), json={"a": 1}, headers={"Authorization": f"Bearer {token}"})
                    assert r.status == code
                r = await http.post(srv.make_url("/redact"), json={}, headers={"Authorization": "Bearer w"})
                assert r.status == 401
        assert got == [{"a": 1}]
    asyncio.run(go())
