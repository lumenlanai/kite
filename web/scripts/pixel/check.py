"""Check image headers, layout metadata, budgets, and audit signatures."""

import colorsys
import hashlib
from importlib.util import module_from_spec, spec_from_file_location
import json
import struct
import sys
from itertools import combinations
from pathlib import Path

WEB = Path(__file__).resolve().parents[2]
SOURCE = WEB / "scene-src/px"
OUTPUT = WEB / "src/assets/scene/px"
CAST = "ox horse cat rabbit bear fox raccoon".split()
MARKS = "bang cross z gear think note dots ripple".split()
COMMON_STATES = "sit blink raise doze slump yawn sip stretch look happy hand".split()
HOST_STATES = "think read stamp".split()
MEMBER_STATES = "work walk chat".split()
OX_DOOR_WALKS = ("walkFront", "walkBack")
STILL_IMAGES = {"marks.png", "frame-note.png", "frame-note-dark.png"}
BOARD_IMAGES = {"office-light.webp", "office-dark.webp"}
ROOM_IMAGES = {"room-light.webp", "room-dark.webp", "pods.webp", "pods-dark.webp",
               "band-fg.webp", "band-fg-dark.webp"}
SIDE_IMAGES = {"room-side-light.webp", "room-side-dark.webp"}
UI_IMAGES = {"scene-ui-light.webp", "scene-ui-dark.webp"}
DECOR_IMAGES = {"decor.webp", "decor-dark.webp"}
CAST_IMAGES = {name for animal in CAST for name in (f"char-{animal}.webp", f"char-{animal}-mask.png")}


def require(passed, gate, detail):
    if not passed:
        raise ValueError(f"{gate} {detail}")


def read(folder, name):
    return json.loads((folder / name).read_text())


def rect(data, x=0, y=0):
    return data["x"] + x, data["y"] + y, data["w"], data["h"]


def inside(box, outer):
    x, y, w, h = box
    a, b, c, d = outer
    return w > 0 and h > 0 and a <= x and b <= y and x + w <= a + c and y + h <= b + d


def overlaps(a, b):
    ax, ay, aw, ah = a
    bx, by, bw, bh = b
    return ax < bx + bw and bx < ax + aw and ay < by + bh and by < ay + ah


def occupied(stage):
    persistent = {k: rect(stage[k]) for k in
                  ("doorSign", "leftCount", "goalText", "crit", "plusN", "overflow", "reminder")}
    persistent.update({k: rect(stage["host"][k]) for k in ("hostBadge", "hostName", "todo")})
    persistent["waitCount"] = rect(stage["you"]["waitCount"])
    persistent["delivCount"] = rect(stage["deliveries"]["delivCount"])
    protected = {"hostBody": rect(stage["host"]["hostBody"]), "golds": rect(stage["you"]["golds"])}
    delivery = stage["deliveries"]
    for i, x in enumerate(delivery["stackXs"]):
        protected[f"paper.{i}"] = (x, delivery["stackTopY"], delivery["paperW"],
                                    delivery["stackBaseY"]-delivery["stackTopY"])
    members = stage["members"]
    desks = members["desks"]
    require(len(desks) == len(members["obstacles"]), "S1", "office.json needs obstacles for each desk")
    for slot, desk in enumerate(desks):
        x, y, _, _ = rect(desk)
        persistent.update({f"{k}.{slot}": rect(members[k], x, y) for k in ("name", "badge")})
        protected.update({f"{k}.{slot}": rect(members[k], x, y) for k in ("reserve", "body", "mark")})
    return persistent, protected


