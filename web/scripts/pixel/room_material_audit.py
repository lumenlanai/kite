"""Measure visible wood, the woven rug and plank registration at native scale."""

import numpy as np
from PIL import Image

from prep import BOTTOM_WOOD, RUG_FIELD, RUG_SWATCH, TOP_WOOD, atlas_crop, plank_field, sobel
from sprites import lab

AISLES = ((3, 12, 48, 124), (754, 12, 950, 124))
PROBE_WIDTH = 48


def surface(image):
    color = lab(image.convert("RGB")).mean(axis=(0, 1))
    dx, dy = (edge[1:-1, 1:-1] for edge in sobel(image))
    return color, float(np.hypot(dx, dy).mean()), float(np.abs(dx).mean() / max(np.abs(dy).mean(), .1))


def surface_delta(sample, reference, limits):
    color, energy, direction = sample
    expected, energy_base, direction_base = reference
    difference = float(np.linalg.norm(color - expected))
    energy_ratio = energy / energy_base
    direction_ratio = direction / direction_base
    de, energy_slack, direction_slack = limits
    return {"passed": difference <= de and 1 - energy_slack <= energy_ratio <= 1 + energy_slack
            and 1 - direction_slack <= direction_ratio <= 1 + direction_slack,
            "deltaE": difference, "energyRatio": energy_ratio, "directionRatio": direction_ratio}


def surface_summary(checks):
    failures = {label: score for label, score in checks.items() if not score["passed"]}
    return {"passed": not failures, "samples": len(checks),
            "maxDeltaE": max(score["deltaE"] for score in checks.values()),
            "minEnergyRatio": min(score["energyRatio"] for score in checks.values()),
            "maxEnergyRatio": max(score["energyRatio"] for score in checks.values()),
            "failures": failures}


def plank_profile(actual, expected):
    colors = lab(actual)
    target = lab(expected)
    # Retain the row coordinates when comparing each column. A matching
    # palette on planks with shifted joints still reports an error.
    delta = np.linalg.norm(colors - target, axis=-1).mean(axis=0)
    relief = np.abs(np.diff(colors[..., 0], axis=0) - np.diff(target[..., 0], axis=0)).mean(axis=0)
    return {"passed": bool(np.all(delta <= 2.0) and np.all(relief <= 1.0)),
            "columns": actual.shape[1], "worstColumnDeltaE": float(delta.max()),
            "worstColumnPlankError": float(relief.max())}


def material_gates(rooms, sheet, output):
    themes = {key: {} for key in ("FloorMaterial", "RugWeave", "WingPlanks")}
    for theme, room in rooms.items():
        group = sheet["roomSides"][theme]
        with Image.open(output / group["atlas"]) as art:
            atlas = art.convert("RGB")
        wings_by_band = {part: {side: np.asarray(atlas_crop(atlas, group[side][part]))
                                for side in ("left", "right")} for part in ("top", "mid", "bottom")}
        frames = room.sheet["rooms"][theme]
        top = atlas_crop(room.room_atlas, frames["top"])
        bottom = atlas_crop(room.room_atlas, frames["bottom"])
        with_floor = (surface(top.crop(TOP_WOOD)), surface(bottom.crop(BOTTOM_WOOD)))
        reference_rug = surface(top.crop(RUG_SWATCH))
        width = room.stage["width"]
        plank_samples = (plank_field(top, bottom, -PROBE_WIDTH - 1, PROBE_WIDTH, theme),
                         plank_field(top, bottom, width + 1, PROBE_WIDTH, theme))
        wood = plank_field(top, bottom, 0, width, theme)
        top_h = top.height
        pitch = room.stage["room"]["mid"]["h"]
        results = {key: {} for key in themes}
        for number, layout in room.stage["layouts"].items():
            shell = room.shell(layout)
            room.decorate(shell, layout, part="decor.rugJoin")
            shell_pixels = np.asarray(shell)[:, :, :3]
            end = top_h + layout["dy"]
            targets = [("top", 0, np.arange(352, top_h))]
            targets += [("mid", y, np.arange(8, pitch - 8)) for y in range(top_h, end, pitch)]
            targets.append(("bottom", end, np.arange(14, bottom.height - 8)))
            # Use native band rectangles for each repeated strip; use stage
            # coordinates only when reading the room half of a seam.
            seam_results = []
            floor_results = []
            for part, start, rows in targets:
                column_tests = {}
                for i, (side, wing) in enumerate(wings_by_band[part].items()):
                    wing_width = wing.shape[1]
                    x = wing_width - PROBE_WIDTH - 1 if i == 0 else 1
                    outer = wing[rows, x:x + PROBE_WIDTH]
                    ref = plank_samples[i][(start + rows - top_h) % pitch]
                    checks = {"wing": plank_profile(outer, ref)}
                    if part == "mid":
                        room_x = 0 if i == 0 else width - PROBE_WIDTH
                        inside = shell_pixels[start + rows, room_x:room_x + PROBE_WIDTH]
                        checks["room"] = plank_profile(inside, wood[rows, room_x:room_x + PROBE_WIDTH])
                    column_tests[side] = checks
                    # Probe the open plank lanes closest to the join. Wing
                    # decorations sit beyond these ground-only columns.
                    x = wing_width - 52 if i == 0 else 8
                    floor_results.append((f"{part}.{side}@{start}", surface(Image.fromarray(wing[rows, x:x + 44]))))
                seam_results.append({"band": part, "y": start, "sides": column_tests,
                                     "passed": all(c["passed"] for s in column_tests.values() for c in s.values())})

                if part == "mid":
                    for i, (x0, y0, x1, y1) in enumerate(AISLES):
                        floor_results.append((f"{part}.room{i}@{start}", surface(shell.crop((x0, start + y0, x1, start + y1)))))
            floor = {f"{label}/{name}": surface_delta(stats, ref, (10, .29, .34))
                     for label, stats in floor_results
                     for name, ref in zip(("top", "bottom"), with_floor, strict=True)}
            rug = {"approved": surface_delta(surface(shell.crop(RUG_SWATCH)), reference_rug, (5, .28, .36))}
            x0, x1 = RUG_FIELD
            if layout["mid"]:
                spans = [(y, min(y + 32, end)) for y in range(top_h, end, 32)]
                spans += [(top_h - 14, top_h), (end, end + 6)]
                for y0, y1 in spans:
                    for x in range(x0, x1 - 7, 80):
                        tile = shell.crop((x, y0, min(x + 80, x1), y1))
                        rug[f"{x}@{y0}"] = surface_delta(surface(tile), reference_rug, (5, .28, .36))
            results["FloorMaterial"][number] = surface_summary(floor)
            results["RugWeave"][number] = surface_summary(rug)
            results["WingPlanks"][number] = {"passed": all(s["passed"] for s in seam_results), "checks": seam_results}
        for key, result in results.items():
            themes[key][theme] = {"passed": all(s["passed"] for s in result.values()), "layouts": result}
    return {key: {"passed": all(t["passed"] for t in measurements.values()), "themes": measurements}
            for key, measurements in themes.items()}
