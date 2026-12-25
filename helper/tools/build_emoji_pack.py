#!/usr/bin/env python3
"""Packs Google's Noto emoji images for the plugin: emoji/emoji.pack (PNG files
one after the other), emoji/emoji.idx (name, offset and length of each) and
their license.

    build_emoji_pack.py NOTO_DIR OUT_DIR

NOTO_DIR is a checkout of https://github.com/googlefonts/noto-emoji (see
.github/workflows/release.yml for the folders it needs). The names are those of
emoji_data.go. Needs Pillow and pngquant.
"""

import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

from PIL import Image

SIZE = 72  # pixels; text at the default size needs about 40 on a 300 dpi Kindle


def emoji_names():
    """Yields (code points, name) from the emojiToName table."""
    src = (Path(__file__).parent.parent / "emoji_data.go").read_text("utf-8")
    table = src[src.index("var emojiToName"):src.index("var nameToEmoji")]
    for key, name in re.findall(r'^\t"([^"]+)":\s+"([^"]+)",$', table, re.M):
        text = re.sub(r"\\U([0-9a-f]{8})|\\u([0-9a-f]{4})", lambda m: chr(int(m[1] or m[2], 16)), key)
        yield [ord(c) for c in text], name


def find_image(noto, points):
    name = "emoji_u" + "_".join("%04x" % p for p in points if p != 0xFE0F) + ".png"
    for folder in ("2D/png/128", "3D/png/128"):  # the flags are only in 3D
        if (noto / folder / name).exists():
            return noto / folder / name
    return None


def main():
    noto, out = Path(sys.argv[1]), Path(sys.argv[2])
    out.mkdir(parents=True, exist_ok=True)
    names, missing = {}, []
    with tempfile.TemporaryDirectory() as tmp:
        tmp = Path(tmp)
        for points, name in emoji_names():
            src = find_image(noto, points)
            if not src:
                missing.append(name)
                continue
            if name in names:
                continue
            names[name] = tmp / ("%05d.png" % len(names))
            with Image.open(src) as im:
                im.convert("RGBA").resize((SIZE, SIZE), Image.LANCZOS).save(names[name])
        if missing:
            print("no image for", len(missing), "emoji:", ", ".join(missing[:20]), file=sys.stderr)
        if len(names) < 3000:
            sys.exit("too few images: is NOTO_DIR complete?")
        files = [str(p) for p in names.values()]
        for i in range(0, len(files), 500):
            subprocess.run(["pngquant", "--force", "--ext", ".png", "--strip", "--speed", "3", "128", "--"]
                           + files[i:i + 500], check=True)
        offset = 0
        with open(out / "emoji.pack", "wb") as pack, open(out / "emoji.idx", "w", encoding="utf-8", newline="\n") as idx:
            for name, path in sorted(names.items()):
                data = path.read_bytes()
                pack.write(data)
                idx.write("%s\t%d\t%d\n" % (name, offset, len(data)))
                offset += len(data)
    shutil.copy(noto / "LICENSE", out / "LICENSE")
    print("%d emoji, %.1f MB" % (len(names), offset / 1e6))


if __name__ == "__main__":
    main()
