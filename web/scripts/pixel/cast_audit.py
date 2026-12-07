"""Measure seated anatomy, identity, angles and lighting of cast atlases."""

from collections import deque
from itertools import combinations, product

import numpy as np
from PIL import Image

from prep import atlas_crop
from sprite_audit import color_variant, dark_eye_pixels, door_walk_histogram, edge_metrics, histogram, iou, night_walk_frame, walk_dimensions, walk_ratios
from sprites import lab

DIRECTIONS = ("walk", "walkFront", "walkBack")


def section(image, box):
    x, y, right, bottom = box
    return image[y:bottom, x:right]


def center(box):
    x, y, right, bottom = box
    return (x + right - 1) / 2, (y + bottom - 1) / 2


def largest_component(mask):
    unseen = {(int(y), int(x)) for y, x in np.argwhere(mask)}
    largest = []
    while unseen:
        start = unseen.pop()
        queue = deque([start])
        region = [start]
        while queue:
            y, x = queue.popleft()
            for point in ((y - 1, x), (y + 1, x), (y, x - 1), (y, x + 1)):
                if point in unseen:
                    unseen.remove(point)
                    region.append(point)
                    queue.append(point)
        if len(region) > len(largest):
            largest = region
    if not largest:
        return 0, 0
    y, x = zip(*largest)
    return max(x) - min(x) + 1, max(y) - min(y) + 1


def seated_anatomy(frame, mask, marks, long_muzzle):
    pixels = np.asarray(frame)
    solid = pixels[:, :, 3] == 255
    head_pixels = solid.copy()
    for box in marks["exclude"]:
        section(head_pixels, box).fill(False)
    left, top, right, bottom = marks["head"]
    center_x, center_y = center(marks["head"])
    row = head_pixels[int(center_y)]
    ends = np.flatnonzero(row)
    eyes = [center(marks[key]) for key in ("eyeL", "eyeR")]
    muzzle_x, muzzle_y = center(marks["muzzle"])
    valid = len(ends) > 0 and (max(abs(left - ends[0]), abs(right - ends[-1] - 1)) <= 2
             and row[ends[0]:ends[-1] + 1].all() and max(eye[1] for eye in eyes) < center_y
             and abs(eyes[0][0] + eyes[1][0] - 2 * center_x) <= 3
             and abs(eyes[0][1] - eyes[1][1]) <= 2 and muzzle_y >= center_y and abs(muzzle_x - center_x) <= 3)
    sections = [np.flatnonzero(np.diff(np.r_[False, line, False])) for line in np.asarray(mask)[100:108] == 1]
    shoulder = max((int(np.max(run[1::2] - run[::2])) for run in sections if run.size), default=0)
    exposed = 108 - int(np.flatnonzero(head_pixels.any(axis=1))[0])
    hue, sat, value = np.moveaxis(np.asarray(frame.convert("HSV")), -1, 0)
    blush = (((hue <= 20 * 255 / 360) | (hue >= 330 * 255 / 360))
             & (sat >= .25 * 255) & (sat <= .70 * 255) & (value >= .70 * 255) & solid)
    luminance = lab(pixels[:, :, :3])[:, :, 0]
    details = []
    for key in ("eyeL", "eyeR"):
        box = marks[key]
        eye_x, _ = center(box)
        eye_x, eye_end = int(eye_x), box[3]
        details.append({"darkBlob": largest_component(section(solid & (luminance < 30), box)),
                        "highlights": int(section(solid & (luminance > 85), box).sum()),
                        "blush": int(blush[eye_end + 2:eye_end + 11, eye_x - 6:eye_x + 7].sum())})
    muzzle = (marks["muzzle"][3] - marks["muzzle"][1]) / (bottom - top)
    c1 = valid and 76 <= exposed <= 84 and shoulder >= 62 and right - left >= 62
    c2 = valid and muzzle <= (.45 if long_muzzle else .35) and all(
        w >= 5 and h >= 6 and eye["highlights"] and eye["blush"] >= 6 for eye in details for w, h in [eye["darkBlob"]])
    return {"H": bool(valid), "C1": bool(c1), "C2": bool(c2), "exposed": exposed, "shoulder": shoulder,
            "head": right - left, "ends": [int(v) for v in ends[::max(len(ends) - 1, 1)]], "muzzle": muzzle, "eyes": details}


def seated_identity(states, activity, gesture_axis):
    frame = states["sit"][0]
    ref_alpha = np.asarray(frame)[:, :, 3] > 0
    roi = np.s_[28:90, 10:118]
    reference = histogram(frame, roi)
    results = {}
    for state in (activity, "raise"):
        region = np.s_[70:108, :]
        if state == "raise":
            # An intentional gesture may leave the silhouette on that side.
            region = np.s_[70:108, :gesture_axis]
        for i, pose in enumerate(states[state]):
            overlap = float(iou(ref_alpha[region], np.asarray(pose)[region][:, :, 3] > 0))
            color = float(np.minimum(reference, histogram(pose, roi)).sum())
            results[f"{state}.{i}"] = {"lowerIoU": overlap, "faceIntersection": color, "passed": overlap >= .85 and color >= .80}
    return {"passed": all(row["passed"] for row in results.values()), "frames": results}


