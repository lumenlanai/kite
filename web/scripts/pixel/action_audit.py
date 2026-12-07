"""Measure desk gestures in logical pixels against the approved ox sprites."""

from math import hypot

import numpy as np
from PIL import Image

from prep import atlas_crop

ACTIONS = ("raise", "stretch", "hand", "doze", "yawn")
BASELINE = 108
COW_FRACTION = .70


def occupied_box(alpha, box, minimum=6):
    x, y, right, bottom = box
    if not (0 <= x < right <= alpha.shape[1] and 0 <= y < bottom <= alpha.shape[0]):
        raise ValueError("action landmark outside the frame")
    ys, xs = np.nonzero(alpha[y:bottom, x:right])
    if len(xs) < minimum:
        raise ValueError("action landmark contains too few visible pixels")
    return int(x + xs.min()), int(y + ys.min()), int(x + xs.max() + 1), int(y + ys.max() + 1)


def midpoint(box):
    return (box[0] + box[2] - 1) / 2, (box[1] + box[3] - 1) / 2


def hand_to_point(hand, point):
    x, y = point
    return hypot(max(hand[0] - x, x - (hand[2] - 1), 0), max(hand[1] - y, y - (hand[3] - 1), 0))


def measure_action(frame, state, marks, neutral, offset=(0, 0), flip=False):
    alpha = np.asarray(frame.getchannel("A")) == 255
    neutral_alpha, neutral_marks = neutral
    head = occupied_box(alpha, marks["head"])
    base_head = occupied_box(neutral_alpha, neutral_marks["head"])
    head_x, head_y = midpoint(head)
    if state == "doze":
        arms = occupied_box(alpha, marks["arms"], minimum=20)
        return {"headDrop": head_y + offset[1] - midpoint(base_head)[1],
                "armWidth": arms[2] - arms[0], "chinToArms": arms[1] - head[3]}

    paw = occupied_box(alpha, marks["paw"])
    planted = occupied_box(alpha, marks["planted"])
    paw_x, paw_y = midpoint(paw)
    on_desk = planted[3] + offset[1] >= BASELINE - 2
    if state == "raise":
        # Compare two separate outlines so that a pointed ear cannot count as a hand.
        over = head[1] - paw[1]
        return {"aboveHead": over, "rightSide": (paw_x > head_x) != flip,
                "highestIsPaw": paw[1] == int(np.flatnonzero(alpha.any(axis=1))[0]), "planted": on_desk}
    if state in ("stretch", "hand"):
        shoulder = occupied_box(neutral_alpha, neutral_marks["shoulders"])
        reach = paw[2] + offset[0] - shoulder[2]
        if state == "stretch":
            return {"armLift": midpoint(shoulder)[1] - paw_y - offset[1], "sideReach": reach,
                    "planted": on_desk}
        return {"sideReach": reach, "heightAboveDesk": BASELINE - paw_y - offset[1],
                "planted": on_desk}
    mouth = occupied_box(alpha, marks["mouth"])
    return {"handLift": BASELINE - paw_y - offset[1], "handToMouth": hand_to_point(paw, midpoint(mouth)),
            "planted": on_desk}


def meets_reference(state, row, cow):
    if state == "raise":
        return (row["aboveHead"] >= max(1, cow["aboveHead"] * COW_FRACTION) and row["rightSide"]
                and row["highestIsPaw"] and row["planted"])
    if state == "stretch":
        return (row["armLift"] >= cow["armLift"] * COW_FRACTION
                and row["sideReach"] >= max(1, cow["sideReach"] * COW_FRACTION) and row["planted"])
    if state == "hand":
        return (row["sideReach"] >= max(1, cow["sideReach"] * COW_FRACTION)
                and abs(row["heightAboveDesk"] - cow["heightAboveDesk"]) <= max(5, cow["heightAboveDesk"] * .5)
                and row["planted"])
    if state == "doze":
        return (row["headDrop"] >= cow["headDrop"] * COW_FRACTION and row["armWidth"] >= cow["armWidth"] * COW_FRACTION
                and abs(row["chinToArms"] - cow["chinToArms"]) <= 5)
    return (row["handLift"] >= cow["handLift"] * COW_FRACTION
            and row["handToMouth"] <= max(5, cow["handToMouth"] / COW_FRACTION) and row["planted"])


def action_gate(output, sheet, config):
    if set(config) != set(sheet["states"]):
        raise ValueError("C7 requires the ox reference and every cast member")
    cast = {}
    baseline = {}
    for animal in ("ox", *(name for name in config if name != "ox")):
        with Image.open(output / f"char-{animal}.webp") as image:
            atlas = image.convert("RGBA")
        states = sheet["states"][animal]
        neutral_frame = atlas_crop(atlas, states["sit"]["frames"][0])
        neutral_marks = config[animal]["sit"]
        neutral = np.asarray(neutral_frame.getchannel("A")) == 255, neutral_marks
        result = {}
        for state in ACTIONS:
            motion = states[state]
            frames = [atlas_crop(atlas, entry) for entry in motion["frames"]]
            marks = config[animal][state]
            if len(marks) != len(frames):
                raise ValueError(f"C7 {animal}.{state} needs one landmark set per frame")
            samples = []
            steps = zip(motion["order"], motion["offsets"], motion.get("flip", [False] * len(motion["order"])), strict=True)
            for i, offset, flip in steps:
                try:
                    data = measure_action(frames[i], state, marks[i], neutral, offset, flip)
                    samples.append({"frame": i, "offset": offset, **data})
                except ValueError as error:
                    samples.append({"frame": i, "offset": offset, "error": str(error)})
            if animal == "ox":
                best = [sample for sample in samples if "error" not in sample]
                if best:
                    baseline[state] = max(best, key=lambda row: row.get("aboveHead", 0))
            for sample in samples:
                sample["passed"] = "error" not in sample and state in baseline and meets_reference(state, sample, baseline[state])
            # The held pose must communicate the signal. The lead-in is a separate pose,
            # as it is on the ox, and can begin below the crown.
            if state == "raise":
                held = [sample for sample in samples if sample["frame"] == motion["still"]]
                passed = bool(held) and all(sample["passed"] for sample in held) and not any("error" in sample for sample in samples)
            else:
                passed = all(sample["passed"] for sample in samples)
            result[state] = {"passed": bool(samples) and passed, "samples": samples}
        cast[animal] = result
    return {"passed": all(state["passed"] for actor in cast.values() for state in actor.values()),
            "baseline": baseline, "cast": cast}
