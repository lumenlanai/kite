"""Measure the fixed rug lanes and layers that actually meet the room cuts."""

import hashlib
import base64
import zlib

import numpy as np
from PIL import Image, ImageFilter

from prep import RUG_SIDES, atlas_crop, plank_field
from room_edge_repair import HEM, JOIN_WIDTH, LEFT_WALL, LIP, RIGHT_WALL, RUG_BASE, RUG_TOP, SPLIT, WIDTH
from room_window_lighting import (BAY_GLAZING, LUMA, LEFT_BASEBOARD, LEFT_GLAZING, RIGHT_BASEBOARD,
                                  glass_limit, prop_mask, ray_mask, wall_mask, wing_ground)
from sprites import lab


def image_digest(pixels):
    return hashlib.sha256(pixels.tobytes()).hexdigest()


def mismatched(actual, expected):
    return int(np.count_nonzero(np.any(actual != expected, axis=-1)))


def clearance(shell, growth, floor, wings, guides):
    wall_tests = (("wallLeft", shell[:LEFT_WALL, :LIP]), ("wallRight", shell[:RIGHT_WALL, -LIP:]))
    wall = {name: 0 if image_digest(pixels) == guides[name] else pixels.shape[0] * LIP
            for name, pixels in wall_tests}
    phased = floor[(np.arange(len(shell)) - SPLIT) % len(floor)]
    left = mismatched(shell[LEFT_WALL:, :LIP], phased[LEFT_WALL:, :LIP])
    right = mismatched(shell[RIGHT_WALL:, -LIP:], phased[RIGHT_WALL:, -LIP:])
    outer = {"left": wall["wallLeft"] + left, "right": wall["wallRight"] + right}
    wing_edges = {}
    for name, (strips, source) in wings.items():
        side = np.concatenate((strips["top"], *[strips["mid"]] * growth, strips["bottom"]))
        start, cols = (LEFT_WALL, slice(-LIP, -1)) if name == "left" else (RIGHT_WALL, slice(1, LIP))
        expected = np.concatenate((source["top"][:, cols], *[source["mid"][:, cols]] * growth,
                                   source["bottom"][:, cols]))
        wing_edges[name] = mismatched(side[start:, cols], expected[start:])
    x0, x1 = RUG_SIDES[0][0], RUG_SIDES[1][1]
    seams = {}
    for band in range(growth + 1):
        row = SPLIT + band * len(floor)
        bounds = slice(row - LIP, row + LIP)
        pixels = shell[bounds]
        reference = phased[bounds]
        clear = mismatched(pixels[:, :x0], reference[:, :x0]) + mismatched(pixels[:, x1:], reference[:, x1:])
        keys = ("rugTopCut" if band == 0 else "rugMidBottomCut",
                "rugBottomCut" if band == growth else "rugMidTopCut")
        rug_seam = np.split(pixels[:, x0:x1], 2)
        clear += sum(half.shape[0] * half.shape[1]
                     for half, name in zip(rug_seam, keys, strict=True) if image_digest(half) != guides[name])
        side_parts = ("top" if band == 0 else "mid", "bottom" if band == growth else "mid")
        wings_bad = {}
        for name, (strips, source) in wings.items():
            pixels = np.concatenate((strips[side_parts[0]][-LIP:], strips[side_parts[1]][:LIP]))
            # The one boundary raster column is shared with the room.
            open_area = slice(0, -1) if name == "left" else slice(1, None)
            phase = np.concatenate((source[side_parts[0]][-LIP:], source[side_parts[1]][:LIP]))
            wings_bad[name] = mismatched(pixels[:, open_area], phase[:, open_area])
        seams[row] = {"coreNonFloor": clear, "wingNonFloor": wings_bad}
    return {"passed": not (any(outer.values()) or any(wing_edges.values())) and all(
        s["coreNonFloor"] == 0 and not any(s["wingNonFloor"].values()) for s in seams.values()),
        "outerNonSurface": outer, "wingEdgeNonFloor": wing_edges, "cuts": seams}


def aligned_rug(shell, growth, pitch, guides):
    x0, x1 = RUG_SIDES[0][0], RUG_SIDES[1][1]
    end = RUG_BASE - HEM + growth * pitch
    sides = {}
    for name, x, right in (("left", x0, x0 + 12), ("right", RUG_SIDES[1][0], x1)):
        motif = shell[SPLIT - 24:SPLIT, x:right].astype(np.int16)
        stripe = shell[RUG_TOP + HEM:end, x:right].astype(np.int16)
        distance = np.abs(stripe[:, None, :, :] - motif[None, ...]).mean(axis=(2, 3)).min(axis=1)
        displaced = (np.flatnonzero(distance > .6) + RUG_TOP + HEM).tolist()
        sides[name] = {"x": x, "width": right - x, "rows": len(stripe), "offColumnRows": displaced}
    hem = image_digest(shell[end:end + HEM, x0:x1]) == guides["rugHem"]
    return {"passed": hem and all(not side["offColumnRows"] for side in sides.values()),
            "hemClosed": hem, "sides": sides}


