"""Prepare aligned office plates from registered source images."""

import argparse
import hashlib
import io
import json
from pathlib import Path

import numpy as np
from PIL import Image, ImageFilter

from check import OUTPUT, SOURCE, digest
from layout_rooms import BAND_FG, ROOM, RUG_FIELD, RUG_JOIN_HEIGHTS, SLOTS, migrate, slot

STAGE_SIZE = (960, 540)
HOST_RUG = (786, 398, 914, 403)
RUG_SIDES = ((50, 76), (718, 728))
RUG_SWATCH = (63, 345, 75, 393)
TOP_WOOD = (107, 262, 690, 398)
BOTTOM_WOOD = (310, 36, 642, 136)
WOOD_COLORS = {"light": 12, "dark": 12}
WOOD_GAIN = {"light": 40, "dark": 62}


def write(path, value):
    path.write_text(json.dumps(value, ensure_ascii=False, indent=1, sort_keys=True) + "\n")


def sobel(image):
    values = np.asarray(image.convert("L"), dtype=np.float32)
    p = np.pad(values, 1, mode="edge")
    dx = (p[:-2, 2:] - p[:-2, :-2]) + 2 * (p[1:-1, 2:] - p[1:-1, :-2]) + (p[2:, 2:] - p[2:, :-2])
    dy = (p[2:, :-2] - p[:-2, :-2]) + 2 * (p[2:, 1:-1] - p[:-2, 1:-1]) + (p[2:, 2:] - p[:-2, 2:])
    return dx, dy


def gradient(image):
    return np.hypot(*sobel(image))


def correlation(first, second):
    a = first - first.mean()
    b = second - second.mean()
    denominator = np.linalg.norm(a) * np.linalg.norm(b)
    return float((a * b).sum() / denominator) if denominator else 0.0


def aligned(light, dark, limit=16):
    if light.size != dark.size:
        raise ValueError(f"expected matching source sizes, got {light.size} and {dark.size}")
    first, second = gradient(light), gradient(dark)
    a = np.fft.rfft2(first - first.mean())
    b = np.fft.rfft2(second - second.mean())
    scores = np.fft.irfft2(a * b.conjugate(), s=first.shape, axes=(0, 1))
    dx, dy = max(((x,y) for y in range(-limit, limit+1) for x in range(-limit, limit+1)),
                 key=lambda offset: scores[offset[1],offset[0]])
    w, h = light.size
    crop_light = (max(0, dx), max(0, dy), min(w, w+dx), min(h, h+dy))
    crop_dark = tuple(v - (dx if i % 2 == 0 else dy) for i, v in enumerate(crop_light))
    light, dark = light.crop(crop_light), dark.crop(crop_dark)
    return light, dark, {"darkTranslation": [dx,dy], "lightCrop": crop_light, "darkCrop": crop_dark,
                         "rawEdgeCorrelation": correlation(gradient(light), gradient(dark))}


def gold_pixels(hsv):
    h, s, v = np.moveaxis(hsv.astype(np.float32), -1, 0)
    return (h * (360/255) >= 40) & (h * (360/255) <= 55) & (s >= 0.55*255) & (v >= 0.85*255)


def protect_gold(image):
    hsv = np.array(image.convert("HSV"))
    mask = gold_pixels(hsv)
    if not np.any(mask):
        return image
    hsv[:, :, 1][mask] = 127
    adjusted = Image.frombytes("HSV", image.size, hsv.tobytes()).convert("RGB")
    return Image.composite(adjusted, image, Image.fromarray(mask))


def webp(image):
    storage = io.BytesIO()
    image.save(storage, format="WEBP", lossless=True, method=6)
    return storage.getvalue()


def changed_pixels(first, second):
    from sprites import lab

    return np.linalg.norm(lab(first.convert("RGB")) - lab(second.convert("RGB")), axis=-1) > 6


def pod_boxes():
    def boundary(i):
        # The vase ends at x=242, before the second front seat begins.
        return slot(i)["x"] - (3 if i == 5 else 6)

    boxes = []
    for i in range(len(SLOTS)):
        seat = slot(i)
        x, y = seat["x"], seat["y"]
        width = SLOTS[i][1]
        left = (80 if i < 4 else 76) if i % 4 == 0 else boundary(i)
        right = boundary(i + 1) if i % 4 != 3 else x + width + 8
        boxes.append((left, y - (60 if i < 4 else 66), right, y + (70 if i < 4 else 76)))
    return boxes