def located_stage(stage, current):
    """Materialize the original absolute rectangles for a single layout."""
    from copy import deepcopy

    result = deepcopy(stage)
    result["height"] = current["height"]

    def shifted(value):
        if isinstance(value, dict):
            return {key: item + current["dy"] if key in ("y", "stackBaseY", "stackTopY")
                    else shifted(item) for key, item in value.items()}
        return value

    for key in ("you", "deliveries", "overflow"):
        result[key] = shifted(stage[key])
    result["placementZones"]["Z3"] = shifted(stage["placementZones"]["Z3"])
    members = result["members"]
    members.update(desks=[], obstacles=[], deskSetOrder=[])
    for seat in current["seats"]:
        pod = stage["pods"][seat["pod"]]
        _, _, w, h = pod["floor"]
        members["desks"].append(dict(x=seat["x"], y=seat["y"], w=w, h=h))
        members["obstacles"].append([box | dict(x=box["x"] + seat["x"], y=box["y"] + seat["y"])
                                     for box in pod["obstacles"]])
        members["deskSetOrder"].append(seat["deskSet"])
    return result


def room_geometry_check(stage, routes, approved, rug_join=False):
    spec = spec_from_file_location("pixel_layout_rooms", Path(__file__).with_name("layout_rooms.py"))
    if spec is None or spec.loader is None:
        raise ValueError("S1 cannot load office layout definitions")
    rules = module_from_spec(spec)
    spec.loader.exec_module(rules)

    layouts = stage["layouts"]
    require(set(layouts) == {str(i) for i in range(1, 21)}, "S1", "expected 20 layouts")
    require(layouts["8"]["seats"] == approved["seats"], "S1", "eight seats differ from approved positions")
    require(stage["bottomBand"] == list(rules.BOTTOM_BAND), "S1", "bottom band differs from v3")

    def lower_stage_keys(tree, prefix=""):
        for key, value in tree.items():
            path = f"{prefix}{key}"
            if path in {*rules.BOTTOM_BAND, "floor", "layouts", "blocked", "pods"}:
                continue
            if isinstance(value, dict):
                if value.get("y", 0) >= 398:
                    yield path
                yield from lower_stage_keys(value, path + ".")

    lower = list(lower_stage_keys(stage))
    require(not lower, "S1", f"stage keys outside bottom band: {lower}")
    start = routes["start"]
    for d, current in enumerate((layouts[str(i)] for i in range(1, 21)), 1):
        require(current == rules.layout(d, rug_join=rug_join), "S1", f"layout {d} differs from fixed grid")
        placed = located_stage(stage, current)
        persistent, protected = occupied(placed)
        bounds = (0, 0, 960, current["height"])
        for name, box in (persistent | protected).items():
            require(inside(box, bounds), "S1", f"layout {d}, {name} outside stage")
        for (a, first), (b, second) in combinations(persistent.items(), 2):
            if {a, b} != {"crit", "plusN"}:
                require(not overlaps(first, second), "S1", f"layout {d}, {a} overlaps {b}")
        for a, first in persistent.items():
            for b, second in protected.items():
                require(not overlaps(first, second), "S1", f"layout {d}, {a} overlaps {b}")
        desks = [rect(box) for box in placed["members"]["desks"]]
        require(all(inside(box, bounds) for box in desks), "S1", f"layout {d}, desk outside stage")
        require(not any(overlaps(a, b) for a, b in combinations(desks, 2)), "S1", f"layout {d}, desks overlap")
        floors = [(x, y - 20, w, h + 20) for x, y, w, h in desks]
        fixed = [(rect(box, y=current["dy"] if box["id"] in rules.BAND_BLOCKED else 0), box)
                 for box in stage["blocked"]]
        for seat in range(d):
            entry = list(rules.route_segments(current, seat, routes))
            require(entry[0] == ((start["x"], start["y"]), (start["x"], routes["backAisleY"]))
                    and rules.facing(*entry[0]) == "front", "S1", f"layout {d}, seat {seat}: door direction")
            for first, last in entry:
                note = f"layout {d}, seat {seat}, segment {first} → {last}"
                require((first[0] == last[0]) != (first[1] == last[1]), "S1", f"{note}: axis")
                foot = rules.sweep(first, last, routes["walkFoot"]["halfW"], routes["walkFoot"]["depth"])
                body = rules.sweep(first, last, routes["walkBody"]["halfW"], routes["walkBody"]["h"])
                require(not any(overlaps(foot, box) for box in floors), "S1", f"{note}: foot hits seat")
                for box, item in fixed:
                    in_front = not item["wall"] and box[1] + box[3] > min(first[1], last[1])
                    require(not overlaps(foot, box) and not (in_front and overlaps(body, box)),
                            "S1", f"{note}: hits {item['id']}")


