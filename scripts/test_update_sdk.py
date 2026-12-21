import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import update_sdk as sdk


class SDKUpdateTest(unittest.TestCase):
    def test_stable_only(self):
        mod = f"\t{sdk.MODULE} v0.4.0\n"
        self.assertIsNone(sdk.candidate("v0.4.0", mod, "v0.4.0"))
        self.assertIsNone(sdk.candidate("v0.4.0", mod, "v0.3.9"))
        self.assertEqual(sdk.candidate("v0.4.0", mod, "v0.10.0"), "v0.10.0")
        for bad in ("v0.5.0-rc1", "v0.5.0-0.20261201-abcd", "main", ""):
            with self.assertRaises(ValueError):
                sdk.candidate("v0.4.0", mod, bad)
        with self.assertRaises(ValueError):
            sdk.candidate("v0.2.2", mod, "v0.3.0")
        with self.assertRaises(ValueError):
            sdk.candidate("v0.4.0", "", "v0.4.0")

    def test_migration_and_update(self):
        for old, current, latest in [(sdk.LEGACY, "v0.4.0", "v0.4.0"),
                                     (sdk.MODULE, "v0.4.0", "v0.5.0")]:
            with self.subTest(old=old), tempfile.TemporaryDirectory() as directory:
                cwd = Path.cwd()
                try:
                    os.chdir(directory)
                    Path("VERSION").write_text("0.1.19\n")
                    Path("go.mod").write_text(f"\t{sdk.MODULE} {current}\n")

                    def command(*args):
                        if args[0] == "git":
                            return f"\t{old} {current}"
                        if args[-1].endswith("@latest"):
                            return latest
                        if args[1:3] == ("mod", "edit"):
                            Path("go.mod").write_text(f"\t{sdk.MODULE} {latest}\n")
                        if "-json" in args:
                            return '{"Version":"' + latest + '"}'
                        return ""

                    with patch.object(sdk, "run", command):
                        sdk.prepare()
                    self.assertEqual(Path("VERSION").read_text(), "0.1.20\n")
                    self.assertEqual(sdk.pin(Path("go.mod").read_text(), sdk.MODULE), latest)
                finally:
                    os.chdir(cwd)