def extract(first, second, box):
    """Keep only changes above the cutoff and retain exact reconstruction for the rest."""
    original = first.crop(box)
    fill = second.crop(box)
    mask = Image.fromarray(changed_pixels(original, fill)).convert("L")
    layer = original.copy()
    layer.putalpha(mask)
    return layer, Image.composite(fill, original, mask)


def cut_band_fg(approved, uncovered):
    plate = approved.copy()
    pieces = {}
    for part, (x, y, w, h) in BAND_FG:
        box = (x, y, x + w, y + h)
        pieces[part], replacement = extract(approved, uncovered, box)
        plate.paste(replacement, (x, y))
    return plate, pieces


def cut_pods(plate, empty):
    shell = plate.copy()
    pieces = {}
    for i, box in enumerate(pod_boxes()):
        parts, replacement = extract(plate, empty, box)
        pieces[slot(i)["pod"]] = parts
        shell.paste(replacement, box[:2])
    return shell, pieces


def pod_layers(pods, definitions):
    """Separate the furniture from the ground before ordering occupied seats and walkers."""
    from PIL import ImageDraw

    layers = {}
    for key, art in pods.items():
        pod = definitions[key]
        x, y = pod["origin"]["x"], pod["origin"]["y"]
        width = pod["floor"][2]
        furniture = Image.new("L", art.size)
        draw = ImageDraw.Draw(furniture)
        for polygon in pod["occluder"]:
            draw.polygon([(px - x, py - y) for px, py in polygon], fill=255)
        for box in pod["obstacles"]:
            left, top = box["x"] - x, box["y"] - y
            draw.rectangle((left, top, left + box["w"] - 1, top + box["h"] - 1), fill=255)
        # Chair back and arms sit inside the clear space between lamp and desk edge.
        draw.rounded_rectangle((31 - x, -44 - y, width - 21 - x, -y), radius=17, fill=255)
        occupied = np.asarray(furniture, dtype=bool)
        alpha = np.asarray(art.getchannel("A"))
        for layer, mask in (("ground", ~occupied), ("unit", occupied)):
            part = art.copy()
            part.putalpha(Image.fromarray(np.where(mask, alpha, 0).astype(np.uint8)))
            layers[f"{key}.{layer}"] = part
    return layers


def plank_field(top, bottom, left, width, theme):
    """Continue the same plank courses in stage coordinates, at native scale."""
    wood = np.asarray(top.crop(TOP_WOOD).convert("RGB"), dtype=np.int16)
    front = np.asarray(bottom.crop(BOTTOM_WOOD).convert("RGB"))
    # The front floor is lit by the desk lamps. Use its tone to calibrate the
    # middle of the room, without changing the grain or the size of the planks.
    correction = (np.median(front, axis=(0, 1)) - np.median(wood, axis=(0, 1))) * .64
    field = wood + correction
    for row in range(5):
        join = (field[row] + field[-1 - row]) * .5
        weight = 1 - row / 5
        field[row] += (join - field[row]) * weight
        field[-1 - row] += (join - field[-1 - row]) * weight
    raster = Image.fromarray(np.rint(field).clip(0, 255).astype(np.uint8))
    # A small common gain compensates for palette reduction. It applies to
    # every plank, including both wings, so no band has its own sharpness.
    raster = raster.filter(ImageFilter.UnsharpMask(radius=1, percent=WOOD_GAIN[theme], threshold=2))
    planks = np.asarray(raster.quantize(colors=WOOD_COLORS[theme], dither=Image.Dither.NONE).convert("RGB"))
    columns = (np.arange(left, left + width) + 92) % planks.shape[1]
    return planks[:, columns]