def desk_parts(members, seat):
    return members["deskSets"][members["deskSetOrder"][seat]]


def desk_check(members, sheet):
    props = sheet["props"]
    parts = {"cup", "desk.book", "desk.pencils", "desk.sticky", "desk.paper"}
    parts.update({"desk.folder"} & props.keys())
    baked = [row["deskContact"]["replaces"] for row in sheet["states"]["ox"].values() if "deskContact" in row]
    if not baked or not all("laptop" in replaces for replaces in baked):
        parts.add("laptop")
    sets, order = members["deskSets"], members["deskSetOrder"]
    for group in sets:
        keys = [p["part"] for p in group]
        require(set(keys) == parts and keys[0] == "desk.paper"
                and all(keys.count(key) == 1 for key in parts - {"desk.sticky"}),
                "S1", "office.json desk set parts")
        for item in group:
            require(0 <= item["frame"] < len(props[item["part"]]), "S1", f"office.json desk frame {item}")
    desks = members["desks"]
    require(len(order) == len(desks) and set(order) == set(range(len(sets))),
            "S1", "office.json desk set order")
    for seat, desk in enumerate(desks):
        for item in desk_parts(members, seat):
            art = props[item["part"]][item["frame"]]
            require(inside(rect(art | item), (0, 0, desk["w"], desk["h"])),
                    "S1", f"office.json desk {seat} {item['part']} outside desk")


