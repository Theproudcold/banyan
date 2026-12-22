import hashlib
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from scripts import release_assets as release


class ReleaseAssetsTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dist = Path(tmp.name)
        # These are public URLs used by existing updaters and SSH deployment.
        self.binaries = {"Banyan-Setup.exe", "Banyan-Portable.exe", "banyan-windows-amd64.exe"}
        for system in ("darwin", "linux"):
            for arch in ("amd64", "arm64"):
                self.binaries.update({f"banyan-{system}-{arch}", f"banyan-desktop-{system}-{arch}"})
        for name in self.binaries:
            (self.dist / name).write_bytes(name.encode())

    def test_public_files_match_checksums_and_links(self):
        release.prepare(self.dist)
        lines = (self.dist / "SHA256SUMS.txt").read_bytes().decode().splitlines()
        expected = [hashlib.sha256(name.encode()).hexdigest() + "  " + name
                    for name in sorted(self.binaries)]
        self.assertEqual(lines, expected)
        self.assertEqual(release.binary_names(), self.binaries)
        notes = "\n".join(release.downloads("owner/project", "v2.0.0+test"))
        self.assertTrue(notes.startswith("## 下载产物与校验\n"))
        links = re.findall(r"\]\(([^)]+)\)", notes)
        base = "https://github.com/owner/project/releases/download/v2.0.0%2Btest/"
        self.assertCountEqual(links, [base + name for name in self.binaries | {"SHA256SUMS.txt"}])

    def test_reject_incomplete_or_duplicate_bundle(self):
        duplicate = self.dist / "banyan-desktop-windows-amd64.exe"
        duplicate.write_bytes((self.dist / release.PORTABLE).read_bytes())
        with self.assertRaisesRegex(ValueError, "Unexpected"):
            release.prepare(self.dist)
        duplicate.unlink()
        portable = self.dist / release.PORTABLE
        portable.write_bytes(b"")
        with self.assertRaisesRegex(ValueError, "empty"):
            release.prepare(self.dist)
        portable.unlink()
        with self.assertRaisesRegex(ValueError, "Missing"):
            release.prepare(self.dist)

    @patch("scripts.release_assets.subprocess.run")
    def test_create_release_with_original_filenames(self, run):
        run.return_value = subprocess.CompletedProcess([], 1)
        release.publish(self.dist, "v2.0.0")
        command = run.call_args.args[0]
        self.assertEqual(command[:4], ["gh", "release", "create", "v2.0.0"])
        self.assertIn("--verify-tag", command)
        self.assertIn("--prerelease=false", command)
        self.assert_upload_paths(command)

    def assert_upload_paths(self, command):
        paths = [arg for arg in command if Path(arg).parent == self.dist]
        self.assertCountEqual(paths, [str(self.dist / name) for name in self.binaries | {"SHA256SUMS.txt"}])

    @patch("scripts.release_assets.subprocess.run")
    def test_resume_only_drafts(self, run):
        run.return_value = subprocess.CompletedProcess([], 0, stdout="true\n")
        release.publish(self.dist, "v2.0.0-rc.1")
        self.assertEqual([call.args[0][2] for call in run.call_args_list], ["view", "upload", "edit"])
        self.assert_upload_paths(run.call_args_list[1].args[0])
        self.assertIn("--prerelease=true", run.call_args.args[0])
        run.reset_mock()
        run.return_value = subprocess.CompletedProcess([], 0, stdout="false\n")
        with self.assertRaisesRegex(RuntimeError, "already published"):
            release.publish(self.dist, "v2.0.0")
        run.assert_called_once()
