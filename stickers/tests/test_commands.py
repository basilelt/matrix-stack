import asyncio
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import commands as c


def sticker(i, url=None):
    return {"id": i, "body": i, "url": url or f"mxc://h/{i}", "info": {}}


class FakeApi:
    def __init__(self):
        self.data = [
            {"id": "cats", "title": "Cats", "stickers": [sticker("a"), sticker("b"), sticker("c")]},
            {"id": "cafe", "title": "Café Crème", "stickers": [sticker("x")]},
            {"id": "dogs", "title": "Dogs", "stickers": []},
        ]
        self.calls = []

    async def packs(self):
        return self.data

    async def call(self, method, path, body=None):
        self.calls.append((method, path, body))
        if method == "POST":
            return {"id": "new-one", "title": body["title"]}
        if method == "PATCH" and body and "move_to" in body:
            return {"id": "a_2"}
        if method == "PATCH" and body and "id" in body and body["id"] == "dup":
            raise c.CmdError("manager refused: exists")
        return {}


def run(body, reply=None, api=None):
    api = api or FakeApi()
    return asyncio.run(c.execute(api, body, reply)), api.calls


class Parsing(unittest.TestCase):
    def test_is_command(self):
        self.assertTrue(c.is_command("!stickers list"))
        self.assertTrue(c.is_command("  !Stickers"))
        self.assertFalse(c.is_command("!stickersx list"))
        self.assertFalse(c.is_command("hello !stickers"))

    def test_tokenize_quotes_and_smart_quotes(self):
        self.assertEqual(c.tokenize('!stickers pack rename cats “Big Cats”'), ["pack", "rename", "cats", "Big Cats"])
        self.assertEqual(c.tokenize("!stickers pack new it's"), ["pack", "new", "it's"])

    def test_strip_reply_fallback(self):
        self.assertEqual(c.strip_reply_fallback("> <@a:h> sticker\n> more\n\n!stickers delete"), "!stickers delete")
        self.assertEqual(c.strip_reply_fallback("!stickers list"), "!stickers list")

    def test_user_power(self):
        pl = {"users": {"@a:h": 100}, "users_default": 10}
        self.assertEqual((c.user_power(pl, "@a:h"), c.user_power(pl, "@b:h"), c.user_power({}, "@b:h")), (100, 10, 0))

    def test_norm(self):
        self.assertEqual(c.norm(" Café "), "cafe")

    def test_resolve_pack_by_id_or_title_accent_insensitive(self):
        packs = FakeApi().data
        self.assertEqual(c.resolve_pack(packs, "CAFE")["id"], "cafe")
        self.assertEqual(c.resolve_pack(packs, "cafe creme")["id"], "cafe")
        self.assertEqual(c.resolve_pack(packs, "Café Crème")["id"], "cafe")
        with self.assertRaises(c.CmdError):
            c.resolve_pack(packs, "nope")

    def test_front_order(self):
        self.assertEqual(c.front_order(["c", "c", "zz"], ["a", "b", "c"]), ["c", "a", "b"])

    def test_resolve_sticker_case_insensitive(self):
        pack = {"title": "T", "id": "t", "stickers": [sticker("Black_Cat")]}
        self.assertEqual(c.resolve_sticker(pack, "black_cat")["id"], "Black_Cat")


class Execute(unittest.TestCase):
    def test_help_and_empty(self):
        self.assertIn("!stickers rename", run("!stickers help")[0])
        self.assertIn("!stickers list", run("!stickers")[0])

    def test_list(self):
        out, _ = run("!stickers list")
        self.assertEqual(out.splitlines()[0], "1. Cats (cats): 3")
        self.assertIn("a, b, c", run("!stickers list cats")[0])

    def test_rename_full_updates_body(self):
        out, calls = run("!stickers rename cats a alpha")
        self.assertEqual(calls, [("PATCH", "/api/packs/cats/stickers/a", {"id": "alpha", "body": "alpha"})])
        self.assertIn("alpha", out)

    def test_rename_bad_shortcode(self):
        out, calls = run("!stickers rename cats a bad/name")
        self.assertTrue(out.startswith("Error:"))
        self.assertEqual(calls, [])

    def test_manager_error_surfaces(self):
        self.assertIn("exists", run("!stickers rename cats a dup")[0])

    def test_move_and_delete(self):
        out, calls = run("!stickers move cats a dogs")
        self.assertEqual(calls, [("PATCH", "/api/packs/cats/stickers/a", {"move_to": "dogs"})])
        self.assertIn("a_2", out)
        _, calls = run("!stickers delete cats b")
        self.assertEqual(calls, [("DELETE", "/api/packs/cats/stickers/b", None)])

    def test_move_same_pack_rejected(self):
        self.assertTrue(run("!stickers move cats a cats")[0].startswith("Error"))

    def test_order_partial(self):
        _, calls = run("!stickers order cats c a")
        self.assertEqual(calls, [("PUT", "/api/packs/cats/order", ["c", "a", "b"])])

    def test_pack_commands(self):
        _, calls = run("!stickers pack new Big Cats")
        self.assertEqual(calls, [("POST", "/api/packs", {"title": "Big Cats"})])
        _, calls = run('!stickers pack rename cafe "Le Café"')
        self.assertEqual(calls, [("PATCH", "/api/packs/cafe", {"title": "Le Café"})])
        _, calls = run("!stickers pack delete dogs")
        self.assertEqual(calls, [("DELETE", "/api/packs/dogs", None)])
        _, calls = run("!stickers pack order dogs cafe")
        self.assertEqual(calls, [("PUT", "/api/order", ["dogs", "cafe", "cats"])])
        _, calls = run("!stickers pack icon cats b")
        self.assertEqual(calls, [("PATCH", "/api/packs/cats", {"avatar_sticker": "b"})])

    def test_reply_forms(self):
        _, calls = run("!stickers rename zeta", reply="mxc://h/b")
        self.assertEqual(calls, [("PATCH", "/api/packs/cats/stickers/b", {"id": "zeta", "body": "zeta"})])
        _, calls = run("!stickers move dogs", reply="mxc://h/x")
        self.assertEqual(calls, [("PATCH", "/api/packs/cafe/stickers/x", {"move_to": "dogs"})])
        _, calls = run("!stickers delete", reply="mxc://h/c")
        self.assertEqual(calls, [("DELETE", "/api/packs/cats/stickers/c", None)])

    def test_reply_unknown_and_full_form_wins(self):
        self.assertIn("not in any pack", run("!stickers delete", reply="mxc://h/none")[0])
        _, calls = run("!stickers delete cats a", reply="mxc://h/x")
        self.assertEqual(calls, [("DELETE", "/api/packs/cats/stickers/a", None)])

    def test_missing_args_and_unknown(self):
        self.assertTrue(run("!stickers delete")[0].startswith("Error: usage"))
        self.assertTrue(run("!stickers frobnicate")[0].startswith("Error: unknown"))
        self.assertIn("no pack", run("!stickers list nothing")[0])


if __name__ == "__main__":
    unittest.main()