def layout_check(layout, sheet, office):
    stage = office["stage"]
    require((stage["width"], stage["height"]) == (960, 540), "S1", "office.json stage expected 960x540")
    bounds = (0, 0, 960, 540)
    if "layouts" in stage:
        for key in ("stage", "routes", "placements"):
            require(layout[key] == office[key], "S1", f"office.json {key} differs from source")
        approved = read(SOURCE, "audit.json")["approved8"]
        room_geometry_check(stage, office["routes"], approved, rug_join="decor.rugJoin" in sheet.get("decor", {}).get("light", {}))
        if "frame" in stage["members"]["laptop"]:
            desk_check(located_stage(stage, stage["layouts"]["8"])["members"], sheet)
            for animal, states in sheet["states"].items():
                for state, row in states.items():
                    contact = row.get("deskContact", {})
                    require("laptop" not in contact.get("replaces", ())
                            and contact.get("foreground", {}).get("part") != "laptop",
                            "S1", f"{animal}.{state} must retain its fixed desk laptop")
        return
    for key in ("stage", "routes", "placements", "occluders"):
        require(layout[key] == office[key], "S1", f"office.json {key} differs from source")
    persistent, protected = occupied(stage)
    members = stage["members"]
    if "desk.book" in sheet["props"]:
        desk_check(members, sheet)
    overlay = {"emptyHint": rect(stage["emptyHint"]), "hostBubble": rect(stage["host"]["hostBubble"]),
               "critEmpty": rect(stage["critEmpty"])}
    overlay.update({f"bubble.{i}": rect(members["bubble"], desk["x"], desk["y"])
                    for i, desk in enumerate(members["desks"])})
    physical = {f"desk.{i}": rect(desk) for i, desk in enumerate(members["desks"])}
    physical.update(hostDesk=rect(stage["host"]["desk"]), userDesk=rect(stage["you"]["desk"]),
                    cabinet=rect(stage["deliveries"]["cabinet"]))
    for key, box in (persistent | protected | overlay | physical).items():
        require(inside(box, bounds), "S1", f"office.json {key} outside stage {box}")
    require(persistent["crit"] == overlay["critEmpty"], "S1", "office.json critEmpty expected crit bounds")
    require(inside(persistent["plusN"], persistent["crit"]), "S1", "office.json plusN outside crit")
    for (a, first), (b, second) in combinations(persistent.items(), 2):
        if {a, b} != {"crit", "plusN"}:
            require(not overlaps(first, second), "S1", f"office.json {a} overlaps {b}")
    for a, first in persistent.items():
        if a == "hostBadge" or a.startswith("badge."):
            require(first[2] >= 52 and first[3] >= 36, "S1", f"office.json {a} expected 52x36")
        for b, second in protected.items():
            require(not overlaps(first, second), "S1", f"office.json {a} overlaps {b}")
    for (a, first), (b, second) in combinations(physical.items(), 2):
        require(not overlaps(first, second), "S1", f"office.json {a} overlaps {b}")
    for name, need in layout["textWidths"].items():
        require(persistent[name][2] >= need, "S1", f"office.json {name} width expected {need}")
    zones = {key: rect(zone) for key, zone in stage["placementZones"].items()}
    require(set(zones) == {"Z1", "Z2", "Z3", "Z4"}, "S1", "office.json placementZones expected Z1-Z4")
    parts = [entry["part"] for entry in office["placements"]]
    require(sorted(parts) == ["host.drafts", "host.pencil"], "S1", f"office.json placement keys {parts}")
    for item in office["placements"]:
        part = item["part"]
        box = rect(sheet["props"][part][0] | {"x": item["x"], "y": item["y"]})
        require(inside(box, zones["Z4"]), "S1", f"office.json {part} outside Z4")
        for key, area in (persistent | protected).items():
            require(not overlaps(box, area), "S1", f"office.json {part} overlaps {key}")
    for seat in members["obstacles"]:
        for obstacle in seat:
            require(inside(rect(obstacle), bounds), "S1", "office.json obstacle outside stage")
    require(len(office["occluders"]) in (0, 8), "S1", "office.json expected 8 occluder groups")


def image_size(path):
    with path.open("rb") as image:
        head = image.read(12)
        if head.startswith(b"\x89PNG\r\n\x1a\n") and head[8:] == b"\x00\x00\x00\x0d":
            if image.read(4) == b"IHDR":
                return struct.unpack(">II", image.read(8))
        if head[:4] == b"RIFF" and head[8:] == b"WEBP":
            while chunk := image.read(8):
                tag, length = struct.unpack("<4sI", chunk)
                if tag == b"VP8X":
                    data = image.read(10)
                    return 1 + int.from_bytes(data[4:7], "little"), 1 + int.from_bytes(data[7:10], "little")
                if tag == b"VP8L" and image.read(1) == b"\x2f":
                    bits, = struct.unpack("<I", image.read(4))
                    return 1 + (bits & 0x3fff), 1 + ((bits >> 14) & 0x3fff)
                image.seek(length + (length & 1), 1)
    raise ValueError(f"S1 {path.name} invalid image header")


def image_bounds(size):
    return 0, 0, size["width"], size["height"]


