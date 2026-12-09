#!/usr/bin/env python3
"""
Generates the Windows node artwork from the VAManager 2.0 brand pixel grids.

    python3 installer/windows/art/generate.py [PATH/TO/panel/brand]   (needs Pillow)

Outputs (committed; CI does not need the panel repo):
    app.ico                       application / installer icon (16..256, nearest-neighbour)
    tray-{online,waiting,offline}.ico   tray icons with a status light
    wizard-image*.bmp, wizard-small*.bmp  Inno Setup wizard images (100% and 200%)

All artwork is original.
"""
import importlib.util
import sys
from pathlib import Path

from PIL import Image

sys.dont_write_bytecode = True  # do not leave __pycache__ in the panel repo

HERE = Path(__file__).resolve().parent
brand_dir = Path(sys.argv[1]) if len(sys.argv) > 1 else HERE.parents[3] / "panel" / "brand"
spec = importlib.util.spec_from_file_location("brand", brand_dir / "generate.py")
brand = importlib.util.module_from_spec(spec)
spec.loader.exec_module(brand)

BG = (0x1B, 0x1D, 0x21)
EDGE = (0x12, 0x13, 0x16)
ACCENT = (0x6F, 0xB5, 0x46)
MUTED = (0x9A, 0x98, 0x90)
LIGHTS = {"online": (0x6F, 0xB5, 0x46), "waiting": (0xE0, 0xA5, 0x26), "offline": (0xD9, 0x53, 0x3F)}

# Same 5x7 glyphs as winnode/pixelfont.go (subset).
FONT = {
    "N": ["#...#", "#...#", "##..#", "#.#.#", "#..##", "#...#", "#...#"],
    "O": [".###.", "#...#", "#...#", "#...#", "#...#", "#...#", ".###."],
    "D": ["####.", "#...#", "#...#", "#...#", "#...#", "#...#", "####."],
    "E": ["#####", "#....", "#....", "####.", "#....", "#....", "#####"],
}


def icon16():
    return brand.to_image([list(r) for r in brand.grid(brand.ICON_16)])


def icon32():
    return brand.to_image(brand.compose_32())


def icon32_plain():
    return brand.to_image([list(r) for r in brand.grid(brand.ICON_32)])


def with_light(im: Image.Image, color, size: int) -> Image.Image:
    """Status light in the bottom-right corner: a dark-edged square."""
    im = im.copy()
    w = im.width
    for y in range(w - size, w):
        for x in range(w - size, w):
            edge = x in (w - size, w - 1) or y in (w - size, w - 1)
            im.putpixel((x, y), EDGE + (255,) if edge else color + (255,))
    return im


def text(draw_on: Image.Image, s: str, x: int, y: int, scale: int, color):
    for i, ch in enumerate(s):
        for gy, row in enumerate(FONT[ch]):
            for gx, c in enumerate(row):
                if c == "#":
                    for dy in range(scale):
                        for dx in range(scale):
                            draw_on.putpixel((x + (i * 6 + gx) * scale + dx, y + gy * scale + dy), color)


def wizard_image(scale: int) -> Image.Image:
    """164x314 (x scale): the icon, NODE, and a pixel server rack on a ledge."""
    w, h = 164, 314
    im = Image.new("RGB", (w, h), BG)
    # faint pixel stars
    for i, (sx, sy) in enumerate([(12, 20), (140, 34), (30, 120), (150, 150), (70, 12), (120, 96), (18, 200)]):
        im.putpixel((sx, sy), (0x37, 0x3A, 0x41) if i % 2 else (0x5A, 0x5E, 0x66))
    logo = icon32().resize((96, 96), Image.NEAREST)
    im.paste(logo, ((w - 96) // 2, 40), logo)
    text(im, "NODE", (w - (4 * 6 - 1) * 3) // 2, 152, 3, ACCENT)
    # server rack: 3 units with lights
    rx, ry, rw = 52, 196, 60
    for u in range(3):
        y0 = ry + u * 22
        for y in range(y0, y0 + 20):
            for x in range(rx, rx + rw):
                edge = x in (rx, rx + rw - 1) or y in (y0, y0 + 19)
                hi = y == y0 + 1 or x == rx + 1
                im.putpixel((x, y), EDGE if edge else ((0x3C, 0x40, 0x48) if hi else (0x2A, 0x2D, 0x33)))
        for k, c in enumerate([ACCENT, ACCENT, (0xE0, 0xA5, 0x26)] if u == 1 else [ACCENT, MUTED]):
            for y in range(y0 + 8, y0 + 11):
                for x in range(rx + 6 + k * 6, rx + 9 + k * 6):
                    im.putpixel((x, y), c)
        for x in range(rx + 30, rx + rw - 6, 4):
            for y in range(y0 + 6, y0 + 14):
                im.putpixel((x, y), EDGE)
    # ledge
    for y in range(262, h):
        for x in range(w):
            if y == 262:
                c = (0x84, 0xC4, 0x56)
            elif y < 266:
                c = (0x5D, 0x9B, 0x3A)
            elif y < 268:
                c = (0x3A, 0x66, 0x22)
            else:
                c = (0x24, 0x27, 0x2C) if (x // 8 + y // 8) % 2 else (0x1E, 0x20, 0x25)
            im.putpixel((x, y), c)
    return im.resize((w * scale, h * scale), Image.NEAREST)


def wizard_small(scale: int) -> Image.Image:
    im = Image.new("RGB", (55, 55), BG)
    logo = icon16().resize((48, 48), Image.NEAREST)
    im.paste(logo, (3, 3), logo)
    return im.resize((55 * scale, 55 * scale), Image.NEAREST)


def main():
    i16, i32 = icon16(), icon32()
    sizes = {16: i16, 32: i32, 48: i16.resize((48, 48), Image.NEAREST),
             64: i32.resize((64, 64), Image.NEAREST), 128: i32.resize((128, 128), Image.NEAREST),
             256: i32.resize((256, 256), Image.NEAREST)}
    sizes[256].save(HERE / "app.ico", sizes=[(s, s) for s in sizes], append_images=[sizes[s] for s in sizes if s != 256])
    p32 = icon32_plain()
    for name, color in LIGHTS.items():
        t16, t32 = with_light(i16, color, 6), with_light(p32, color, 12)
        t32.save(HERE / f"tray-{name}.ico", sizes=[(16, 16), (32, 32)], append_images=[t16])
    for scale, suffix in ((1, ""), (2, "-200")):
        wizard_image(scale).save(HERE / f"wizard-image{suffix}.bmp")
        wizard_small(scale).save(HERE / f"wizard-small{suffix}.bmp")
    print("windows art written to", HERE)


if __name__ == "__main__":
    main()
