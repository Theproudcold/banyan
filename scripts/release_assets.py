"""Keep GitHub download links, display labels and checksum entries in sync."""

import hashlib
import os
from pathlib import Path
import subprocess
import sys
from urllib.parse import quote


# Updaters and SSH deployment use the filenames, not the display labels.
SETUP = "Banyan-Setup.exe"
PORTABLE = "Banyan-Portable.exe"
CHECKSUMS = "SHA256SUMS.txt"
TARGETS = (
    ("Windows x64", PORTABLE, "banyan-windows-amd64.exe"),
    ("macOS Apple 芯片（ARM64）", "banyan-desktop-darwin-arm64", "banyan-darwin-arm64"),
    ("macOS Intel（x64）", "banyan-desktop-darwin-amd64", "banyan-darwin-amd64"),
    ("Linux x64", "banyan-desktop-linux-amd64", "banyan-linux-amd64"),
    ("Linux ARM64", "banyan-desktop-linux-arm64", "banyan-linux-arm64"),
)


def labels():
    assets = {SETUP: "Windows x64 · 桌面安装版（推荐）"}
    for platform, desktop, cli in TARGETS:
        assets[desktop] = platform + (" · 桌面免安装版" if desktop == PORTABLE else " · 桌面版")
        assets[cli] = platform + " · 命令行 CLI"
    assets[CHECKSUMS] = "SHA256SUMS.txt · 文件校验清单"
    return assets


def prepare(dist):
    names = set(labels()) - {CHECKSUMS}
    unexpected = {p.name for p in dist.iterdir()} - names - {CHECKSUMS}
    if unexpected:
        raise ValueError(f"Unexpected release files: {sorted(unexpected)}")
    lines = []
    for name in sorted(names):
        path = dist / name
        if not path.is_file() or not path.stat().st_size:
            raise ValueError(f"Missing or empty binary: {name}")
        with path.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        lines.append(f"{digest}  {name}\n")
    (dist / CHECKSUMS).write_text("".join(lines), encoding="ascii", newline="\n")


def downloads(repository, tag):
    base = f"https://github.com/{repository}/releases/download/{quote(tag, safe='')}/"
    lines = [
        "## 下载产物与校验",
        "",
        "| 系统 | 桌面客户端 | 命令行 CLI |",
        "| --- | --- | --- |",
    ]
    for platform, desktop, cli in TARGETS:
        if desktop == PORTABLE:
            links = f"[**安装版（推荐）**]({base}{SETUP}) · [免安装版]({base}{desktop})"
        else:
            links = f"[下载桌面版]({base}{desktop})"
        lines.append(f"| {platform} | {links} | [下载 CLI]({base}{cli}) |")
    return lines + [
        "",
        "Windows 手动升级前请从托盘退出 Banyan。Linux 和 macOS 下载后请执行 `chmod +x <文件名>`。",
        "",
        f"[下载 SHA-256 校验清单]({base}{CHECKSUMS})",
        "",
    ]


def publish(dist, tag):
    files = [f"{dist / name}#{label}" for name, label in labels().items()]
    options = [
        "--title", f"Banyan {tag}", "--notes-file", "RELEASE_NOTES.md",
        "--prerelease=" + str("-" in tag).lower(),
    ]
    # A retry can encounter a draft after an interrupted upload.
    existing = subprocess.run(
        ["gh", "release", "view", tag, "--json", "isDraft", "--jq", ".isDraft"],
        capture_output=True, text=True,
    )
    if existing.returncode == 0:
        if existing.stdout.strip() != "true":
            raise RuntimeError(f"Release {tag} is already published")
        subprocess.run(["gh", "release", "upload", tag, "--clobber", *files], check=True)
        subprocess.run(["gh", "release", "edit", tag, "--draft=false", *options], check=True)
    else:
        subprocess.run(["gh", "release", "create", tag, "--verify-tag", *options, *files], check=True)


if __name__ == "__main__":
    if sys.argv[1:] == ["prepare"]:
        prepare(Path("dist"))
    elif sys.argv[1:] == ["publish"]:
        publish(Path("dist"), os.environ["GITHUB_REF_NAME"])
    else:
        sys.exit("Usage: release_assets.py prepare|publish")