def state_check(layout, sheet):
    for key, value in sheet.items():
        require(layout[key] == value, "S1", f"sheet.json {key} differs from source")
    atlases = sheet["atlases"]
    require(set(sheet["states"]) == set(CAST), "S1", "sheet.json cast keys")
    require(set(sheet["marks"]) == set(MARKS), "S1", "sheet.json marks keys")
    complete = bool(sheet.get("decor"))
    for animal, states in sheet["states"].items():
        host = animal == "raccoon"
        door_walks = OX_DOOR_WALKS if animal == "ox" or (complete and not host) else ()
        walking = {"walk", *door_walks}
        expected_states = set(COMMON_STATES + (HOST_STATES if host else MEMBER_STATES))
        require(set(states) == expected_states.union(door_walks), "S1", f"sheet.json {animal} state keys")
        expected_count = (17 if host else 18) + 4 * len(door_walks)
        require(sum(len(state["frames"]) for state in states.values()) == expected_count,
                "S1", f"sheet.json {animal} frame count")
        atlas = atlases[f"char-{animal}.webp"]
        require(atlas == atlases[f"char-{animal}-mask.png"], "S1", f"sheet.json {animal} mask size")
        for key, state in states.items():
            frames = state["frames"]
            if key == "look":
                require(not frames and state["source"] == "sit", "S1", f"sheet.json {animal}.look source")
                frames = states["sit"]["frames"]
            expected = (96, 144) if key in walking else (128, 128)
            for frame in frames:
                box = rect(frame)
                require(box[2:] == expected and inside(box, image_bounds(atlas)),
                        "S1", f"sheet.json {animal}.{key} invalid frame {box}")
            require(len(state["offsets"]) == len(state["order"]) and
                    all(0 <= i < len(frames) for i in state["order"]), "S1", f"sheet.json {animal}.{key} order")
            if key in door_walks:
                require(len(frames) == 4 and len({frame["y"] for frame in frames}) == 1
                        and state["fps"] == 8 and state["play"] == "loop"
                        and state["order"] == list(range(4)) and state["offsets"] == [[0, 0]] * 4,
                        "S1", f"sheet.json {animal}.{key} expected four frames in an 8 fps walk row")
            if contact := state.get("deskContact"):
                require(key not in walking and 0 < contact["depth"] <= 20 and
                        set(contact["replaces"]) <= {"laptop","cup"}, "S1", f"sheet.json {animal}.{key} desk contact")
    for atlas, groups in (
        ("marks.png", [mark["frames"] for mark in sheet["marks"].values()]),
        ("props.webp", sheet["props"].values()),
        ("avatars.webp", [sheet["avatars"].values()]),
    ):
        for frame in (frame for group in groups for frame in group):
            require(inside(rect(frame), image_bounds(atlases[atlas])), "S1", f"sheet.json {atlas} frame {frame}")
    if "rooms" in sheet:
        for theme in ("light", "dark"):
            suffix = "" if theme == "light" else "-dark"
            groups = (("rooms", f"room-{theme}.webp", sheet["rooms"][theme].values()),
                      ("pods", f"pods{suffix}.webp",
                       [frame for layers in sheet["pods"][theme].values() for frame in layers.values()]),
                      ("bandFg", f"band-fg{suffix}.webp", sheet["bandFg"][theme].values()))
            for key, atlas, frames in groups:
                bounds = image_bounds(atlases[atlas])
                require(all(inside(rect(frame), bounds) for frame in frames), "S1", f"{key}.{theme} outside atlas")
            expected = layout["stage"]["room"]
            require(all(sheet["rooms"][theme][key]["h"] == spec["h"] for key, spec in expected.items()),
                    "S1", f"{theme} room band height")
        if complete:
            validate_decor(layout["stage"]["layouts"], sheet["decor"], atlases)
    if "roomSides" in sheet or "sceneUI" in sheet:
        feedback_check(layout["stage"]["room"], sheet, atlases)
    for path in OUTPUT.iterdir():
        if path.suffix in (".png", ".webp"):
            size = atlases[path.name]
            actual = image_size(path)
            require(actual == (size["width"], size["height"]), "S1", f"{path.name} invalid size {actual}")