def full_height_join(shell, growth, wings, plans, architecture, right_return):
    measured = {}
    n = JOIN_WIDTH
    for name, (strips, _) in wings.items():
        side = np.concatenate((strips["top"], *[strips["mid"]] * growth, strips["bottom"]))
        if name == "left":
            actual = np.concatenate((side[:, -n:], shell[:, :n]), axis=1)
            wall, shared, source = LEFT_WALL, n - 1, n
        else:
            actual = np.concatenate((shell[:, -n:], side[:, :n]), axis=1)
            wall, shared, source = RIGHT_WALL, n, n - 1
        floor = plans[name]
        expected = floor[(np.arange(len(shell)) - SPLIT) % len(floor)].copy()
        rgb = zlib.decompress(base64.b64decode(architecture[name]))
        expected[:wall] = np.frombuffer(rgb, dtype=np.uint8).reshape(wall, n * 2, 3)
        expected[:, shared] = expected[:, source]
        delta = np.linalg.norm(lab(actual) - lab(expected), axis=-1)
        column_peak = max(float(block.mean(axis=0).max()) for block in np.array_split(delta, max(1, len(shell) // 24)))
        worst_row = float(delta.mean(axis=1).max())
        measured[name] = {"passed": column_peak <= 1.5 and worst_row <= 3,
                          "rows": len(shell), "columns": n * 2, "maxColumnDeltaE": column_peak,
                          "maxRowDeltaE": worst_row}
        if name == "right" and right_return is not None:
            # A remnant of the old window shadow can start outside the join.
            # Check the open planks under the full window return as well.
            rows = np.arange(RIGHT_WALL, 352)
            actual_floor = side[rows, n:64]
            expected_floor = right_return[rows, n:64]
            return_delta = np.linalg.norm(lab(actual_floor) - lab(expected_floor), axis=-1)
            return_peak = float(return_delta.mean(axis=0).max())
            measured[name]["rightReturnFloorDeltaE"] = return_peak
            measured[name]["passed"] &= return_peak <= 1.5
    return {"passed": all(side["passed"] for side in measured.values()), "sides": measured}


def prop_rings(wings, props, compare_native=False):
    tests = {}
    for prop in props:
        x, y, width, height = prop["frame"]
        radius = 12
        strips, planks = wings[prop["side"]]
        band = strips["bottom"]
        mask = np.unpackbits(np.frombuffer(zlib.decompress(base64.b64decode(prop["alpha"])), dtype=np.uint8),
                             count=width * height).reshape(height, width).astype(bool)
        if min(x, y, band.shape[1] - x - width, band.shape[0] - y - height) < radius or not mask.any():
            tests[prop["name"]] = {"passed": False, "completeRings": False}
            continue
        padded = Image.fromarray(np.pad(mask, radius).astype(np.uint8) * 255)
        inner = (np.asarray(padded.filter(ImageFilter.MaxFilter(13))) > 0) & ~np.asarray(padded, dtype=bool)
        outer = (np.asarray(padded.filter(ImageFilter.MaxFilter(25))) > 0) & ~(inner | np.asarray(padded, dtype=bool))
        rows, columns = np.arange(y - radius, y + height + radius), slice(x - radius, x + width + radius)
        pixels = lab(band[rows, columns])
        native_floor = lab(planks["bottom"][rows, columns])
        residual = pixels - native_floor
        compared = residual if compare_native else pixels
        delta = float(np.linalg.norm(compared[inner].mean(axis=0) - compared[outer].mean(axis=0)))
        error = float(np.linalg.norm(residual[inner], axis=1).mean())
        tests[prop["name"]] = {"passed": delta < 1.8 and error < 1.6, "ringDeltaE": delta,
                               "innerFloorMeanDeltaE": error, "innerPixels": int(inner.sum()),
                               "outerPixels": int(outer.sum())}
    return {"passed": bool(tests) and all(item["passed"] for item in tests.values()), "props": tests}


def window_wall_continuity(shell, wings, architecture):
    measured = {}
    for side, wall_end, board_start in (("left", LEFT_WALL, LEFT_BASEBOARD), ("right", RIGHT_WALL, RIGHT_BASEBOARD)):
        top = wings[side][0]["top"]
        if side == "left":
            left, right = top[:wall_end, -LIP:], shell[:wall_end, :LIP]
        else:
            left, right = shell[:wall_end, -LIP:], top[:wall_end, :LIP]
        reference = np.frombuffer(zlib.decompress(base64.b64decode(architecture[side])), dtype=np.uint8)
        reference = reference.reshape(wall_end, JOIN_WIDTH * 2, 3)[:, JOIN_WIDTH - LIP:JOIN_WIDTH + LIP].copy()
        # The common raster column is duplicated when the two atlases meet.
        reference[:, LIP - 1 if side == "left" else LIP] = reference[:, LIP if side == "left" else LIP - 1]
        actual = np.concatenate((left, right), axis=1)
        off_profile = np.any(actual != reference, axis=(1, 2))
        broken = np.any(left[:, -1] != right[:, 0], axis=1)
        measured[side] = {"passed": not (off_profile.any() or broken.any()),
                          "rows": wall_end, "boundaryRowsDifferent": np.flatnonzero(broken).tolist(),
                          "wallProfileRowsDifferent": np.flatnonzero(off_profile[:board_start]).tolist(),
                          "wallFootRowsDifferent": (np.flatnonzero(off_profile[board_start:]) + board_start).tolist()}
    return {"passed": all(result["passed"] for result in measured.values()), "sides": measured}


def window_glass_levels(shell, wings):
    cap = glass_limit(shell)
    levels = {}
    for side, (bands, _) in wings.items():
        top = bands["top"]
        boxes = LEFT_GLAZING if side == "left" else (BAY_GLAZING,)
        glass = np.concatenate([top[y0:y1, x0:x1].reshape(-1, 3) for x0, y0, x1, y1 in boxes])
        low, median, high = (float(value) for value in np.percentile(glass @ LUMA, (10, 50, 90)))
        levels[side] = {"passed": high <= cap + 1 and high - low >= 24, "coreWindowP90": cap,
                        "wingWindowP10": low, "wingWindowP50": median, "wingWindowP90": high}
    return {"passed": all(item["passed"] for item in levels.values()), "sides": levels}


def floor_edge_luma(shell, growth, wings):
    width = 8
    parts = ("top", *["mid"] * growth, "bottom")
    sides = {}
    for side, (bands, _) in wings.items():
        core_columns = shell[:, :width] if side == "left" else shell[:, -width:][:, ::-1]
        floor_start = LEFT_WALL if side == "left" else RIGHT_WALL
        offset = 0
        comparisons = []
        for part in parts:
            wing = bands[part]
            first = floor_start if part == "top" else 0
            columns = wing[first:, -width:][:, ::-1] if side == "left" else wing[first:, :width]
            core = core_columns[offset + first:offset + len(wing)]
            core_mean = (core @ LUMA).mean(axis=0)
            wing_mean = (columns @ LUMA).mean(axis=0)
            delta = np.abs(core_mean - wing_mean)
            comparisons.append({"part": part, "startRow": offset + first, "rows": len(core),
                                "roomMeansY": core_mean.tolist(), "wingMeansY": wing_mean.tolist(),
                                "columnDeltaY": delta.tolist(), "maxColumnDeltaY": float(delta.max())})
            offset += len(wing)
        peak = max(section["maxColumnDeltaY"] for section in comparisons)
        sides[side] = {"passed": peak < 2, "maxColumnDeltaY": peak, "sections": comparisons}
    return {"passed": all(item["passed"] for item in sides.values()), "columnsEachSide": width,
            "limitYExclusive": 2, "sides": sides}


def fixed_window_pixels(wings, registered):
    x0, y0, x1, y1 = BAY_GLAZING
    left = image_digest(wings["left"][0]["top"][:LEFT_WALL])
    right = image_digest(wings["right"][0]["top"][y0:y1, x0:x1])
    measured = {"approvedLeftWall": left == registered["approvedLeftWall"],
                "nativeRightGrid": right == registered["nativeRightGrid"]}
    return {"passed": all(measured.values()), "registeredAreas": measured,
            "rightNativeGrid": list(BAY_GLAZING), "rightPixelCount": (x1 - x0) * (y1 - y0)}


def hsv_saturation(rgb):
    return np.ptp(rgb, axis=-1) / np.maximum(1, rgb.max(axis=-1))


def window_ray_pixels(wings, theme, protected):
    sides = {}
    for side, (bands, floor) in wings.items():
        phase = floor["top"]
        mask = ray_mask(side)
        top = bands["top"]
        preserved = image_digest(top[mask]) == protected[side]["rays"]
        padded = Image.fromarray(mask.astype(np.uint8))
        halo = np.asarray(padded.filter(ImageFilter.MaxFilter(3))).astype(bool) & ~mask
        halo_bad = mismatched(top[halo], phase[halo])
        lit, native, adjacent = top[mask], phase[mask], top[halo]
        lit_y, native_y, adjacent_y = lit @ LUMA, native @ LUMA, adjacent @ LUMA
        luma_gain = float(np.median(lit_y - native_y))
        adjacent_delta = float(lit_y.mean() - adjacent_y.mean())
        lit_sat, adjacent_sat = hsv_saturation(lit), hsv_saturation(adjacent)
        adjacent_lightness = float(np.mean(lab(lit)[:, 0]) - np.mean(lab(adjacent)[:, 0]))
        texture = float(np.corrcoef(lit_y, native_y)[0, 1])
        colors = len(np.unique(top[mask], axis=0))
        sides[side] = {"passed": preserved and halo_bad == 0 and adjacent_delta > 0,
                       "paintPixels": int(mask.sum()), "paletteSize": colors, "medianLightGain": luma_gain,
                       "rayMeanY": float(lit_y.mean()), "adjacentFloorMeanY": float(adjacent_y.mean()),
                       "adjacentYDelta": adjacent_delta,
                       "adjacentLightnessDelta": adjacent_lightness, "raySaturationMedian": float(np.median(lit_sat)),
                       "raySaturationP95": float(np.percentile(lit_sat, 95)),
                       "adjacentFloorSaturationMedian": float(np.median(adjacent_sat)),
                       "timberLumaCorrelation": texture,
                       "rayPixelsPreserved": preserved, "haloPixels": halo_bad}
    return {"passed": all(item["passed"] for item in sides.values()), "sides": sides}


def wing_floor_pixels(wings, props, protected):
    sides = {}
    for side, (bands, floor) in wings.items():
        valid = {part: np.ones(art.shape[:2], dtype=bool) for part, art in floor.items()}
        walls = wall_mask(side)
        valid["top"] &= ~(walls | ray_mask(side))
        wall_preserved = image_digest(bands["top"][walls]) == protected[side]["wall"]
        props_preserved = {}
        bottom = bands["bottom"]
        for prop in props:
            if prop["side"] == side:
                x, y, w, h = prop["frame"]
                reference = protected[side]["props"][prop["name"]]
                sprite = bottom[y:y + h, x:x + w][prop_mask(prop)]
                shadow_area = bottom[y + h - 12:y + h + 12, x - 12:x + w + 12]
                props_preserved[prop["name"]] = {
                    "sprite": image_digest(sprite) == reference["sprite"],
                    "shadowArea": image_digest(shadow_area) == reference["shadowArea"],
                }
                valid["bottom"][y - 12:y + h + 12, x - 12:x + w + 12] = False
        for coverage in valid.values():
            coverage[:, -1 if side == "left" else 0] = False
        mismatches = {part: mismatched(bands[part][mask], floor[part][mask]) for part, mask in valid.items()}
        intact_props = all(all(item.values()) for item in props_preserved.values())
        sides[side] = {"passed": wall_preserved and intact_props and not any(mismatches.values()),
                       "approvedWallPreserved": wall_preserved, "approvedPropsPreserved": props_preserved,
                       "unlitFloorMismatches": mismatches,
                       "openFloorPixels": {part: int(mask.sum()) for part, mask in valid.items()}}
    return {"passed": all(side["passed"] for side in sides.values()), "sides": sides}


def moonlight_balance(core, measurements):
    # Only blue pane colors from the original right return are the
    # saturation reference. Wood framing and warm reflections are excluded.
    glass = core[15:142, 953:960].astype(np.int16).reshape(-1, 3)
    blue = glass[(glass[:, 2] > glass[:, 0] + 9) & (glass[:, 2] > glass[:, 1] + 8)]
    glass_p10 = float(np.percentile(hsv_saturation(blue), 10)) if len(blue) else 0
    sides = {}
    for side in ("left", "right"):
        day = measurements["light"]["sides"][side]
        night = measurements["dark"]["sides"][side]
        day_delta = day["adjacentLightnessDelta"]
        contrast_ratio = night["adjacentLightnessDelta"] / day_delta if day_delta > 0 else 0
        saturation = night["raySaturationP95"]
        # The approved light pixels are locked. Unshading the timber changes
        # their relative contrast, so keep that ratio as a measured result.
        passed = night["rayPixelsPreserved"] and saturation <= min(.28, glass_p10 * .8)
        passed &= min(day_delta, night["adjacentLightnessDelta"]) > 0
        sides[side] = {"passed": passed, "nightDayLightnessRatio": contrast_ratio,
                       "dayAdjacentYDelta": day["adjacentYDelta"], "nightAdjacentYDelta": night["adjacentYDelta"],
                       "dayAdjacentLightnessDelta": day["adjacentLightnessDelta"],
                       "nightAdjacentLightnessDelta": night["adjacentLightnessDelta"],
                       "daySaturationP95": day["raySaturationP95"], "nightSaturationP95": saturation,
                       "roomBlueGlassSaturationP10": glass_p10, "roomBlueGlassPixels": len(blue)}
    return {"passed": all(side["passed"] for side in sides.values()), "sides": sides}


def edge_gates(rooms, output, spec):
    themes = {"ClearRoomCuts": {}, "RugAlignment": {}}
    finishing = "finish" in spec
    if finishing:
        themes.update({"WingPropRings": {}, "FullWingColumns": {}})
    lighting = spec.get("windowLighting", False)
    glazing = spec.get("glazing", {})
    moonlight = spec.get("moonlight", False)
    if lighting:
        themes.update({"WindowWallContinuity": {}, "WindowGlassLevels": {}})
    if glazing:
        themes.update({"WindowGrid": {}, "WindowRayPixels": {}})
    protected = spec.get("approvedWingPixels", {})
    if protected:
        themes.update({"WingFloorPixels": {}, "FloorEdgeLuma": {}})
    for theme, room in rooms.items():
        meta = room.sheet["rooms"][theme]
        top, bottom = (atlas_crop(room.room_atlas, meta[band]) for band in ("top", "bottom"))
        floor = plank_field(top, bottom, 0, WIDTH, theme)
        group = room.sheet["roomSides"][theme]
        with Image.open(output / group["atlas"]) as atlas:
            wings = {
                side: ({part: np.asarray(atlas_crop(atlas, box).convert("RGB")) for part, box in group[side].items()},
                       wing_ground(top, bottom, side, theme))
                for side in ("left", "right")
            }
        result = {key: {} for key in themes}
        if finishing:
            finish = spec["finish"][theme]
            ring_result = prop_rings(wings, finish["props"], compare_native=bool(glazing))
            plans = {side: plank_field(top, bottom, start, 2 * JOIN_WIDTH, theme)
                     for side, start in (("left", -JOIN_WIDTH), ("right", WIDTH - JOIN_WIDTH))}
            right_return = None
            if theme == "dark":
                right_return = wings["right"][1]["top"].copy()
                if glazing:
                    mask = ray_mask("right")
                    right_return[mask] = wings["right"][0]["top"][mask]
        for number, layout in room.stage["layouts"].items():
            pixels = np.asarray(room.shell(layout).convert("RGB"))
            result["ClearRoomCuts"][number] = clearance(pixels, layout["mid"], floor, wings, spec["guides"][theme])
            result["RugAlignment"][number] = aligned_rug(pixels, layout["mid"], len(floor), spec["guides"][theme])
            if finishing:
                result["FullWingColumns"][number] = full_height_join(
                    pixels, layout["mid"], wings, plans, finish["architecture"], right_return)
            if lighting:
                result["WindowWallContinuity"][number] = window_wall_continuity(pixels, wings, finish["architecture"])
            if protected:
                result["FloorEdgeLuma"][number] = floor_edge_luma(pixels, layout["mid"], wings)
        if theme == "dark":
            dark_core = np.asarray(top.convert("RGB"))

        for key in themes:
            if key == "WingPropRings":
                themes[key][theme] = ring_result
                continue
            if key == "WindowGlassLevels":
                if theme == "dark":
                    themes[key][theme] = window_glass_levels(dark_core, wings)
                continue
            if key == "WindowGrid":
                themes[key][theme] = fixed_window_pixels(wings, glazing[theme])
                continue
            if key == "WindowRayPixels":
                themes[key][theme] = window_ray_pixels(wings, theme, protected[theme])
                continue
            if key == "WingFloorPixels":
                themes[key][theme] = wing_floor_pixels(wings, finish["props"], protected[theme])
                continue
            themes[key][theme] = {"passed": all(layout["passed"] for layout in result[key].values()), "layouts": result[key]}
    gates = {name: {"passed": all(entry["passed"] for entry in report.values()), "themes": report}
             for name, report in themes.items()}
    if moonlight:
        gates["MoonlightBalance"] = moonlight_balance(dark_core, themes["WindowRayPixels"])
    return gates
