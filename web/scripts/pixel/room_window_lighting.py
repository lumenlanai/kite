"""Extend the native room floor around the approved wing artwork."""

import base64
import zlib

import numpy as np
from PIL import Image, ImageDraw

from layout_rooms import ROOM
from prep import atlas_crop, plank_field, webp
from room_edge_repair import (JOIN_WIDTH, LEFT_WALL, RIGHT_WALL, SPLIT, WIDTH,
                              contact_shadow, staged_props)

LEFT_BASEBOARD = 120
RIGHT_BASEBOARD = 257
RIGHT_BEVEL = 34
LUMA = np.array((.2126, .7152, .0722))
LEFT_GLAZING = ((145, 28, 287, 96), (724, 27, 914, 96))
CORE_GLAZING = (925, 49, 951, 153)
BAY_GLAZING = (34, 30, 825, 199)

def floor_parts(planks):
    return {part: planks[(np.arange(geometry["h"]) - (SPLIT if part == "top" else 0)) % len(planks)]
            for part, geometry in ROOM.items()}


def wing_ground(top, bottom, side, theme):
    x = -WIDTH if side == "left" else WIDTH
    return floor_parts(plank_field(top, bottom, x, WIDTH, theme))


def glass_limit(core):
    x0, y0, x1, y1 = CORE_GLAZING
    return float(np.percentile(core[y0:y1, x0:x1] @ LUMA, 90))


def ray_mask(side):
    mask = Image.new("1", (WIDTH, SPLIT))
    draw = ImageDraw.Draw(mask)
    if side == "left":
        banks = ((140, 145, 143, 39, -21, 3, 2), (714, 146, 171, 51, -29, 3, 2))
    else:
        banks = tuple((x, 283, 184, 63, 28, 4, 4) for x in (36, 242, 448, 655, 862))
    for start, top, width, height, skew, columns, rows in banks:
        for row in range(rows):
            y0 = round(row * height / rows)
            y1 = round((row + 1) * height / rows) - 4
            near, far = round(skew * y0 / height), round(skew * y1 / height)
            for column in range(columns):
                x0 = start + round(column * width / columns)
                x1 = start + round((column + 1) * width / columns) - 8
                if x0 + max(near, far) >= WIDTH - 8:
                    break
                draw.polygon(((x0 + near, top + y0), (x1 + near, top + y0),
                              (x1 + far, top + y1), (x0 + far, top + y1)), fill=1)
    return np.asarray(mask)


def wall_mask(side):
    rows = np.arange(SPLIT)[:, None]
    columns = np.arange(WIDTH)
    if side == "left":
        foot = np.full(WIDTH, LEFT_WALL)
    else:
        foot = np.interp(columns, (0, 41), (RIGHT_WALL, 273))
        foot[:JOIN_WIDTH] = RIGHT_WALL
    return rows < foot


def prop_mask(prop):
    _, _, width, height = prop["frame"]
    bits = np.frombuffer(zlib.decompress(base64.b64decode(prop["alpha"])), dtype=np.uint8)
    return np.unpackbits(bits, count=width * height).reshape(height, width).astype(bool)


def compose_floor_wings(room, approved_atlas, props):
    theme = room.theme
    frames = room.sheet["rooms"][theme]
    top, bottom = (atlas_crop(room.room_atlas, frames[part]) for part in ("top", "bottom"))
    packing = room.sheet["roomSides"][theme]
    out = Image.new("RGB", approved_atlas.size)
    for side in ("left", "right"):
        floor = wing_ground(top, bottom, side, theme)
        protected = wall_mask(side) | ray_mask(side)
        approved = np.asarray(atlas_crop(approved_atlas, packing[side]["top"]).convert("RGB"))
        floor["top"][protected] = approved[protected]
        lower = Image.fromarray(floor["bottom"]).convert("RGBA")
        for _, wing_side, sprite, anchor in staged_props(props):
            if wing_side == side:
                anchor = anchor[0], anchor[1] - SPLIT
                contact_shadow(lower, sprite, anchor, theme, opacity=87)
                lower.alpha_composite(sprite, anchor)
        floor["bottom"] = np.asarray(lower.convert("RGB"))
        for part, pixels in floor.items():
            frame = packing[side][part]
            cut = Image.fromarray(pixels)
            room_part = atlas_crop(room.room_atlas, frames[part])
            inner = 0 if side == "left" else WIDTH - 1
            cut.paste(room_part.crop((inner, 0, inner + 1, cut.height)), (WIDTH - 1 if side == "left" else 0, 0))
            out.paste(cut, (frame["x"], frame["y"]))
    return webp(out)