def rug_weave(top, width, height):
    """Quilt the original rug field at its native pixel density."""
    weave = np.asarray(top.crop(RUG_SWATCH).convert("RGB"))
    repeat_h, repeat_w = weave.shape[:2]
    rows = np.arange(height) % (repeat_h - 3)
    # The crop is a narrow strip next to the embroidered edge. Offset each
    # column group through the weave so the same knots do not form tile rows.
    tile = np.empty((height, width, 3), dtype=np.uint8)
    for x in range(0, width, repeat_w - 2):
        band = min(repeat_w - 2, width - x)
        pattern = weave[(rows + (x * 13) % repeat_h) % repeat_h]
        tile[:, x:x + band] = pattern[:, :band]
        if x:
            tile[:, x - 1] = (tile[:, x - 1].astype(int) + pattern[:, 0]) // 2
    return Image.fromarray(tile)


def rug_joins(top):
    width = RUG_FIELD[1] - RUG_FIELD[0]
    height = ROOM["mid"]["h"]
    before, after = RUG_JOIN_HEIGHTS
    fabric = rug_weave(top, width, height + after)
    return (fabric.crop((0, height - before, width, height)).convert("RGBA"),
            fabric.crop((0, height - 1, width, height - 1 + after)).convert("RGBA"))


def room_mid(top, bottom, theme, aligned=False):
    """Continue the original wood aisles, woven rug, and embroidered edges."""
    width, height = top.size
    pitch = ROOM["mid"]["h"]
    rug_x, rug_right = RUG_FIELD
    fill = Image.fromarray(plank_field(top, bottom, 0, width, theme)).convert("RGBA")
    fill.paste(rug_weave(top, rug_right - rug_x, pitch), (rug_x, 0))
    for x, right in RUG_SIDES:
        pattern = np.asarray(top.crop((x, height - 24, right, height)))
        rows = np.arange(pitch) % len(pattern)
        stripe = Image.fromarray(pattern[rows])
        if aligned:
            edge = top.crop((x, height - 1, right, height))
            stripe.paste(edge, (0, 0))
            stripe.paste(edge, (0, pitch - 1))
        else:
            edge = Image.blend(top.crop((x, height - 1, right, height)), bottom.crop((x, 0, right, 1)), .5)
            for row in range(8):
                for y in (row, pitch - row - 1):
                    stripe.paste(Image.blend(edge, stripe.crop((0, y, stripe.width, y + 1)), row / 8), (0, y))
        fill.paste(stripe, (x, 0))
    return fill


def split_room(shell, theme):
    width, height = shell.size
    top = ROOM["top"]["h"]
    x, y, right, bottom = HOST_RUG
    floor = shell.copy()
    floor.paste(shell.crop((x, bottom, right, bottom + bottom - y)), HOST_RUG[:2])
    rug, replacement = extract(shell, floor, HOST_RUG)
    shell.paste(replacement, HOST_RUG[:2])
    top_band = shell.crop((0, 0, width, top))
    bottom_band = shell.crop((0, top, width, height))
    return {"top": top_band, "mid": room_mid(top_band, bottom_band, theme), "bottom": bottom_band, "hostRug": rug}


def pack_vertical(pieces, path):
    atlas = Image.new("RGBA", (max(image.width for image in pieces.values()),
                               sum(image.height for image in pieces.values())))
    frames = {}
    y = 0
    for key, image in pieces.items():
        atlas.paste(image, (0, y))
        frames[key] = {"x": 0, "y": y, "w": image.width, "h": image.height}
        y += image.height
    path.write_bytes(webp(atlas))
    return frames, {"width": atlas.width, "height": atlas.height}


def atlas_crop(image, bounds):
    x, y = bounds["x"], bounds["y"]
    return image.crop((x, y, x + bounds["w"], y + bounds["h"]))


