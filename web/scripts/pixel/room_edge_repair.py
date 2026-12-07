"""Register intact edge props and repair the cut-safe room and wing surfaces."""

import hashlib
import base64
import zlib

import numpy as np
from PIL import Image

from prep import HOST_RUG, RUG_FIELD, RUG_SIDES, atlas_crop, plank_field, protect_gold, quiet_interface, room_mid, rug_weave, webp

WIDTH, HEIGHT = 960, 540
GUIDE_MARGIN = 128
SPLIT = 398
RUG_TOP, RUG_BASE = 143, 413
LIP = 4
LEFT_WALL, RIGHT_WALL = 139, 278
JOIN_WIDTH = 12
WINDOW_BODY = 244
HEM = 9
REMINDER = (733, 148, 28, 28)
# The center stays out of the repaint. The only interior changes are the two
# rug edges, its closed ends, and the strip of floor below the host rug.
REPAIR_BOXES = (
    (0, 0, 55, 540), (0, 380, 78, 440), (0, 437, 84, 540),
    (48, RUG_TOP - 3, 107, SPLIT), (690, RUG_TOP - 3, 753, SPLIT),
    (48, RUG_TOP, 748, RUG_TOP + HEM),
    (48, SPLIT, 754, RUG_BASE + 5), (0, SPLIT - LIP, 960, SPLIT + LIP),
    (904, 0, 960, 244), (947, 240, 960, 375), (880, 362, 960, 540),
    (781, 368, 917, SPLIT + 8), (728, 143, 766, 181),
)


def protected_digest(image):
    protected = np.ones((image.height, image.width), dtype=bool)
    for x0, y0, x1, y1 in REPAIR_BOXES:
        protected[y0:y1, x0:x1] = False
    return hashlib.sha256(np.asarray(image)[protected].tobytes()).hexdigest()


def registered_edge_art(image):
    return image.convert("RGBA").resize((WIDTH + 2 * GUIDE_MARGIN, HEIGHT), Image.Resampling.BOX)


def left_wall_art(donor):
    return donor.crop((145, 0, 169, LEFT_WALL)).resize((79, LEFT_WALL), Image.Resampling.BOX)


def wall_guides(source, right_bridge):
    donor = registered_edge_art(source)
    left = left_wall_art(donor).crop((24, 0, 24 + LIP, LEFT_WALL))
    right = right_bridge.crop((JOIN_WIDTH - LIP, 0, JOIN_WIDTH, RIGHT_WALL))
    return {"wallLeft": protect_gold(left.convert("RGB")), "wallRight": protect_gold(right.convert("RGB"))}


def arch_guides(source, bridge):
    left = left_wall_art(registered_edge_art(source))
    tiles = {"left": left.crop((24 - JOIN_WIDTH, 0, 24 + JOIN_WIDTH, LEFT_WALL)),
             "right": bridge.crop((0, 0, JOIN_WIDTH * 2, RIGHT_WALL))}
    return {name: base64.b64encode(zlib.compress(protect_gold(tile.convert("RGB")).tobytes())).decode("ascii")
            for name, tile in tiles.items()}


def wood_scene(top, bottom, x, width, theme):
    planks = plank_field(top, bottom, x, width, theme)
    rows = (np.arange(HEIGHT) - SPLIT) % len(planks)
    return Image.fromarray(planks[rows]).convert("RGBA")


def right_return(donor, top, bottom, theme):
    """Continue the existing diagonal wall foot and its cast shade through the join."""
    first = WIDTH + GUIDE_MARGIN - JOIN_WIDTH
    bridge = donor.crop((first, 0, first + JOIN_WIDTH + 26, RIGHT_WALL))
    ground = wood_scene(top, bottom, WIDTH - JOIN_WIDTH, bridge.width, theme)
    for row in range(268, RIGHT_WALL):
        box = (0, row, bridge.width, row + 1)
        bridge.paste(Image.blend(bridge.crop(box), ground.crop(box), (row - 268) / 9), (0, row))
    return protect_gold(bridge.convert("RGB")).convert("RGBA")


def place(target, source, box):
    target.paste(source.crop(box), box[:2])


def blend_edge_patch(target, donor, box, edge):
    """Join the repainted portion inside existing architectural surfaces."""
    x0, y0, x1, y1 = box
    tile = donor.crop(box)
    ramp = np.clip(np.arange(tile.width) / 8, 0, 1)
    if edge == "left":
        ramp = ramp[::-1]
    mask = Image.fromarray(np.tile(np.rint(ramp * 255).astype(np.uint8), (tile.height, 1)))
    target.paste(tile, (x0, y0), mask)


