"""Pack the room extensions, desktop condition card and speech-bubble parts."""

import argparse
from pathlib import Path

import numpy as np
from PIL import Image, ImageFilter, ImageOps

from cast import grid_cell
from check import OUTPUT, SOURCE, contrast, digest, read
from prep import RoomArt, atlas_crop, gold_pixels, pack_vertical, plank_field, webp
from sprite_audit import night_walk_frame
from sprites import finalize, lab, premultiplied, prop_cell

THEMES = ("light", "dark")
BANDS = ("top", "mid", "bottom")
SIDES = ("left", "right")
TAILS = ("down", "left", "up", "right")
OPPOSITE = dict(zip(TAILS, ("up", "right", "down", "left"), strict=True))
WIDTH = 960
PAINTED_WIDTH = 1120
REFERENCE_EDGE = 288
FRAME = (36, 28)
INSET = 7
CARD = (42, 30)
PAPER = {
    "light": {"outline": "#684332", "rim": "#d6ad82", "paper": "#f5e1c4", "text": "#38251f", "outside": "#684e40"},
    "dark": {"outline": "#271b25", "rim": "#896554", "paper": "#563e3c", "text": "#fff0db", "outside": "#2d2532"},
}


def rgb(color):
    return np.array([int(color[i:i + 2], 16) for i in (1, 3, 5)])


def swatches(image, count):
    return image.quantize(colors=count).getpalette()[:count * 3]