def directional_walk(states, job, night):
    if not all(key in states for key in DIRECTIONS):
        return {"passed": True, "role": "seated host"}
    config = job["directions"]
    baseline = walk_ratios(config["reference"]["dimensions"])
    geometry = {}
    for direction in DIRECTIONS[1:]:
        values = []
        for frame, marks, side in zip(states[direction], config[direction], states["walk"], strict=True):
            dimensions = walk_dimensions(frame, marks)
            ratios = walk_ratios(dimensions)
            relative = {key: abs(ratio / baseline[key] - 1) for key, ratio in ratios.items()}
            side_height = side.getbbox()[3] - side.getbbox()[1]
            error = abs(dimensions["height"] - side_height)
            values.append({"dimensions": dimensions, "relativeError": relative, "sideHeightDifference": error,
                           "passed": max(relative.values()) <= .05 and error <= 2})
        geometry[direction] = values
    themes = {}
    for name, grade in (("light", [1., 1., 1.]), ("dark", night)):
        frames = {key: [night_walk_frame(f, grade) for f in states[key]] for key in DIRECTIONS}
        scores = {key: [door_walk_histogram(frame) for frame in frames[key]] for key in DIRECTIONS}
        comparisons = {f"{a}/{b}": min(float(np.minimum(x, y).sum()) for x, y in product(scores[a], scores[b]))
                       for a, b in combinations(DIRECTIONS, 2)}
        eyes = {key: [dark_eye_pixels(frame, config["eyeBoxes"]) for frame in frames[key]] for key in DIRECTIONS[1:]}
        right_way = all(all(pair) for pair in eyes["walkFront"]) and not any(any(pair) for pair in eyes["walkBack"])
        themes[name] = {"eyes": eyes, "intersections": comparisons,
                        "passed": right_way and min(comparisons.values()) >= .50}
    soles = {key: [frame.getbbox()[3] - 1 for frame in states[key]] for key in DIRECTIONS}
    all_soles = [row for rows in soles.values() for row in rows]
    return {"passed": max(all_soles) - min(all_soles) <= 1 and all(row["passed"] for row in themes.values())
            and all(row["passed"] for rows in geometry.values() for row in rows),
            "soles": soles, "themes": themes, "geometry": geometry, "reference": baseline}


def cast_gate(output, sheet, configs, palette, dark, obstacles):
    from audit import pixel_luminance

    members = {}
    silhouettes = {}
    night = np.asarray(palette["nightGrade"])
    tabletop = pixel_luminance(np.asarray(dark)[217:231, 298:389, :3]).mean()
    for animal, rows in sheet["states"].items():
        with Image.open(output / f"char-{animal}.webp") as art, Image.open(output / f"char-{animal}-mask.png") as masks:
            atlas = art.convert("RGBA")
            states = {key: [atlas_crop(atlas, box) for box in row["frames"]]
                      for key, row in rows.items() if row["frames"]}
            sit_mask = atlas_crop(masks, rows["sit"]["frames"][0])
            sit_alpha = np.asarray(states["sit"][0])[:, :, 3] > 0
            silhouettes[animal] = sit_alpha[:108] & (np.asarray(sit_mask)[:108] == 0)
            if animal == "ox":
                continue  # Its full first-phase gate is reported individually.
            job = configs[animal]
            activity = "think" if animal == "raccoon" else "work"
            work_mask = atlas_crop(masks, rows[activity]["frames"][0])
            samples = np.s_[82:102, 43:106]
            colors = np.asarray(states["sit"][0])[samples][:, :, :3][np.asarray(sit_mask)[samples] == 1]
            ratio = float(pixel_luminance(colors * night).mean() / tabletop) if colors.size else 0.
            collisions = [item for item in obstacles["collisions"] if item.get("animal") == animal]
            wardrobe = {}
            edges = {}
            for state, motion in rows.items():
                for i, box in enumerate(motion["frames"]):
                    frame_mask = np.asarray(atlas_crop(masks, box))
                    solid = np.asarray(states[state][i])[:, :, 3] == 255
                    count = int(np.count_nonzero(frame_mask == 1))
                    outside = int(np.count_nonzero((frame_mask > 0) & ~solid))
                    wardrobe[f"{state}.{i}"] = {"clothesPixels": count, "outside": outside, "passed": count >= 36 and not outside}
                    edges[f"{state}.{i}"] = edge_metrics(states[state][i])
            variants = [color_variant(states["sit"][0], sit_mask, target).tobytes()
                        for target in palette["variants"].get(animal, [])]
            variant_passed = animal == "raccoon" or len(set(variants)) == len(variants) == 4
            a9 = {"passed": variant_passed and all(report["passed"] for report in wardrobe.values()),
                  "frames": wardrobe, "variants": len(set(variants))}
            a1 = {"passed": all(report["passed"] for report in edges.values()), "frames": edges}
            anatomy = seated_anatomy(states[activity][0], work_mask, job["marks"], animal in ("horse", "fox"))
            identity = seated_identity(states, activity, job.get("gestureAxis", 64))
            directions = directional_walk(states, job, night)
            contact = {"passed": not collisions and abs(ratio / .74 - 1) <= .10,
                       "collisions": collisions, "nightRatio": ratio}
            members[animal] = {"C1": anatomy["C1"], "C2": anatomy["C2"], "H": anatomy["H"], "anatomy": anatomy,
                               "C4": identity, "C5": directions, "C6": contact, "A1": a1, "A9": a9}
    distinct = {f"{a}/{b}": float(iou(silhouettes[a], silhouettes[b])) for a, b in combinations(silhouettes, 2)}
    for animal, result in members.items():
        result["C3"] = {name: value for name, value in distinct.items() if animal in name.split("/")}
        result["passed"] = (result["C1"] and result["C2"] and all(value <= .50 for value in result["C3"].values())
                            and all(result[key]["passed"] for key in ("C4", "C5", "C6", "A1", "A9")))
    return {"passed": all(row["passed"] for row in members.values()), "cast": members, "C3": distinct}