def validate_decor(layouts, decor, atlases):
    counts = {"decor.slot": 2, "decor.lounge": 1, "decor.wing": 1}
    require(set(decor) == {"light", "dark"} and decor["light"] == decor["dark"],
            "S1", "decor themes must share coordinates")
    frames = decor["light"]
    if "decor.rugJoin" in frames:
        counts["decor.rugJoin"] = 2
    require({k: len(v) for k, v in frames.items()} == counts, "S1", "missing decor variants")
    for atlas in DECOR_IMAGES:
        bounds = image_bounds(atlases[atlas])
        for part, variants in frames.items():
            require(all(inside(rect(box), bounds) for box in variants), "S1", f"{part} outside {atlas}")
    for key, layout in layouts.items():
        stage = 0, 0, 960, layout["height"]
        for entry in layout["decor"]:
            part, variant = entry["part"], entry["variant"]
            require(part in frames and 0 <= variant < len(frames[part]), "S1", f"layout {key} invalid decor")
            frame = frames[part][variant]
            positioned = (entry["x"], entry["y"], frame["w"], frame["h"])
            require(inside(positioned, stage), "S1", f"layout {key} {part} outside the room")


def feedback_check(bands, sheet, atlases):
    themes = {"light", "dark"}
    sides, ui = sheet["roomSides"], sheet["sceneUI"]
    require(set(sides) == set(ui) == themes, "S1", "feedback assets need light and dark themes")
    require({key: sides["light"][key] for key in ("left", "right")} ==
            {key: sides["dark"][key] for key in ("left", "right")}, "S1", "room side geometry differs by theme")
    for theme in themes:
        wing, widgets = sides[theme], ui[theme]
        require(wing["atlas"] == f"room-side-{theme}.webp" and widgets["atlas"] == f"scene-ui-{theme}.webp",
                "S1", f"{theme} feedback atlas name")
        width = atlases[wing["atlas"]]["width"] // 2
        require(width > 0 and atlases[wing["atlas"]] == {"width": width * 2, "height": sum(v["h"] for v in bands.values())},
                "S1", f"{theme} room side atlas dimensions")
        for column, key in enumerate(("left", "right")):
            require(set(wing[key]) == set(bands), "S1", f"{theme} {key} must contain the room bands")
            y = 0
            for part in ("top", "mid", "bottom"):
                height = bands[part]["h"]
                require(rect(wing[key][part]) == (column * width, y, width, height),
                        "S1", f"{theme} {key}.{part} does not line up with the room")
                y += height
        card, bubble = widgets["criteriaCard"], widgets["bubble"]
        bounds = image_bounds(atlases[widgets["atlas"]])
        texts = (wing["outerFill"], bubble["text"], bubble["paper"])
        require(all(len(value) == 7 and value[0] == "#" and all(c in "0123456789abcdef" for c in value[1:])
                    for value in texts), "S1", f"{theme} invalid feedback palette")
        frame = rect(bubble["frame"])
        left, top, right, bottom = bubble["slice"]
        require(min(left, top, right, bottom) >= 2 and left + right < frame[2] and top + bottom < frame[3],
                "S1", f"{theme} bubble has no stretch center")
        require(len(bubble["contentInsets"]) == 4 and min(bubble["contentInsets"]) >= max(bubble["slice"]),
                "S1", f"{theme} bubble text insets")
        require(0 < bubble["tailOverlap"] <= min(bubble["slice"]) and
                set(bubble["tails"]) == {"up", "right", "down", "left"},
                "S1", f"{theme} bubble needs four attachable tails")
        card_frame = rect(card["frame"])
        pieces = [card_frame, frame]
        require(inside((card["contact"][0], card["contact"][1], 1, 1), (0, 0, *card_frame[2:])),
                "S1", f"{theme} criterion contact outside its art")
        for side, tail in bubble["tails"].items():
            tile = rect(tail["frame"])
            pieces.append(tile)
            tip, attach = tail["tip"], tail["attach"]
            require(tip != attach and all(inside((*p, 1, 1), (0, 0, *tile[2:])) for p in (tip, attach)),
                    "S1", f"{theme} {side} tail anchors")
        require(all(inside(box, bounds) for box in pieces)
                and all(not overlaps(first, second) for first, second in combinations(pieces, 2)),
                "S1", f"{theme} feedback sprites overlap or are outside their atlas")
    first, second = (ui[theme] for theme in ("light", "dark"))
    require(first["criteriaCard"] == second["criteriaCard"] and
            all(first["bubble"][key] == second["bubble"][key] for key in ("frame", "slice", "contentInsets", "tailOverlap", "tails")),
            "S1", "feedback widget geometry differs by theme")