def aligned_rug(target, source, floor):
    # Erase the original tapered sides on the shell. Leave the host table
    # silhouetted over the floor where its left side is close to the rug.
    existing = np.array(target)
    floor_pixels = np.asarray(floor)
    revised = np.array(target)
    for y in range(RUG_TOP - 3, SPLIT):
        revised[y, 48:107] = floor_pixels[y, 48:107]
        original_end = min(753, round(709 + (y - RUG_TOP) * .158) + 5)
        table = round(np.interp(y, [246, 258, 280, 304, 368], [730, 730, 734, 743, 749]))
        end = min(original_end, table) if 246 <= y <= 368 else original_end
        revised[y, 690:end] = floor_pixels[y, 690:end]
        if 246 <= y <= 368:
            revised[y, table:753] = existing[y, table:753]
    revised[SPLIT:SPLIT + 20, 48:754] = floor_pixels[SPLIT:SPLIT + 20, 48:754]
    target.paste(Image.fromarray(revised))

    # Take the two woven borders from the original art and register each to
    # the same x interval for the whole length of the room.
    left, right = RUG_SIDES
    rug_x, rug_end = RUG_FIELD
    start = RUG_TOP + HEM
    field_rows = RUG_BASE - HEM - start
    fabric = rug_weave(source, rug_end - rug_x, HEIGHT)
    for x0, x1 in ((left[1], 107), (690, right[0])):
        target.paste(fabric.crop((x0 - rug_x, 0, x1 - rug_x, field_rows)), (x0, start))
    target.paste(fabric.crop((0, 0, rug_end - rug_x, RUG_BASE - HEM - SPLIT)), (rug_x, SPLIT))

    left_source = np.asarray(source.crop((50, 374, 76, 398)))
    right_source = np.asarray(source.crop((733, 374, 743, 398)))
    rows = (np.arange(field_rows) + start - (SPLIT - 24)) % 24
    for span, pattern in zip(RUG_SIDES, (left_source, right_source), strict=True):
        target.paste(Image.fromarray(pattern[rows]), (span[0], start))

    # Both ends are closed by original horizontal embroidery at its native
    # resolution. The center crop contains no furniture or vertical border.
    span = right[1] - left[0]
    for y, donor_y in ((RUG_TOP, 142), (RUG_BASE - HEM, 405)):
        original = np.asarray(source.crop((116, donor_y, 668, donor_y + HEM)))
        target.paste(Image.fromarray(original[:, np.arange(span) % original.shape[1]]), (left[0], y))
    # The fabric reference stays authentic and does not inherit a new swatch.
    from prep import RUG_SWATCH

    place(target, source, RUG_SWATCH)