class RoomArt:
    def __init__(self, folder, theme):
        self.office = json.loads((folder / "office.json").read_text())
        self.stage = self.office["stage"]
        self.sheet = json.loads((folder / "sheet.json").read_text())
        self.theme = theme
        suffix = "" if theme == "light" else "-dark"
        self.room_atlas = Image.open(folder / f"room-{theme}.webp").convert("RGBA")
        self.pod_atlas = Image.open(folder / f"pods{suffix}.webp").convert("RGBA")
        self.foreground_atlas = Image.open(folder / f"band-fg{suffix}.webp").convert("RGBA")
        self.decor_atlas = None
        if self.sheet.get("decor", {}).get(theme):
            self.decor_atlas = Image.open(folder / f"decor{suffix}.webp").convert("RGBA")

    def shell(self, layout):
        frames = self.sheet["rooms"][self.theme]
        image = Image.new("RGBA", (960, layout["height"]))
        y = 0
        for part in ("top", *["mid"] * layout["mid"], "bottom"):
            image.paste(atlas_crop(self.room_atlas, frames[part]), (0, y))
            y += frames[part]["h"]
        rug = frames["hostRug"]
        image.alpha_composite(atlas_crop(self.room_atlas, rug), (rug["stageX"], rug["stageY"]))
        return image

    def pod(self, seat, layer):
        key = seat["pod"]
        origin = self.stage["pods"][key]["origin"]
        bounds = self.sheet["pods"][self.theme][key][layer]
        return atlas_crop(self.pod_atlas, bounds), (seat["x"] + origin["x"], seat["y"] + origin["y"])

    def foreground(self, image, layout):
        for item in self.stage["bandFg"]:
            bounds = self.sheet["bandFg"][self.theme][item["part"]]
            image.alpha_composite(atlas_crop(self.foreground_atlas, bounds), (item["x"], item["y"] + layout["dy"]))

    def decorate(self, image, layout, part=None):
        if self.decor_atlas is None:
            return
        frames = self.sheet["decor"][self.theme]
        for anchor in layout["decor"]:
            if part is None or anchor["part"] == part:
                frame = frames[anchor["part"]][anchor["variant"]]
                image.alpha_composite(atlas_crop(self.decor_atlas, frame), (anchor["x"], anchor["y"]))

    def empty_desks(self, d, foreground=True, decor=False):
        current = self.stage["layouts"][str(d)]
        image = self.shell(current)
        if decor:
            self.decorate(image, current)
        for layer in ("ground", "unit"):
            for seat in current["seats"]:
                image.alpha_composite(*self.pod(seat, layer))
        if foreground:
            self.foreground(image, current)
        return image


def prepare_rooms(baseline, raw, output, source_layout):
    from copy import deepcopy

    office, seats = migrate(json.loads((baseline / "office.json").read_text()), pod_boxes())
    sheet = json.loads((baseline / "sheet.json").read_text())
    atlases = sheet["atlases"]
    approved8 = {"seats": seats}
    groups = {"rooms": "room", "pods": "pods", "bandFg": "band-fg"}
    sheet.update({key: {} for key in (*groups, "decor")})
    output.mkdir(parents=True, exist_ok=True)
    for theme in ("light", "dark"):
        old_name = f"office-{theme}.webp"
        del atlases[old_name]
        approved = Image.open(baseline / old_name).convert("RGBA")
        approved8[theme] = {"width": approved.width, "height": approved.height,
                            "sha256": hashlib.sha256(approved.tobytes()).hexdigest(),
                            "upperSha256": hashlib.sha256(approved.crop((0, 0, 960, 384)).tobytes()).hexdigest()}
        inputs = {key: Image.open(raw / f"{key}-{theme}.png").convert("RGBA")
                  for key in ("empty", "uncovered")}
        if inputs["empty"].size != approved.size or inputs["uncovered"].size != approved.size:
            raise ValueError(f"{theme}: input plates must be registered to the approved stage")
        plate, foreground = cut_band_fg(approved, inputs["uncovered"])
        shell, pods = cut_pods(plate, inputs["empty"])
        pieces = {"rooms": split_room(shell, theme),
                  "pods": pod_layers(pods, office["stage"]["pods"]), "bandFg": foreground}
        for key, kind in groups.items():
            suffix = f"-{theme}" if key == "rooms" or theme == "dark" else ""
            name = f"{kind}{suffix}.webp"
            frames, dimensions = pack_vertical(pieces[key], output / name)
            if key == "rooms":
                frames["hostRug"].update(stageX=HOST_RUG[0], stageY=HOST_RUG[1])
            sheet[key][theme] = ({pod: {layer: frames[f"{pod}.{layer}"] for layer in ("ground", "unit")}
                                  for pod in pods} if key == "pods" else frames)
            atlases[name] = dimensions
    source = deepcopy(source_layout)
    source.pop("occluders", None)
    source.update(office)
    source.update(sheet)
    write(output / "office.json", office)
    write(output / "sheet.json", sheet)
    return source, approved8