def srgb(color):
    return tuple(int(color[i:i+2], 16)/255 for i in (1, 3, 5))


def luminance(color):
    channels = (v/12.92 if v <= 0.04045 else ((v+0.055)/1.055)**2.4 for v in srgb(color))
    return sum(k*v for k, v in zip((0.2126, 0.7152, 0.0722), channels))


def contrast(a, b):
    low, high = sorted((luminance(a), luminance(b)))
    return (high+0.05)/(low+0.05)


def colors(data):
    if isinstance(data, dict):
        for sub in data.values():
            yield from colors(sub)
    elif isinstance(data, list):
        for sub in data:
            yield from colors(sub)
    elif isinstance(data, str) and len(data) == 7 and data.startswith("#"):
        yield data


def palette_check(palette, audit):
    grade = palette["nightGrade"]
    require(len(grade) == 3 and all(0.75 <= value <= 1 for value in grade),
            "S2", f"palette.json nightGrade range {grade}")
    ordinary = {key: value for key, value in palette.items() if key not in ("gold", "dom")}
    ordinary["dom"] = {k: v for k, v in palette["dom"].items() if k != "overflowGold"}
    for color in colors(ordinary):
        h, s, v = colorsys.rgb_to_hsv(*srgb(color))
        require(not (40 <= h*360 <= 55 and s >= 0.55 and v >= 0.85),
                "S2", f"palette.json reserved gold color {color}")
    for theme in ("light", "dark"):
        dom = palette["dom"]
        pairs = [("noteText", dom["notePaper"][theme]), ("pillText", dom["pill"][theme]),
                 ("overflowText", dom["overflowGold"][theme])]
        if audit:
            pairs.extend((key, value) for key, value in audit["domSamples"][theme].items())
        for key, background in pairs:
            ratio = contrast(dom[key][theme], background)
            require(ratio >= 4.5, "S2", f"palette.json {theme}.{key} contrast {ratio:.2f}")


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def audit_check(audit, files):
    if audit is None:
        require(files == STILL_IMAGES, "S4", "audit.json required for generated images")
        return
    signed = sorted(path.name for path in OUTPUT.iterdir() if path.is_file())
    require(sorted(audit["files"]) == signed, "S4", "audit.json file list mismatch")
    for name, value in audit["files"].items():
        require(digest(OUTPUT / name) == value, "S4", f"{name} checksum mismatch")
    scripts={"audit.py","prep.py"}
    if files - STILL_IMAGES - BOARD_IMAGES:
        scripts.update(("sprites.py","sprite_audit.py"))
    if DECOR_IMAGES <= files:
        scripts.update(("cast.py", "cast_audit.py", "layout_rooms.py", "action_audit.py"))
        require(audit.get("castManifest") == digest(SOURCE / "prep.json"), "S4", "cast source manifest checksum mismatch")
    if (SIDE_IMAGES | UI_IMAGES) <= files:
        scripts.update(("feedback_assets.py", "room_material_audit.py"))
    prep = read(SOURCE, "prep.json")
    if "edgeRepair1206" in prep:
        scripts.update(("room_edge_audit.py", "room_edge_repair.py", "room_window_lighting.py"))
    for name in scripts:
        require(digest(Path(__file__).with_name(name)) == audit["scripts"][name],
                "S4", f"audit.json {name} checksum mismatch")
    for key, value in (prep["sources"] | prep.get("spriteSources", {}) | prep.get("castSources", {})
                       | prep.get("feedback1206", {}).get("sources", {})
                       | prep.get("edgeRepair1206", {}).get("sources", {})).items():
        sha = value["sha256"]
        require(len(sha) == 64 and all(c in "0123456789abcdef" for c in sha), "S4", f"prep.json {key} checksum")
    required = {"A5", "A6", "A8"} if files <= STILL_IMAGES | BOARD_IMAGES else {f"A{i}" for i in range(1,10)}
    required.add("R4")
    if "char-ox.webp" in files:
        required.add("C5")
    if DECOR_IMAGES <= files:
        required.update(("Cast", "C7"))
    if (SIDE_IMAGES | UI_IMAGES) <= files:
        required.update(("Feedback1206", "FloorMaterial", "RugWeave", "WingPlanks"))
    if "edgeRepair1206" in prep:
        required.update(("RugAlignment", "ClearRoomCuts"))
        if "finish" in prep["edgeRepair1206"]:
            required.update(("WingPropRings", "FullWingColumns"))
        if prep["edgeRepair1206"].get("windowLighting"):
            required.update(("WindowWallContinuity", "WindowGlassLevels"))
        if prep["edgeRepair1206"].get("glazing"):
            required.update(("WindowGrid", "WindowRayPixels"))
        if prep["edgeRepair1206"].get("moonlight"):
            required.add("MoonlightBalance")
        if prep["edgeRepair1206"].get("approvedWingPixels"):
            required.update(("WingFloorPixels", "FloorEdgeLuma"))
    for key in required:
        require(audit["gates"][key]["passed"], "S4", f"audit.json {key} failed")
    if ROOM_IMAGES <= files:
        for key in ("R8", "R8b", "R8c", "R9", "RugBorder"):
            require(audit["gates"][key]["passed"], "S4", f"audit.json {key} failed")
        laptop = read(OUTPUT, "office.json")["stage"]["members"]["laptop"]
        if "frame" in laptop:
            require(audit["gates"].get("DeskLaptop", {}).get("passed"), "S4", "composed desk laptop audit failed")