def indexed(image, colors):
    palette = Image.new("P", (1, 1))
    # Pad using an existing swatch so the unused entries add no new colors.
    palette.putpalette(colors + colors[:3] * (256 - len(colors) // 3))
    return image.quantize(palette=palette, dither=Image.Dither.NONE).convert("RGB")


def outpaint_band_image(rendered, stage, side, top_band, bottom_band, theme):
    top = top_band.height
    height = stage.height
    aligned = rendered.convert("RGB").resize((PAINTED_WIDTH + REFERENCE_EDGE, height), Image.Resampling.BOX)
    left = side == "left"
    first = PAINTED_WIDTH - WIDTH if left else REFERENCE_EDGE
    painted = aligned.crop((first, 0, first + WIDTH, height))
    art = np.asarray(painted, dtype=np.float32)
    original = np.asarray(stage, dtype=np.float32)
    seam, source_x = (WIDTH - 1, 0) if left else (0, stage.width - 1)
    start_x = -WIDTH if left else stage.width
    planks = plank_field(top_band, bottom_band, start_x, WIDTH, theme)
    ground = planks[(np.arange(height) - top) % len(planks)].astype(np.float32)
    # Keep the artist's sill, window light and upper props. Below that, a
    # single world-space plank field continues through the room and wings.
    apron = 228 if left else 282
    split = 352
    weight = np.clip((np.arange(height) - apron) / (split - apron), 0, 1)[:, None, None]
    art = art * (1 - weight) + ground * weight
    # Register the hand-drawn upper rim to the approved furniture and window.
    edge = original[:, source_x]
    delta = np.clip(edge - art[:, seam], -38, 38)
    seam_columns = np.arange(seam, seam + (-12 if left else 12), -1 if left else 1)
    art[:318, seam_columns] += delta[:318, None, :] * np.linspace(1, 0, len(seam_columns))[None, :, None]
    raster = Image.fromarray(np.rint(art).clip(0, 255).astype(np.uint8))
    upper = raster.crop((0, 0, WIDTH, split))
    lower = raster.crop((0, split, WIDTH, height))
    result = Image.new("RGB", raster.size)
    wood_colors = np.unique(planks.reshape(-1, 3), axis=0).ravel().tolist()
    result.paste(indexed(upper, swatches(stage, 28) + swatches(upper, 28) + wood_colors), (0, 0))
    result.paste(lower, (0, split))
    result.paste(stage.crop((source_x, 0, source_x + 1, height)), (seam, 0))
    return result


def room_extensions(room, rendered):
    layout = room.stage["layouts"]["12"]
    plate = room.shell(layout).convert("RGB")
    heights = [room.stage["room"][part]["h"] for part in BANDS]
    frames = room.sheet["rooms"][room.theme]
    top_band, bottom_band = (atlas_crop(room.room_atlas, frames[part]) for part in ("top", "bottom"))
    atlas = Image.new("RGB", (WIDTH * 2, plate.height))
    frames = {}
    for i, side in enumerate(SIDES):
        x, y = i * WIDTH, 0
        atlas.paste(outpaint_band_image(rendered[side], plate, side, top_band, bottom_band, room.theme), (x, y))
        frames[side] = {}
        for part, height in zip(BANDS, heights, strict=True):
            frames[side][part] = {"x": x, "y": y, "w": WIDTH, "h": height}
            y += height
    return atlas, frames


def cell(image, name, i, grid):
    return grid_cell(image, {"source": name, "cell": i, "grid": grid, "trimSubject": True})


def reduced_mask(source, dimensions):
    crop = source.crop(source.getbbox())
    return np.asarray(finalize(premultiplied(crop, dimensions), snap=False).getchannel("A")) > 0


def stepped_frame(alpha):
    left = alpha[:, alpha.shape[1] // 2].copy()
    top = alpha[alpha.shape[0] // 2, :].copy()
    result = alpha.copy()
    result[:, INSET:-INSET] = left[:, None]
    result[INSET:-INSET, :] = top[None, :]
    result[INSET:-INSET, INSET:-INSET] = True
    return result


def color_paper(alpha, color, open_top=False):
    mask = ImageOps.expand(Image.fromarray(alpha), border=2)
    outline = np.asarray(mask.filter(ImageFilter.MinFilter(3)))[2:-2, 2:-2]
    middle = np.asarray(mask.filter(ImageFilter.MinFilter(5)))[2:-2, 2:-2]
    bitmap = np.zeros((*alpha.shape, 4), dtype=np.uint8)
    bitmap[alpha] = [*rgb(color["outline"]), 255]
    bitmap[outline] = [*rgb(color["rim"]), 255]
    bitmap[middle] = [*rgb(color["paper"]), 255]
    if open_top:
        for row in range(2):
            solid = np.flatnonzero(alpha[row])
            if len(solid) > 2:
                bitmap[row, solid[1]:solid[-1]] = [*rgb(color["paper"]), 255]
    return Image.fromarray(bitmap)


def tip_point(image, side):
    alpha = np.asarray(image.getchannel("A")) > 0
    if side in ("down", "up"):
        y = image.height - 1 if side == "down" else 0
        points = np.flatnonzero(alpha[y])
        return [int(np.median(points)), y]
    x = image.width - 1 if side == "right" else 0
    points = np.flatnonzero(alpha[:, x])
    return [x, int(np.median(points))]


def criteria_card(sheet, spec):
    source = np.array(cell(sheet, "criteria", spec["criteriaCell"], (2, 2)))
    # The cream paper and warm wooden rim contain no violet. The magenta key can
    # still tint the shaded perimeter after extracting the main silhouette.
    source[source[:, :, 2].astype(int) > source[:, :, 1].astype(int) + 10] = 0
    return prop_cell(Image.fromarray(source), CARD, "criteriaCard")


def ui_parts(card_sheet, bubble_sheet, spec, palette, theme):
    card = criteria_card(card_sheet, spec)
    if theme == "dark":
        card = night_walk_frame(card, palette["nightGrade"])
    color = PAPER[theme]
    panel_source = cell(bubble_sheet, "bubble", 0, (2, 1))
    panel = color_paper(stepped_frame(reduced_mask(panel_source, FRAME)), color)
    tail_source = cell(bubble_sheet, "bubble", 1, (2, 1))
    alpha = reduced_mask(tail_source, (13, 8)).copy()
    tail = color_paper(alpha, color, open_top=True)
    rotations = dict(zip(TAILS, (None, Image.Transpose.ROTATE_270, Image.Transpose.ROTATE_180, Image.Transpose.ROTATE_90), strict=True))
    tails = {side: tail if rotation is None else tail.transpose(rotation) for side, rotation in rotations.items()}
    return {"criteria": card, "bubble": panel, **tails}


def load_inputs(root, spec):
    images = {}
    for name, entry in spec["sources"].items():
        path = root / entry["file"]
        if digest(path) != entry["sha256"]:
            raise ValueError(f"source checksum differs for {name}")
        with Image.open(path) as source:
            images[name] = source.copy()
    return images


def prepare_feedback(root, output, spec):
    images = load_inputs(root, spec)
    palette = read(output, "palette.json")
    atlases, room_sides, ui = {}, {}, {}
    for theme in THEMES:
        room = RoomArt(output, theme)
        color = PAPER[theme]
        sides_name = f"room-side-{theme}.webp"
        art, frames = room_extensions(room, {side: images[f"{side}-{theme}"] for side in SIDES})
        (output / sides_name).write_bytes(webp(art))
        atlases[sides_name] = {"width": art.width, "height": art.height}
        room_sides[theme] = {"atlas": sides_name, "outerFill": color["outside"], **frames}

        ui_name = f"scene-ui-{theme}.webp"
        parts = ui_parts(images["criteria"], images["bubble"], spec, palette, theme)
        frames, atlases[ui_name] = pack_vertical(parts, output / ui_name)
        tails = {}
        for side in TAILS:
            image = parts[side]
            tails[side] = {"frame": frames[side], "tip": tip_point(image, side),
                           "attach": tip_point(image, OPPOSITE[side])}
        ui[theme] = {"atlas": ui_name, "criteriaCard": {"frame": frames["criteria"], "contact": [21, 28]},
                     "bubble": {"frame": frames["bubble"], "slice": [INSET] * 4, "contentInsets": [9, 10, 9, 10],
                                "tailOverlap": 2, "text": color["text"], "paper": color["paper"], "tails": tails}}
    return {"atlases": atlases, "roomSides": room_sides, "sceneUI": ui}


def feedback_gate(output, sheet, rooms):
    measured = {}
    for theme in THEMES:
        room = rooms[theme]
        group = sheet["roomSides"][theme]
        with Image.open(output / group["atlas"]) as art:
            side_art = art.convert("RGB")
        sides = {}
        shells = {number: room.shell(layout).convert("RGB") for number, layout in room.stage["layouts"].items()}
        for side in SIDES:
            w = group[side]["top"]["w"]
            first, source_x = (w - 1, 0) if side == "left" else (0, room.stage["width"] - 1)
            bands = {part: np.asarray(atlas_crop(side_art, box)) for part, box in group[side].items()}
            differences = {}
            for number, shell in shells.items():
                growth = room.stage["layouts"][number]["mid"]
                ordered = np.concatenate([bands[part][:, first] for part in ("top", *["mid"] * growth, "bottom")])
                exact_edge = np.asarray(shell.crop((source_x, 0, source_x + 1, shell.height)))[:, 0]
                differences[number] = int(np.count_nonzero(np.any(ordered != exact_edge, axis=1)))
            joins = [(a, b, float(np.linalg.norm(lab(bands[a][-1]) - lab(bands[b][0]), axis=1).mean()))
                     for a, b in (("top", "mid"), ("mid", "mid"), ("mid", "bottom"), ("top", "bottom"))]
            sides[side] = {"passed": w >= WIDTH and not any(differences.values()) and all(delta <= 3 for _, _, delta in joins),
                           "edgeRowsDifferent": differences, "bandJoinsDeltaE": joins}
        widget = sheet["sceneUI"][theme]
        bubble = widget["bubble"]
        with Image.open(output / widget["atlas"]) as art:
            rgba = art.convert("RGBA")
        frame = np.asarray(atlas_crop(rgba, bubble["frame"]))
        paper = np.array([*rgb(bubble["paper"]), 255])
        center = bool(np.all(frame[INSET:-INSET, INSET:-INSET] == paper))
        top_bottom = np.concatenate((frame[:INSET], frame[-INSET:]))
        horizontal = bool(np.all(top_bottom[:, INSET:-INSET] == top_bottom[:, INSET:INSET + 1]))
        left_right = np.concatenate((frame[:, :INSET], frame[:, -INSET:]), axis=1)
        vertical = bool(np.all(left_right[INSET:-INSET] == left_right[INSET:INSET + 1]))
        readability = contrast(bubble["text"], bubble["paper"])
        tails = {}
        for direction, spec in bubble["tails"].items():
            tail = atlas_crop(rgba, spec["frame"])
            tails[direction] = (spec["tip"] == tip_point(tail, direction)
                                and spec["attach"] == tip_point(tail, OPPOSITE[direction])
                                and np.array_equal(tail.getpixel(tuple(spec["attach"])), paper)
                                and tail.getpixel(tuple(spec["tip"]))[3] == 255)
        card = atlas_crop(rgba, widget["criteriaCard"]["frame"])
        alpha = np.asarray(card.getchannel("A")) > 0
        gold = int((gold_pixels(np.asarray(card.convert("HSV"))) & alpha).sum())
        _, green, blue, _ = np.moveaxis(np.asarray(card, dtype=int), -1, 0)
        matte_fringe = int((alpha & (blue > green + 10)).sum())
        measured[theme] = {"passed": all(side["passed"] for side in sides.values()) and center and horizontal and vertical
                           and all(tails.values()) and readability >= 4.5 and bool(alpha.any()) and not gold and not matte_fringe,
                           "sides": sides, "paperContrast": readability, "stretchEdges": horizontal and vertical,
                           "paperUniform": center, "tails": tails, "cardOpaquePixels": int(alpha.sum()),
                           "cardReservedGold": gold, "cardMatteFringe": matte_fringe}
    return {"passed": all(value["passed"] for value in measured.values()), "themes": measured}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("raw", type=Path)
    parser.add_argument("--output", type=Path, default=OUTPUT)
    parser.add_argument("--parameters", type=Path, default=SOURCE)
    args = parser.parse_args()
    layout = read(args.parameters, "layout.json")
    config = read(args.parameters, "prep.json")
    result = prepare_feedback(args.raw, args.output, config["feedback1206"])
    if layout["roomSides"] != result["roomSides"] or layout["sceneUI"] != result["sceneUI"] or any(
        layout["atlases"].get(name) != size for name, size in result["atlases"].items()
    ):
        raise ValueError("packed feedback assets differ from the registered metadata")


if __name__ == "__main__":
    main()