def quiet_interface(image, zones):
    """Reduce high-frequency contrast within the registered text bounds."""
    for x,y,w,h in zones:
        bleed = 5
        x0,y0,x1,y1 = max(0,x-bleed),max(0,y-bleed),min(image.width,x+w+bleed),min(image.height,y+h+bleed)
        original = image.crop((x0,y0,x1,y1))
        detail = original.resize((max(1,original.width//12),max(1,original.height//12)),Image.Resampling.BOX)
        low = detail.resize(original.size,Image.Resampling.BILINEAR)
        neutral = detail.resize((1,1),Image.Resampling.BOX).resize(original.size,Image.Resampling.NEAREST)
        low = Image.blend(low,neutral,.33)
        xx,yy = np.meshgrid(np.arange(x0,x1),np.arange(y0,y1))
        distance = np.maximum.reduce((x-xx,y-yy,xx-(x+w-1),yy-(y+h-1),np.zeros_like(xx)))
        strength = np.uint8(np.rint(227*np.clip(1-distance/(bleed+1),0,1)))
        image.paste(Image.composite(low,original,Image.fromarray(strength)),(x0,y0))
    return image


def encode_plate(source, zones):
    image = source.resize(STAGE_SIZE, Image.Resampling.BOX)
    image = protect_gold(quiet_interface(image,zones))
    full = webp(image)
    if len(full) <= 480_000:
        return full, {"fullBytes": len(full), "quantized": False}
    indexed = image.quantize(colors=256, method=Image.Quantize.MEDIANCUT, dither=Image.Dither.NONE)
    encoded = webp(protect_gold(indexed.convert("RGB")))
    return encoded, {"fullBytes": len(full), "quantized": True}


def composite_detail(base, source, box, feather):
    """Composite an aligned generated detail with a soft image boundary."""
    if base.size != source.size:
        raise ValueError("detail and plate must have the same dimensions")
    crop = source.crop(box)
    x,y = np.meshgrid(np.arange(crop.width),np.arange(crop.height))
    distance = np.minimum.reduce((x,y,crop.width-1-x,crop.height-1-y))
    alpha = Image.fromarray(np.uint8(np.rint(255*np.clip(distance/feather,0,1))))
    base.paste(crop,box[:2],alpha)
    return base


def prepare(light_path, dark_path, output, zones=(), details=()):
    light = Image.open(light_path).convert("RGB")
    dark = Image.open(dark_path).convert("RGB")
    for source, box, feather in details:
        dark = composite_detail(dark,Image.open(source).convert("RGB"),box,feather)
    light, dark, metadata = aligned(light,dark)
    output.mkdir(parents=True, exist_ok=True)
    for key, image in (("light",light), ("dark",dark)):
        pixels, result = encode_plate(image,zones)
        (output / f"office-{key}.webp").write_bytes(pixels)
        metadata[key] = result | {"width": image.width, "height": image.height, "encodedBytes": len(pixels)}
    return metadata


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("raw", type=Path)
    parser.add_argument("--output", type=Path, default=OUTPUT)
    parser.add_argument("--sprites", type=Path)
    args = parser.parse_args()
    spec = json.loads((SOURCE / "prep.json").read_text())
    inputs = {}
    for key, info in spec["sources"].items():
        path = args.raw / info["file"]
        if digest(path) != info["sha256"]:
            raise ValueError(f"{info['file']} checksum differs")
        inputs[key] = path
    details = [(inputs[patch["source"]],patch["box"],patch["feather"])
               for patch in spec.get("darkDetails",[])]
    result = prepare(inputs["light"],inputs["dark"],args.output,spec.get("quietBoxes",[]),details)
    if json.dumps(result, sort_keys=True) != json.dumps(spec["alignment"], sort_keys=True):
        raise ValueError("source alignment or encoding differs")
    print(json.dumps(result, indent=2))
    if args.sprites:
        from check import read
        from sprites import prepare_sprites
        prepare_sprites(args.sprites,args.output,read(OUTPUT,"sheet.json"),spec)


if __name__ == "__main__":
    main()
