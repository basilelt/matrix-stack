import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import resync as r

OK = r.ORDER_KEY


def ev(typ, key, content):
    return {"type": typ, "state_key": key, "content": content}


def img(n):
    return {"url": f"mxc://h/{n}", "body": n, "info": {"mimetype": "image/webp"}}


def pack(title, names, order=None, **meta):
    m = {"display_name": title, **meta}
    if order is not None:
        m[OK] = order
    return {"pack": m, "images": {n: img(n) for n in names}}


class LivePacks(unittest.TestCase):
    def test_empty_content_is_deleted(self):
        events = [ev("m.room.image_pack", "a", {}), ev("im.ponies.room_emotes", "a", {}),
                  ev("m.room.image_pack", "b", pack("B", ["x"]))]
        self.assertEqual(set(r.live_packs(events)), {"b"})

    def test_stable_wins_and_legacy_only_is_kept(self):
        events = [ev("im.ponies.room_emotes", "a", pack("Old", ["x"])), ev("m.room.image_pack", "a", pack("New", ["x"])),
                  ev("im.ponies.room_emotes", "l", pack("Legacy", ["y"]))]
        live = r.live_packs(events)
        self.assertEqual(live["a"]["pack"]["display_name"], "New")
        self.assertIn("l", live)

    def test_stable_blank_deletes_even_if_legacy_live(self):
        events = [ev("m.room.image_pack", "a", {}), ev("im.ponies.room_emotes", "a", pack("A", ["x"]))]
        self.assertEqual(r.live_packs(events), {})

    def test_unsafe_state_keys_are_ignored(self):
        events = [ev("m.room.image_pack", k, pack("X", ["x"])) for k in ("", "index", "../a", "a/b", ".hidden", "ok-1")]
        self.assertEqual(set(r.live_packs(events)), {"ok-1"})

    def test_empty_pack_is_live(self):
        self.assertIn("n", r.live_packs([ev("m.room.image_pack", "n", {"pack": {"display_name": "N"}, "images": {}})]))


class Ordering(unittest.TestCase):
    def test_merge_order(self):
        self.assertEqual(r.merge_order(["c", "zz", "a"], ["a", "b"], ["a", "b", "c", "d"]), ["c", "a", "b", "d"])
        self.assertEqual(r.merge_order(None, ["b", "a"], ["a", "b", "c"]), ["b", "a", "c"])

    def test_pack_order_event_then_current_then_unknown(self):
        events = [ev(r.ORDER_EVENT, "", {"order": ["c", "a"]}),
                  *[ev("m.room.image_pack", k, pack(k, ["x"])) for k in "abcd"]]
        index, _ = r.build(events, ["d", "b", "a"], {})
        self.assertEqual(index, ["c", "a", "d", "b"])

    def test_without_order_event_keeps_index_and_appends_new(self):
        events = [ev("m.room.image_pack", k, pack(k, ["x"])) for k in "abc"]
        index, _ = r.build(events, ["c", "a", "gone"], {})
        self.assertEqual(index, ["c", "a", "b"])

    def test_deleted_pack_disappears_from_index(self):
        events = [ev("m.room.image_pack", "a", {}), ev("m.room.image_pack", "b", pack("B", ["x"]))]
        index, packs = r.build(events, ["a", "b"], {})
        self.assertEqual((index, list(packs)), (["b"], ["b"]))

    def test_image_order_field(self):
        events = [ev("m.room.image_pack", "a", pack("A", ["a", "b", "c"], order=["c", "a"]))]
        _, packs = r.build(events, ["a"], {})
        self.assertEqual([s["id"] for s in packs["a"]["stickers"]], ["c", "a", "b"])

    def test_image_order_fallback_to_manifest(self):
        old = {"a": {"stickers": [{"id": "c"}, {"id": "b"}, {"id": "a"}]}}
        events = [ev("m.room.image_pack", "a", pack("A", ["a", "b", "c", "d"]))]
        _, packs = r.build(events, ["a"], old)
        self.assertEqual([s["id"] for s in packs["a"]["stickers"]], ["c", "b", "a", "d"])

    def test_image_order_ignores_unknown_shortcodes(self):
        events = [ev("m.room.image_pack", "a", pack("A", ["a", "b"], order=["zz", "b"]))]
        _, packs = r.build(events, [], {})
        self.assertEqual([s["id"] for s in packs["a"]["stickers"]], ["b", "a"])


class Manifest(unittest.TestCase):
    def test_fields(self):
        content = pack("Cats", ["a"], avatar_url="mxc://h/a")
        m = r.to_manifest("cats", content, None)
        self.assertEqual(m, {"title": "Cats", "id": "cats", "avatar_url": "mxc://h/a",
                             "stickers": [{"id": "a", "body": "a", "url": "mxc://h/a", "info": {"mimetype": "image/webp"}}]})

    def test_skips_images_without_url_and_defaults_title(self):
        m = r.to_manifest("p", {"pack": {}, "images": {"a": {"body": "x"}, "b": img("b")}}, None)
        self.assertEqual((m["title"], [s["id"] for s in m["stickers"]]), ("p", ["b"]))

    def test_roundtrip_is_stable(self):
        content = pack("Cats", ["b", "a"], order=["b", "a"], avatar_url="mxc://h/a")
        m = r.to_manifest("cats", content, None)
        back = r.state_content(m)
        self.assertEqual(r.to_manifest("cats", back, m), m)
        self.assertEqual(back["pack"][OK], ["b", "a"])
        self.assertEqual(back["pack"]["display_name"], "Cats")

    def test_custom_usage_preserved(self):
        content = {"pack": {"display_name": "E", "usage": ["emoticon"]},
                   "images": {"a": {**img("a"), "usage": ["emoticon", "sticker"]}}}
        back = r.state_content(r.to_manifest("e", content, None))
        self.assertEqual(back["pack"]["usage"], ["emoticon"])
        self.assertEqual(back["images"]["a"]["usage"], ["emoticon", "sticker"])


if __name__ == "__main__":
    unittest.main()