def main():
    layout, sheet, office = read(SOURCE, "layout.json"), read(OUTPUT, "sheet.json"), read(OUTPUT, "office.json")
    layout_check(layout, sheet, office)
    state_check(layout, sheet)
    print("S1 passed")
    palette = read(OUTPUT, "palette.json")
    require(palette == read(SOURCE, "palette.json"), "S2", "palette.json differs from source")
    audit = read(SOURCE, "audit.json") if (SOURCE / "audit.json").exists() else None
    palette_check(palette, audit)
    print("S2 passed")
    files = {path.name: path.stat().st_size for path in OUTPUT.iterdir() if path.suffix in (".png", ".webp")}
    require(STILL_IMAGES <= files.keys(), "S3", "missing required interface images")
    require(not (BOARD_IMAGES & files.keys()) or BOARD_IMAGES <= files.keys(), "S3", "missing office theme")
    if "layouts" in office["stage"]:
        require(ROOM_IMAGES <= files.keys(), "S3", "missing room layer")
    if sheet.get("decor"):
        require(DECOR_IMAGES | CAST_IMAGES <= files.keys(), "S3", "P2 requires all seven individual atlases, masks and decor")
    if sheet.get("roomSides") or sheet.get("sceneUI"):
        require((SIDE_IMAGES | UI_IMAGES) <= files.keys(), "S3", "missing feedback atlases")
    other = 0
    for name, size in files.items():
        if name in BOARD_IMAGES:
            require(size <= 500_000, "S3", f"{name} size {size} expected at most 500000")
        elif name.startswith("char-") and name.endswith(".webp"):
            require(size <= 320_000, "S3", f"{name} size {size} expected at most 320000")
        elif name not in ROOM_IMAGES | SIDE_IMAGES:
            other += size
    require(other <= 400_000 and sum(files.values()) <= 4_000_000, "S3", f"combined byte limits {files}")
    print("S3 passed")
    audit_check(audit, set(files))
    print("S4 passed")


if __name__ == "__main__":
    try:
        main()
    except (KeyError, OSError, ValueError, struct.error) as error:
        sys.exit(str(error))
