"""Export image comparisons with layout geometry for visual review."""

import argparse
from pathlib import Path

import numpy as np
from PIL import Image, ImageDraw

from check import OUTPUT, occupied, read, rect
from prep import gradient


def draw_box(draw, box, color, factor):
    x, y, w, h = box
    draw.rectangle((x*factor,y*factor,(x+w)*factor-1,(y+h)*factor-1), outline=color, width=factor)


def calibrated(image, office):
    factor = 2
    canvas = image.resize((image.width*factor,image.height*factor), Image.Resampling.NEAREST)
    draw = ImageDraw.Draw(canvas)
    stage = office["stage"]
    dom, protected = occupied(stage)
    for box in dom.values():
        draw_box(draw, box, "#63DAED", factor)
    for box in protected.values():
        draw_box(draw, box, "#EEA8D8", factor)
    for no, (desk, objects) in enumerate(zip(stage["members"]["desks"],stage["members"]["obstacles"],strict=True)):
        draw_box(draw, rect(desk), "#EFE88F", factor)
        for part in objects:
            draw_box(draw, rect(part), "#FB744F", factor)
        for polygon in office["occluders"][no]:
            coords = [(x*factor,y*factor) for x,y in polygon]
            draw.line([*coords,coords[0]],fill="#95EC85",width=factor)
    return canvas


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--reference", type=Path)
    parser.add_argument("--approved", type=Path)
    parser.add_argument("--plates", type=Path, default=OUTPUT)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    office = read(args.plates, "office.json")
    images = []
    for theme in ("light", "dark"):
        image = Image.open(args.plates / f"office-{theme}.webp").convert("RGB")
        images.append(image)
        calibrated(image,office).save(args.output / f"office-{theme}-calibration.png", optimize=True)
        if args.reference:
            baseline = Image.open(args.reference).resize(image.size,Image.Resampling.BOX)
            base = (gradient(baseline) >= 64).mean()
            actual = (gradient(image) >= 64).mean()
            print(f"{theme} full-canvas edge-density ratio {actual/base:.3f}")
    if args.reference and args.approved:
        width, height = images[0].size
        reference_images = [Image.open(p).convert("RGB").resize((width,height),Image.Resampling.BOX)
                            for p in (args.reference,args.approved)]
        canvas = Image.new("RGB",(width*4,height))
        for column, image in enumerate(reference_images+images):
            canvas.paste(image,(column*width,0))
        canvas.save(args.output / "compare.png",optimize=True)


if __name__ == "__main__":
    main()
