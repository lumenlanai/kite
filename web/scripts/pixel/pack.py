"""Pack the text grids for the scene marks and note frames."""

import json
import struct
import zlib
from pathlib import Path

WEB = Path(__file__).resolve().parents[2]
SOURCE = WEB / "scene-src/px"
OUTPUT = WEB / "src/assets/scene/px"
SIGNATURE = b"\x89PNG\r\n\x1a\n"


def chunk(name, payload):
    return struct.pack(">I", len(payload)) + name + payload + struct.pack(">I", zlib.crc32(name + payload))


def png(width, height, table, pixels):
    rows = b"".join(b"\0" + pixels[begin:begin + width] for begin in range(0, len(pixels), width))
    header = struct.pack(">IIBBBBB", width, height, 8, 3, 0, 0, 0)
    return SIGNATURE + b"".join(chunk(key, data) for key, data in (
        (b"IHDR", header), (b"PLTE", table), (b"tRNS", b"\0"),
        (b"IDAT", zlib.compress(rows, level=9)), (b"IEND", b""),
    ))


def blocks(path, frames):
    lines = iter(path.read_text(encoding="ascii").splitlines())
    for header in lines:
        marker, key, index = header.split()
        box = frames[key][int(index)]
        if marker != "#":
            raise ValueError(f"{path.name}: invalid frame {header}")
        rows = [next(lines) for _ in range(box["h"] // 2)]
        if any(len(row) * 2 != box["w"] for row in rows):
            raise ValueError(f"{path.name}: invalid frame width {header}")
        yield (key, int(index)), box, rows


def pack(path, frames, size, entries, transparent, dark=False):
    colors = {item["symbol"]: item.get("dark", item["light"]) if dark else item["light"]
              for item in entries}
    table = b"\0\0\0" + b"".join(bytes.fromhex(color[1:]) for color in colors.values())
    indices = {symbol: index for index, symbol in enumerate(colors, 1)}
    indices[transparent] = 0
    width, height = size["width"], size["height"]
    pixels = bytearray(width * height)
    seen = set()
    for key, box, rows in blocks(path, frames):
        if key in seen:
            raise ValueError(f"{path.name}: repeated frame {key}")
        seen.add(key)
        x, y = box["x"], box["y"]
        for dy, row in enumerate(rows):
            doubled = bytes(indices[symbol] for symbol in row for _ in range(2))
            for j in range(2):
                start = (y + 2*dy + j) * width + x
                pixels[start:start+len(doubled)] = doubled
    if len(seen) != sum(len(row) for row in frames.values()):
        raise ValueError(f"{path.name}: missing frame")
    return png(width, height, table, pixels)


def pack_metadata(layout, output):
    office_keys = ("stage", "routes", "placements")
    sheet_keys = ("atlases", "avatars", "frameNote", "grids", "marks", "props", "states",
                  "rooms", "pods", "bandFg", "decor")
    sheet_keys += tuple(key for key in ("roomSides", "sceneUI") if key in layout)
    for filename, keys in (("office.json", office_keys), ("sheet.json", sheet_keys)):
        content = {key: layout[key] for key in keys}
        (output / filename).write_text(json.dumps(content, ensure_ascii=False, indent=1, sort_keys=True) + "\n")


def main():
    layout = json.loads((SOURCE / "layout.json").read_text())
    if "layouts" in layout["stage"]:
        pack_metadata(layout, OUTPUT)
    palette = json.loads((SOURCE / "palette.json").read_text())
    frame = layout["frameNote"]
    marks = {key: entry["frames"] for key, entry in layout["marks"].items()}
    corner = {"frame": [{"x": 0, "y": 0, "w": frame["width"], "h": frame["height"]}]}
    for file, frames, colors in (
        ("marks.png", marks, palette["marks"] + palette["gold"]),
        ("frame-note.png", corner, palette["frame"]),
        ("frame-note-dark.png", corner, palette["frame"]),
    ):
        dark = file == "frame-note-dark.png"
        path = SOURCE / ("marks.px" if file == "marks.png" else "frame-note.px")
        data = pack(path, frames, layout["atlases"][file], [palette["outline"], *colors],
                    palette["transparent"], dark)
        (OUTPUT / file).write_bytes(data)


if __name__ == "__main__":
    main()