def staged_props(sheet):
    """Extract native-alpha sprites and register their feet above the bottom of the room."""
    midpoint = sheet.width // 2
    for name, side, cell, center, maximum in (
        ("monstera", "left", (0, 0, midpoint, sheet.height), 854, (91, 105)),
        ("flowers", "right", (midpoint, 0, sheet.width, sheet.height), 100, (93, 106)),
    ):
        source = sheet.crop(cell).convert("RGBA")
        alpha = source.getchannel("A")
        mask = alpha.point(lambda value: 255 if value >= 100 else 0)
        if mask.getbbox() is None or mask.getbbox() == (0, 0, *source.size):
            raise ValueError(f"{name} needs a transparent background")
        source.putalpha(mask)
        source = source.crop(mask.getbbox())
        factor = min(maximum[0] / source.width, maximum[1] / source.height)
        size = tuple(round(side * factor) for side in source.size)
        sprite = source.convert("RGBa").resize(size, Image.Resampling.BOX).convert("RGBA")
        matte = sprite.getchannel("A").point(lambda value: 255 if value >= 112 else 0)
        tile = sprite.convert("RGB").quantize(colors=32, dither=Image.Dither.NONE).convert("RGBA")
        tile.putalpha(matte)
        yield name, side, tile, (center - tile.width // 2, 525 - tile.height)


def contact_shadow(backdrop, sprite, anchor, theme, opacity=46):
    x, y = anchor
    solid = np.asarray(sprite.getchannel("A")) > 0
    supports = np.any(solid[-max(7, sprite.height // 8):], axis=0)
    ends = np.flatnonzero(np.diff(np.pad(supports.astype(np.int8), 1)))
    for left, right in zip(ends[::2], ends[1::2], strict=True):
        if right - left < 4:
            continue
        feet = np.where(solid[:, left:right], np.arange(sprite.height)[:, None], -1).max(axis=0)
        cx, bottom = x + (left + right - 1) * .5, y + float(np.median(feet))
        radius = max(4.0, (right - left) * .58)
        x0, y0 = int(cx - radius - 1), int(bottom - 4)
        gx, gy = np.meshgrid(np.arange(x0, int(cx + radius + 2)), np.arange(y0, int(bottom + 5)))
        strength = np.clip(1 - ((gx - cx) / radius) ** 2 - ((gy - bottom) / 3.0) ** 2, 0, 1)
        shade = Image.new("RGBA", (gx.shape[1], gx.shape[0]), "#331e1a" if theme == "light" else "#161027")
        shade.putalpha(Image.fromarray(np.rint(strength * opacity).astype(np.uint8)))
        backdrop.alpha_composite(shade, (x0, y0))


def prop_record(name, side, sprite, anchor):
    mask = np.asarray(sprite.getchannel("A")) > 0
    packed = zlib.compress(np.packbits(mask.ravel()).tobytes())
    return {"name": name, "side": side, "frame": [anchor[0], anchor[1] - SPLIT, sprite.width, sprite.height],
            "alpha": base64.b64encode(packed).decode("ascii")}


def compose_edges(room, generated, side_atlas, prop_sheet):
    frames = room.sheet["rooms"][room.theme]
    top = atlas_crop(room.room_atlas, frames["top"])
    bottom = atlas_crop(room.room_atlas, frames["bottom"])
    old = room.shell(room.stage["layouts"]["8"])
    surface = wood_scene(top, bottom, 0, WIDTH, room.theme)
    donor = registered_edge_art(generated)
    bridge = right_return(donor, top, bottom, room.theme)
    shell = old.copy()
    for box in ((0, LEFT_WALL, 55, 540), (0, 380, 78, 438),
                (947, WINDOW_BODY, 960, 375), (901, 362, 960, 410)):
        place(shell, surface, box)
    for y in range(410, HEIGHT):
        right_start = round(np.interp(y, [410, 439, 454, 476, 492, 539], [884, 884, 897, 908, 911, 909]))
        place(shell, surface, (right_start, y, WIDTH, y + 1))
    left_wall = left_wall_art(donor)
    left_core = shell.copy()
    left_core.paste(left_wall.crop((24, 0, 79, LEFT_WALL)), (0, 0))
    place(shell, left_core, (0, 0, 55, LEFT_WALL))
    central_donor = donor.crop((GUIDE_MARGIN, 0, GUIDE_MARGIN + WIDTH, HEIGHT))
    blend_edge_patch(shell, central_donor, (904, 0, 960, WINDOW_BODY), "right")
    blend_edge_patch(shell, central_donor, (28, 439, 84, HEIGHT), "left")

    aligned_rug(shell, old, surface)
    for y in (213, 349):
        place(shell, old, (633, y - 2, 709, y + 22))
    quiet_interface(shell, (REMINDER,))
    # Preserve the host mat as one whole floor covering above the cut.
    mat = old.crop((781, 368, 917, 403)).resize((136, 25), Image.Resampling.NEAREST)
    place(shell, surface, (781, 368, 917, SPLIT + 8))
    shell.paste(mat, (781, 368))
    for left, right in ((0, RUG_SIDES[0][0]), (RUG_SIDES[1][1], WIDTH)):
        place(shell, surface, (left, SPLIT - LIP, right, SPLIT + LIP))
    shell.paste(bridge.crop((0, 0, JOIN_WIDTH, RIGHT_WALL)), (WIDTH - JOIN_WIDTH, 0))
    shell = protect_gold(shell.convert("RGB")).convert("RGBA")

    new_top = shell.crop((0, 0, WIDTH, SPLIT))
    new_bottom = shell.crop((0, SPLIT, WIDTH, HEIGHT))
    bands = {"top": new_top, "mid": room_mid(new_top, new_bottom, room.theme, aligned=True), "bottom": new_bottom,
             "hostRug": Image.new("RGBA", (HOST_RUG[2] - HOST_RUG[0], HOST_RUG[3] - HOST_RUG[1]))}

    wing_frames = room.sheet["roomSides"][room.theme]
    wings = {}
    for side, x in (("left", -WIDTH), ("right", WIDTH)):
        backdrop = wood_scene(new_top, new_bottom, x, WIDTH, room.theme)
        wing = atlas_crop(side_atlas, wing_frames[side]["top"]).convert("RGBA")
        backdrop.paste(wing.crop((0, 0, WIDTH, 318)), (0, 0))
        for row in range(318, 352):
            plank = backdrop.crop((0, row, WIDTH, row + 1))
            painted = wing.crop((0, row, WIDTH, row + 1))
            backdrop.paste(Image.blend(painted, plank, (row - 318) / 34), (0, row))
        wings[side] = backdrop
    wings["left"].paste(left_wall.crop((0, 0, 24, LEFT_WALL)), (WIDTH - 24, 0))
    right_donor = wings["right"].copy()
    right_donor.paste(donor.crop((1088, 0, 1136, WINDOW_BODY)), (0, 0))
    blend_edge_patch(wings["right"], right_donor, (0, 0, 48, WINDOW_BODY), "left")
    right_donor.paste(bridge.crop((JOIN_WIDTH, 0, bridge.width, RIGHT_WALL)), (0, 0))
    blend_edge_patch(wings["right"], right_donor, (0, 0, 26, RIGHT_WALL), "left")
    for side, x, wall in (("left", -WIDTH, LEFT_WALL), ("right", WIDTH, RIGHT_WALL)):
        backdrop = wings[side]
        floor = wood_scene(new_top, new_bottom, x, WIDTH, room.theme)
        # Connect the planks below the window returns in world coordinates.
        # The strip widens after the sill ends, so it does not cut its corner.
        for y in range(wall, 352):
            width = min(106, 18 + max(0, y - wall - 58))
            x0 = WIDTH - width if side == "left" else 0
            box = (x0, y, x0 + width, y + 1)
            gradient = np.rint(np.linspace(0, 255, width)).astype(np.uint8)
            if side == "right":
                gradient = gradient[::-1]
            backdrop.paste(floor.crop(box), box[:2], Image.fromarray(gradient[None, :]))
        upper = backdrop.crop((0, 0, WIDTH, 352))
        upper = upper.convert("RGB").quantize(colors=52, dither=Image.Dither.NONE).convert("RGBA")
        backdrop.paste(upper, (0, 0))
        if side == "right" and room.theme == "dark":
            # The old window render baked a dark rectangle into the planks.
            # Retain the skirting and let its small contact shade end at the
            # foot of the wall, above the common floor.
            for y in range(271, RIGHT_WALL):
                row = (0, y, WIDTH, y + 1)
                backdrop.paste(Image.blend(backdrop.crop(row), floor.crop(row), (y - 270) / 8), (0, y))
            place(backdrop, floor, (0, RIGHT_WALL, WIDTH, 352))
        x0 = WIDTH - JOIN_WIDTH if side == "left" else 0
        place(backdrop, floor, (x0, wall, x0 + JOIN_WIDTH, 352))
    wings["left"].paste(protect_gold(left_wall.crop((24 - JOIN_WIDTH, 0, 24, LEFT_WALL)).convert("RGB")), (WIDTH - JOIN_WIDTH, 0))
    wings["right"].paste(bridge.crop((JOIN_WIDTH, 0, JOIN_WIDTH * 2, RIGHT_WALL)), (0, 0))
    props = []
    for name, side, sprite, anchor in staged_props(prop_sheet):
        contact_shadow(wings[side], sprite, anchor, room.theme)
        wings[side].alpha_composite(sprite, anchor)
        props.append(prop_record(name, side, sprite, anchor))
    return bands, wings, props, bridge


def save_room_and_wings(output, room, bands, wings):
    theme = room.theme
    packing = room.sheet["rooms"][theme]
    for part, art in bands.items():
        frame = packing[part]
        room.room_atlas.paste(art, (frame["x"], frame["y"]))
    (output / f"room-{theme}.webp").write_bytes(webp(room.room_atlas))
    group = room.sheet["roomSides"][theme]
    draft = Image.new("RGB", (WIDTH * 2, 676))
    for side, x in (("left", 0), ("right", WIDTH)):
        wing = wings[side]
        floor = wood_scene(bands["top"], bands["bottom"], -WIDTH if side == "left" else WIDTH, WIDTH, theme)
        for part, first in (("top", 0), ("mid", SPLIT), ("bottom", SPLIT)):
            frame = group[side][part]
            cut = wing.crop((0, first, WIDTH, first + frame["h"]))
            if part == "mid":
                cut = floor.crop((0, SPLIT, WIDTH, SPLIT + frame["h"]))
            seam_col = WIDTH - 1 if side == "left" else 0
            inner = 0 if side == "left" else WIDTH - 1
            cut.paste(bands[part].crop((inner, 0, inner + 1, cut.height)), (seam_col, 0))
            draft.paste(cut, (x, frame["y"]))
    (output / group["atlas"]).write_bytes(webp(draft))
