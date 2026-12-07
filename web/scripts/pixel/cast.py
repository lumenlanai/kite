"""Pack registered animal and decor cutouts into the office asset atlases."""

import argparse

import numpy as np
from PIL import Image, ImageDraw

from check import OUTPUT, SOURCE, read, rect
from prep import atlas_crop, pack_vertical, rug_joins, webp
from sprite_audit import night_walk_frame
from sprites import asset_sources, clamp_gold, cutout, finalize, lab, new_atlas, premultiplied, retain_outline, save_mask


def grid_cell(image, entry):
    columns, rows = entry["grid"]
    row, column = divmod(entry["cell"], columns)
    box = (column * image.width // columns, row * image.height // rows,
           (column + 1) * image.width // columns, (row + 1) * image.height // rows)
    body = cutout(image.crop(box), [255, 0, 255])
    if not body.getbbox():
        raise ValueError(f"{entry['source']}: empty cell {entry['cell']}")
    if entry.get("trimSubject"):
        mask = body.getchannel("A")
        points = np.argwhere(np.asarray(mask) > 0)
        center = (body.height / 2, body.width / 2)
        y, x = points[np.square(points - center).sum(axis=1).argmin()]
        ImageDraw.floodfill(mask, (int(x), int(y)), 127)
        body.putalpha(mask.point(lambda value: 255 if value == 127 else 0))
    return body


def registered_frame(source, entry, size):
    return fit_frame(grid_cell(source, entry), entry, size)


def fit_frame(source, entry, size):
    if "fit" in entry:
        source = source.crop(source.getbbox())
        scale = entry["fit"] / source.height
        if "maxWidth" in entry:
            scale = min(scale, entry["maxWidth"] / source.width)
        dims = tuple(round(side * scale) for side in source.size)
        center = .5
        if entry.get("faceCenter"):
            scan = np.asarray(source.getchannel("A"))[round(source.height * .33)] > 0
            columns = np.flatnonzero(scan)
            if len(columns):
                center = (columns[0] + columns[-1] + 1) / (2 * source.width)
        point = (round(size[0] / 2 - dims[0] * center) + entry.get("dx", 0), entry["bottom"] - dims[1])
        canvas = Image.new("RGBa", size)
        canvas.paste(premultiplied(source, dims), point)
        frame = retain_outline(finalize(canvas, snap=False), source, dims, point)
    else:
        dims = tuple(entry["size"])
        scaled = finalize(premultiplied(source, dims), snap=False)
        canvas = Image.new("RGBA", size)
        canvas.alpha_composite(scaled, (entry["x"], entry["bottom"] - scaled.getbbox()[3]))
        frame = canvas
    pixels = np.array(frame)
    red, green, blue, _ = np.moveaxis(pixels.astype(float), -1, 0)
    matte = (red > 160) & (blue > 160) & (green < 120) & (red > green * 1.55) & (blue > green * 1.55)
    color_key = np.linalg.norm(lab(pixels[:, :, :3]) - lab([255, 0, 255]), axis=2) < 25
    pixels[matte | color_key] = 0
    return finalize(Image.fromarray(pixels), snap=False)


def wardrobe_mask(frame, rules):
    hue, saturation, value = np.moveaxis(np.asarray(frame.convert("HSV")), -1, 0)
    solid = np.asarray(frame.getchannel("A")) == 255
    mask = np.zeros(solid.shape, dtype=np.uint8)
    for rule in rules:
        x, y, w, h = rule.get("box", (0, 0, *frame.size))
        area = np.s_[y:y+h, x:x+w]
        flags = np.zeros((h, w), dtype=bool)
        for low, high in rule.get("hues", [[0, 255]]):
            flags |= (hue[area] >= low) & (hue[area] <= high)
        flags &= solid[area] & (saturation[area] >= rule.get("sat", 0)) & (value[area] >= rule.get("value", 0))
        mask[area][flags] = rule["index"]
    return Image.fromarray(mask)


def tint_garment(frame, mask, gain):
    pixels = np.array(frame)
    clothing = np.asarray(mask) == 1
    pixels[clothing, :3] = np.clip(np.rint(pixels[clothing, :3] * gain), 0, 255).astype(np.uint8)
    return Image.fromarray(pixels)


def normalize_clothing(frame, mask, color):
    """Match the generated fabric to the approved costume while retaining its shading."""
    hsv = np.array(frame.convert("HSV"))
    garment = (np.asarray(mask) == 1) & (hsv[:, :, 1] >= 25) & (hsv[:, :, 2] >= 72)
    if not garment.any():
        return frame
    desired = tuple(Image.new("RGB", (1, 1), color).convert("HSV").getpixel((0, 0)))
    hsv[garment, 0] = desired[0]
    for channel in (1, 2):
        source = hsv[garment, channel].astype(float)
        hsv[garment, channel] = np.clip(np.rint(source - np.median(source) + desired[channel]), 0, 255)
    recolored = np.array(Image.frombytes("HSV", frame.size, hsv.tobytes()).convert("RGBA"))
    output = np.array(frame)
    output[garment, :3] = recolored[garment, :3]
    return Image.fromarray(output)


def normalize_fur(frame, mask, target):
    """Match the orange fox fur across source sheets while retaining facial detail."""
    hsv = np.array(frame.convert("HSV"))
    hue, sat, value = np.moveaxis(hsv, -1, 0)
    coat = (np.asarray(mask) == 0) & (hue >= 8) & (hue <= 32) & (sat >= 86) & (value >= 110)
    coat[87:] = False
    hue[coat] = np.rint(hue[coat] * .3 + target * .7).astype(np.uint8)
    recolored = np.asarray(Image.frombytes("HSV", frame.size, hsv.tobytes()).convert("RGB"))
    output = np.array(frame)
    output[coat, :3] = recolored[coat]
    return Image.fromarray(output)


def snap_palette(frame, reference, settings):
    """Use nearby, established pigment colors while retaining the new drawing."""
    pixels = np.array(frame)
    solid = pixels[:, :, 3] > 0
    colors, inverse = np.unique(pixels[solid, :3], axis=0, return_inverse=True)
    base = np.asarray(reference)
    approved, counts = np.unique(base[base[:, :, 3] > 0, :3], axis=0, return_counts=True)
    approved = approved[counts >= settings["minPixels"]]
    if not len(approved):
        raise ValueError("No approved colors for the action palette")
    current, target = lab(colors), lab(approved)
    limit = settings["distance"] ** 2
    for offset in range(0, len(colors), 256):
        region = slice(offset, offset + 256)
        distance = np.square(current[region, None, :] - target).sum(axis=2)
        nearest = distance.argmin(axis=1)
        accept = distance[np.arange(len(nearest)), nearest] <= limit
        colors[region][accept] = approved[nearest[accept]]
    pixels[solid, :3] = colors[inverse]
    return Image.fromarray(pixels)


def finish_frame(sources, entry, size, job):
    frame = registered_frame(sources[entry["source"]], entry, size)
    mask = wardrobe_mask(frame, entry["mask"])
    if "clothColor" in job:
        frame = normalize_clothing(frame, mask, job["clothColor"])
    if "furHue" in job:
        frame = normalize_fur(frame, mask, job["furHue"])
    return clamp_gold(tint_garment(frame, mask, job["garmentGain"])), mask


def prepare_cast(root, output, sheet, config, palette):
    sources = asset_sources(config["castSources"], root)
    avatars_path = output / "avatars.webp"
    with Image.open(avatars_path) as image:
        avatars = image.convert("RGBA")
    for animal, job in config["cast"].items():
        name = f"char-{animal}.webp"
        mask_name = f"char-{animal}-mask.png"
        body = new_atlas(sheet, name, "RGBA")
        costume = new_atlas(sheet, mask_name, "L")
        reference = None
        for state, source_frames in job["frames"].items():
            target = sheet["states"][animal][state]["frames"]
            for entry, box in zip(source_frames, target, strict=True):
                x, y, w, h = rect(box)
                frame, mask = finish_frame(sources, entry, (w, h), job)
                if "actionPalette" in entry:
                    if reference is None:
                        reference, _ = finish_frame(sources, job["frames"]["sit"][0], (128, 128), job)
                    frame = snap_palette(frame, reference, entry["actionPalette"])
                body.paste(frame, (x, y))
                costume.paste(mask, (x, y))
        (output / name).write_bytes(webp(body))
        save_mask(costume, output / mask_name)
        frame = atlas_crop(body, sheet["states"][animal]["sit"]["frames"][0])
        x, y, w, h = rect(sheet["avatars"][animal])
        portrait = frame.crop(tuple(job["avatarCrop"]))
        avatars.paste(finalize(premultiplied(portrait, (w, h)), snap=False), (x, y))
    avatars_path.write_bytes(webp(avatars))
    for theme in ("light", "dark"):
        pieces = {}
        suffix = "" if theme == "light" else "-dark"
        atlas_name = f"decor{suffix}.webp"
        for key, variants in config["decor"].items():
            for i, entry in enumerate(variants):
                bounds = sheet["decor"][theme][key][i]
                frame = registered_frame(sources[entry["source"]], entry, (bounds["w"], bounds["h"]))
                frame = clamp_gold(frame)
                if theme == "dark":
                    frame = night_walk_frame(frame, palette["nightGrade"])
                pieces[key, i] = frame
        if "decor.rugJoin" in sheet["decor"][theme]:
            with Image.open(output / f"room-{theme}.webp") as room:
                top = atlas_crop(room.convert("RGBA"), sheet["rooms"][theme]["top"])
            pieces.update({("decor.rugJoin", i): tile for i, tile in enumerate(rug_joins(top))})
        frames, size = pack_vertical(pieces, output / atlas_name)
        if size != sheet["atlases"][atlas_name] or any(
            frame != {k: sheet["decor"][theme][part][i][k] for k in frame}
            for (part, i), frame in frames.items()
        ):
            raise ValueError(f"{atlas_name}: registered positions differ from sheet")


def main():
    from pathlib import Path

    parser = argparse.ArgumentParser()
    parser.add_argument("raw", type=Path)
    parser.add_argument("--output", type=Path, default=OUTPUT)
    parser.add_argument("--parameters", type=Path, default=SOURCE)
    args = parser.parse_args()
    prepare_cast(args.raw, args.output, read(args.output, "sheet.json"),
                 read(args.parameters, "prep.json"), read(args.output, "palette.json"))


if __name__ == "__main__":
    main()
