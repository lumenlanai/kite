"""Measure the office plates and check occupied pixels against scene obstacles."""

import argparse
import hashlib
import json
from pathlib import Path

import numpy as np
from PIL import Image, ImageDraw

from check import OUTPUT, OX_DOOR_WALKS, SOURCE, contrast, desk_parts, digest, located_stage, luminance, occupied, read, rect
from prep import RoomArt, correlation, gold_pixels, gradient, pod_boxes, sobel, write

EDGE = 64


def section(image, box):
    x, y, w, h = box
    return image[y:y+h, x:x+w]


def rgbhex(values):
    return "#" + "".join(f"{round(c):02X}" for c in values)


def local_maximum(image, radius):
    padded = np.pad(image, radius)
    h, w = image.shape
    return np.maximum.reduce([padded[y:y+h,x:x+w] for y in range(radius*2+1) for x in range(radius*2+1)])


def polygon_edges(polygons, shape):
    mask = Image.new("L", (shape[1], shape[0]))
    draw = ImageDraw.Draw(mask)
    for polygon in polygons:
        points = [tuple(point) for point in polygon]
        draw.line([*points, points[0]], fill=255, width=1)
    return np.asarray(mask) != 0


def desk_edges(office, plates, alignment):
    desks = office["stage"]["members"]["desks"]
    persistent, _ = occupied(office["stage"])
    desk_data, panel_data = {}, {}
    magnitudes = {theme: gradient(image) for theme,image in plates.items()}
    for theme, image in plates.items():
        _, vertical = sobel(image)
        desk_data[theme] = []
        for desk in desks:
            x, y, w, h = rect(desk)
            band = np.abs(vertical[y-2:y+3,x:x+w]) >= EDGE
            index = int(np.argmax(band.mean(axis=1)))
            desk_data[theme].append({"row": y + index - 2, "coverage": float(band[index].mean())})
        panel_data[theme] = {k: float((section(magnitudes[theme], b) >= EDGE).mean())
                             for k,b in persistent.items()}
    light = magnitudes["light"] >= EDGE
    dark = magnitudes["dark"] >= EDGE
    jointly = (light & local_maximum(dark, 1)) | (dark & local_maximum(light, 1))
    border_data = []
    for desk, zone in zip(desks, office["occluders"], strict=True):
        x, y, w, h = rect(desk)
        inside = all(x-24 <= xx <= x+w+24 and y-24 <= yy <= y+h+24
                     for polygon in zone for xx, yy in polygon)
        edge_mask = polygon_edges(zone, light.shape)
        corridor = local_maximum(edge_mask, 2)
        candidates = corridor & (light | dark)
        shared = float((jointly & candidates).sum() / max(1, candidates.sum()))
        border_data.append({"inside": inside, "commonEdges": shared})
    both_fit = all(v["coverage"] >= 0.70 for values in desk_data.values() for v in values)
    row_fit = all(abs(a["row"]-b["row"]) <= 2 for a,b in zip(desk_data["light"],desk_data["dark"],strict=True))
    attribution = alignment["rawEdgeCorrelation"]
    passed = (both_fit and row_fit and attribution >= 0.60 and
              all(v <= 0.08 for theme in panel_data.values() for v in theme.values()) and
              all(v["inside"] and v["commonEdges"] >= 0.80 for v in border_data))
    return dict(passed=passed, deskLines=desk_data, domEdgeDensity=panel_data,
                occluders=border_data, rawEdgeCorrelation=attribution,
                encodedEdgeCorrelation=correlation(magnitudes["light"], magnitudes["dark"]))


def prop_conflicts(frame, origin, obstacles):
    x, y = origin
    conflicts = []
    for obstacle in obstacles:
        a, b, w, h = rect(obstacle, -x, -y)
        if max(0,a) >= min(frame.width,a+w) or max(0,b) >= min(frame.height,b+h):
            continue
        covered = frame.crop((max(0,a), max(0,b), min(frame.width,a+w), min(frame.height,b+h)))
        if covered.getbbox() is not None:
            conflicts.append(obstacle["part"])
    return conflicts


def runtime_props(seats, sheet, seat, desk):
    if "deskSets" in seats:
        entries = desk_parts(seats, seat)
    else:
        entries = [seats[key] | {"part": key, "frame": 0} for key in ("laptop","cup")]
    return [sheet["props"][item["part"]][item["frame"]] | item |
            {"x":desk["x"]+item["x"],"y":desk["y"]+item["y"]} for item in entries]


def outside_regions(frame, origin, regions):
    uncovered = frame.copy()
    for box in regions:
        x, y, w, h = rect(box, -origin[0], -origin[1])
        uncovered.paste(0, (x, y, x+w, y+h))
    return uncovered.getbbox() is not None


def desk_labels(seat, dom, underlays):
    if set(underlays)-{"badge","name"}:
        raise ValueError("invalid desk underlay label")
    keys={f"{key}.{seat}" for key in underlays}
    return [item for item in dom if item["part"] in keys]


def visible_behind_labels(frame, origin, labels):
    visible=frame.copy()
    for label in labels:
        x,y,w,h=rect(label,-origin[0],-origin[1])
        visible.paste(0,(x,y,x+w,y+h))
    return visible


def desk_obstacles(output, seat, desk, parts, obstacles, dom, props, labels=(), fixed_laptop=False):
    from sprite_audit import crop
    results = []
    count = 0
    paper_layers = ({"desk.paper", "desk.book"}, {"desk.paper", "cup"})
    permitted_stacks = {"desk.pencils": {"desk.folder"}, "desk.sticky": {"desk.book"}}
    for index, member_prop in enumerate(parts):
        part = member_prop["part"]
        under = set(member_prop.get("over", ()))
        if not under <= permitted_stacks.get(part,set()) or not under <= {p["part"] for p in parts[:index]}:
            raise ValueError(f"invalid desk stack for {part}")
        others = [p for p in parts if p is not member_prop and {part,p["part"]} not in paper_layers
                  and p["part"] not in member_prop.get("over",()) and part not in p.get("over",())]
        indices = range(len(props[part])) if part == "laptop" and not fixed_laptop else [member_prop["frame"]]
        origin = member_prop["x"], member_prop["y"]
        for index in indices:
            art = crop(output, props[part][index])
            hits = prop_conflicts(art, origin, obstacles + others)
            hits.extend(prop_conflicts(visible_behind_labels(art,origin,labels),origin,dom))
            if outside_regions(art, origin, [desk]):
                hits.append("outside desk surface")
            results.extend(dict(seat=seat,part=part,frame=index,obstacle=hit) for hit in hits)
            count += 1
    return count, results


def obstacle_check(office, sheet, output):
    stage = office["stage"]
    seats = stage["members"]
    dom = [dict(part=name,x=x,y=y,w=w,h=h) for name,(x,y,w,h) in occupied(stage)[0].items()]
    results = []
    count = 0
    dom_checked = 0
    desk_checked = 0
    foreground_checked = 0
    desks = seats["desks"]
    underlays = seats.get("desktopUnderlays",[])
    fixed_laptop = "frame" in seats["laptop"]
    # With the fixed prop, the UI owns the moved DOM labels. Old desk-local
    # reservations still describe the legacy, clipped preview.
    desk_dom = [item for item in dom if not (fixed_laptop and item["part"].startswith(("badge.", "name.")))]
    arrangements = [runtime_props(seats, sheet, no, desk) for no,desk in enumerate(desks)]
    if "deskSets" in seats:
        with Image.open(output/"props.webp") as art:
            alpha = art.convert("RGBA").getchannel("A")
        for no,(desk, parts, lamps) in enumerate(zip(desks,arrangements,seats["obstacles"],strict=True)):
            surface = desk | {"h":seats["deskSurfaceHeight"]}
            measured, collisions = desk_obstacles(alpha, no, surface, parts, lamps, desk_dom,
                                                  sheet["props"], desk_labels(no,dom,underlays), fixed_laptop)
            desk_checked += measured
            results.extend(collisions)
    safety = []
    for no, (desk, obstacles) in enumerate(zip(seats["desks"],seats["obstacles"],strict=True)):
        x,y,w,h = rect(seats["sprite"],desk["x"],desk["y"])
        # The unoccluded sprite cell, including the declared animation displacement.
        envelope = Image.new("L", (w+4,h+8), color=255)
        names = prop_conflicts(envelope,(x-2,y-6),obstacles+arrangements[no])
        safety.append({"seat":no,"obstacles":names})
    for animal, states in sheet["states"].items():
        path = output / f"char-{animal}.webp"
        if not path.exists():
            continue
        atlas = Image.open(path).convert("RGBA").getchannel("A")
        for state, motion in states.items():
            # Route and doorway geometry are checked separately from seated poses.
            if state in OX_DOOR_WALKS or (state == "walk" and "layouts" in stage):
                continue
            contact = motion.get("deskContact", {"depth":0,"replaces":[]})
            frames = states[motion["source"]]["frames"] if "source" in motion else motion["frames"]
            flips = motion.get("flip", [False] * len(motion["order"]))
            samples = list(zip(motion["order"], motion["offsets"], flips, strict=True))
            for frame_index in range(len(frames)):
                samples.append((frame_index, [0,0], False))
                samples.extend((frame_index, offset, False) for offset in motion.get("enterOffsets", []))
            for i, (dx,dy), flip in samples:
                x, y, w, h = rect(frames[i])
                frame = atlas.crop((x,y,x+w,y+h))
                if flip:
                    frame = frame.transpose(Image.Transpose.FLIP_LEFT_RIGHT)
                if animal == "raccoon":
                    host_sprite = stage["host"]["sprite"]
                    positions = [(host_sprite["x"]+dx,host_sprite["y"]+dy)]
                    fixture_sets = [[sheet["props"][part["part"]][0] | part for part in office["placements"]]]
                else:
                    grid = sheet["grids"]["walk" if state == "walk" else "seat"]
                    ox,oy = grid["anchor"]
                    foot = stage["layouts"]["8"]["seats"] if "layouts" in stage else None
                    positions = [(seat["foot"] - ox + dx, seat["y"] - oy + dy) for seat in foot] if foot else [
                        (desk["x"] + desk["w"] // 2 - ox + dx, desk["y"] - oy + dy) for desk in desks]
                    fixture_sets = [fixtures+parts for fixtures,parts in
                                    zip(seats["obstacles"],arrangements,strict=True)]
                for no, (origin, props) in enumerate(zip(positions,fixture_sets,strict=True)):
                    replaced = {*contact["replaces"], "laptop"} if fixed_laptop else contact["replaces"]
                    hits = prop_conflicts(frame, origin, [part for part in props if part["part"] not in replaced])
                    if device:=contact.get("foreground"):
                        from sprite_audit import foreground_check
                        if "occludesBelow" in device and (state!="work" or device["occludesBelow"] < -24):
                            raise ValueError("laptop overlaps head clearance")
                        foreground_checked += 1
                        hits.extend(foreground_check(alpha,sheet,desks[no],seats["deskSurfaceHeight"],
                                                     device,frame,origin,props,dom,
                                                     desk_labels(no,dom,underlays)))
                    if state != "walk":
                        if animal == "raccoon":
                            regions = [stage["host"]["hostBody"]]
                            desk = stage["host"]["desk"]
                        else:
                            desk = seats["desks"][no]
                            regions = [seats[key] | {"x": seats[key]["x"]+desk["x"],
                                                      "y": seats[key]["y"]+desk["y"]}
                                       for key in ("reserve","body")]
                        height = min(frame.height, desk["y"]-origin[1] + contact["depth"])
                        visible = frame.crop((0, 0, frame.width, max(0,height)))
                        hits.extend(prop_conflicts(visible,origin,desk_dom))
                        if contact["depth"]:
                            regions.append(desk | {"h": contact["depth"]})
                            if frame.crop((0,visible.height,frame.width,frame.height)).getbbox():
                                hits.append("outside contact depth")
                        if outside_regions(visible,origin,regions):
                            hits.append("outside seat silhouette regions")
                        dom_checked += 1
                    for prop in hits:
                        results.append({"animal":animal,"state":state,"frame":i,"seat":no,"prop":prop})
                    count += 1
    return dict(passed=(not results) if count else None, checked=count, domChecked=dom_checked,
                deskChecked=desk_checked, foregroundChecked=foreground_checked, collisions=results,
                seatEnvelope=safety, status="measured" if count else "awaitingSprites")


def theme_samples(office, palette, plates, samples):
    boxes, _ = occupied(office["stage"])
    dom_colors, floor_check = {}, {}
    for theme, image in plates.items():
        rgb = np.asarray(image)
        dom_colors[theme] = {"boardText": rgbhex(np.median(section(rgb, boxes["goalText"]),axis=(0,1)))}
        for key, box in samples.items():
            sample = rgbhex(np.median(section(rgb, box),axis=(0,1)))
            outline = palette["outline"]["light"]
            if theme == "dark":
                outline = rgbhex([int(outline[i:i+2],16)*f for i,f in zip((1,3,5),palette["nightGrade"])])
            floor_check[f"{theme}.{key}"] = contrast(outline, sample)
        floor_check[f"{theme}.progress"] = contrast(palette["progress"][theme], dom_colors[theme]["boardText"])
    passed = all(value >= 3 for value in floor_check.values())
    return dom_colors, dict(passed=passed, contrasts=floor_check)


def background_density(office, light, reference, repainted=()):
    baseline = Image.open(reference).convert("RGB").resize(light.size, Image.Resampling.BOX)
    allowed = np.ones((light.height,light.width), dtype=bool)
    zones, _ = occupied(office["stage"])
    for area in zones.values():
        section(allowed,area).fill(False)
    for x0, y0, x1, y1 in repainted:
        # Compare the same unchanged regions in both images. The long edges
        # around moved furniture are checked by the new cut and material gates.
        allowed[max(0, y0 - 1):y1 + 1, max(0, x0 - 1):x1 + 1] = False
    reference_density = float((gradient(baseline)[allowed] >= EDGE).mean())
    actual_density = float((gradient(light)[allowed] >= EDGE).mean())
    ratio = actual_density/reference_density
    return {"passed":ratio >= .90,"ratio":ratio,"actualDensity":actual_density,
            "referenceDensity":reference_density,"samplePixels":int(allowed.sum()),
            "referenceSha256":digest(reference),"threshold":EDGE}


def asset_gold(output,sheet,palette):
    from sprite_audit import color_variant, crop
    counts={}
    for file in (f"char-{key}.webp" for key in sheet["states"]):
        path=output/file
        if path.exists():
            rgba=Image.open(path).convert("RGBA")
            counts[file]=int((gold_pixels(np.asarray(rgba.convert("HSV")))&(np.asarray(rgba.getchannel("A"))>0)).sum())
            animal=path.stem.removeprefix("char-")
            mask=Image.open(output/f"char-{animal}-mask.png")
            grade=np.asarray(palette["nightGrade"])
            for i,target in enumerate(palette["variants"].get(animal,[])):
                for name,mode in sheet["states"][animal].items():
                    for no,frame in enumerate(mode["frames"]):
                        view=color_variant(crop(rgba,frame),crop(mask,frame),target)
                        pixels=np.array(view)
                        colors=gold_pixels(np.asarray(view.convert("HSV")))&(pixels[:,:,3]>0)
                        if colors.any():
                            counts[f"{animal}.{i}.{name}.{no}.light"]=int(colors.sum())
                        pixels[:,:,:3]=np.rint(pixels[:,:,:3]*grade).astype(np.uint8)
                        cool=Image.fromarray(pixels).convert("HSV")
                        flagged=gold_pixels(np.asarray(cool))&(pixels[:,:,3]>0)
                        if flagged.any():
                            counts[f"{animal}.{i}.{name}.{no}.dark"]=int(flagged.sum())
    for file,entries,allowed in (
        ("props.webp",sheet["props"],{"goldNote","goldHalo"}),
        ("marks.png",{k:m["frames"] for k,m in sheet["marks"].items()},{"bang"}),
        ("decor.webp", {}, set()),
        ("decor-dark.webp", {}, set()),
    ):
        path=output/file
        if not path.exists():
            continue
        rgba=Image.open(path).convert("RGBA")
        mask=gold_pixels(np.asarray(rgba.convert("HSV")))&(np.asarray(rgba.getchannel("A"))>0)
        for key in allowed:
            for box in entries[key]:
                section(mask,rect(box)).fill(False)
        counts[file]=int(mask.sum())
    return counts


def objects_contrast(output,sheet,stage,plates,palette):
    from sprite_audit import crop, edges
    props=Image.open(output/"props.webp").convert("RGBA")
    note=crop(props,sheet["props"]["goldNote"][0])
    pixels=np.asarray(note)
    rim=edges(note)
    inside=(pixels[:,:,3]>0)&~rim
    face=rgbhex(np.median(pixels[inside,:3],axis=0))
    outline=rgbhex(np.median(pixels[rim,:3],axis=0))
    x,y,w,h=rect(stage["you"]["golds"])
    bg=rgbhex(np.median(section(np.asarray(plates["dark"]),(x+(w-26)//2,y+(h-20)//2,26,20)),axis=(0,1)))
    metrics={"noteOutline":contrast(face,outline),"noteDeskDark":contrast(face,bg),
             "crossOutline":contrast(next(p["light"] for p in palette["marks"] if p["key"]=="cross"),
                                     palette["outline"]["light"])}
    checks=metrics["noteOutline"]>=4.5 and metrics["noteDeskDark"]>=3 and metrics["crossOutline"]>=3
    return dict(passed=checks,contrast=metrics)


def pixel_luminance(values):
    channels=np.asarray(values,dtype=np.float64)/255
    linear=np.where(channels<=.04045,channels/12.92,((channels+.055)/1.055)**2.4)
    return linear @ np.array([.2126,.7152,.0722])


def silhouette_contrasts(output, sheet, plates, palette, boxes):
    from sprite_audit import crop, edges
    samples = {theme: {key: luminance(rgbhex(np.median(section(np.asarray(plate),box),axis=(0,1))))
                       for key,box in boxes.items()}
               for theme,plate in plates.items()}
    ratios = {}
    for name, states in sheet["states"].items():
        path = output/f"char-{name}.webp"
        if not path.exists():
            continue
        atlas = Image.open(path).convert("RGBA")
        for state, row in states.items():
            for number, box in enumerate(row["frames"]):
                frame = crop(atlas,box)
                contour = np.asarray(frame)[edges(frame),:3]
                for theme, backgrounds in samples.items():
                    grade = palette["nightGrade"] if theme == "dark" else (1,1,1)
                    rim = float(np.median(pixel_luminance(np.rint(contour*grade)))) if len(contour) else 1.
                    for key, bg in backgrounds.items():
                        ratios[f"{name}.{state}.{number}.{theme}.{key}"] = (max(bg,rim)+.05)/(min(bg,rim)+.05)
    return dict(passed=all(ratio >= 3 for ratio in ratios.values()),ratios=ratios)


def lighting_match(output,sheet,stage,plates,palette):
    from sprite_audit import crop
    actor=Image.open(output/"char-ox.webp").convert("RGBA")
    sit=sheet["states"]["ox"]["sit"]
    stand_in=crop(actor,sit["frames"][0])
    # For an independent laptop layer, sample the shirt below the muzzle and above the wrists.
    fixed_laptop = "frame" in stage["members"]["laptop"]
    chest=np.s_[82:102,43:106] if fixed_laptop or "foreground" in sit.get("deskContact",{}) else np.s_[72:106,30:110]
    core=np.asarray(stand_in)[chest]
    pixels=core[:,:,:3][core[:,:,3]>0]
    x,y,w,_=rect(stage["members"]["desks"][1])
    table=(x+49,y+13,w-58,14)
    light=float(pixel_luminance(pixels).mean()/pixel_luminance(section(np.asarray(plates["light"]),table)).mean())
    shade=pixels*np.asarray(palette["nightGrade"])
    dark=float(pixel_luminance(shade).mean()/pixel_luminance(section(np.asarray(plates["dark"]),table)).mean())
    return dict(passed=abs(dark/.74-1)<=.1 and abs(dark/light-1)<=.1,
                light=light,dark=dark,reference=.74)


def room_gates(rooms, approved, reference):
    from prep import BOTTOM_WOOD, RUG_SIDES, TOP_WOOD, atlas_crop
    from room_edge_repair import protected_digest
    from room_material_audit import AISLES, surface
    from sprites import lab

    measured = {name: {"passed": True} for name in ("R8", "R8b", "R8c", "R9")}
    reference = Image.open(reference).convert("RGB").resize((960, 540), Image.Resampling.BOX)
    wood_energy = {
        theme: np.mean([surface(atlas_crop(room.room_atlas, room.sheet["rooms"][theme][part]).crop(box))[1]
                        for part, box in (("top", TOP_WOOD), ("bottom", BOTTOM_WOOD))])
        for theme, room in rooms.items()
    }
    reference_energy = surface(reference.crop((310, 448, 638, 531)))[1]
    for theme, room in rooms.items():
        eight = room.empty_desks(8, decor=True)
        sha = hashlib.sha256(eight.tobytes()).hexdigest()
        base = approved[theme]
        exact = eight.size == (base["width"], base["height"]) and sha == base["sha256"]
        upper = (0, 0, 960, 384)
        if "protectedSha256" in base:
            protected = protected_digest(eight) == base["protectedSha256"]
            measured["R8"][theme] = {"passed": protected, "sha256": sha, "exactBeforeEdgeRepair": exact}
            upper_match = {str(d): protected_digest(room.empty_desks(d, decor=True).crop(upper))
                           == base["protectedUpperSha256"] for d in range(9, 21)}
        else:
            measured["R8"][theme] = {"passed": exact, "sha256": sha}
            upper_match = {str(d): hashlib.sha256(room.empty_desks(d, decor=True).crop(upper).tobytes()).hexdigest()
                           == base["upperSha256"] for d in range(9, 21)}
        measured["R8b"][theme] = {"passed": all(upper_match.values()), "layouts": upper_match}
        delta_by_seat = []
        for d, indices in ((1, range(1, 4)), (5, range(5, 8))):
            # Ground layer audit excludes foreground props and decorative overlays.
            current = room.stage["layouts"][str(d)]
            rendered = room.empty_desks(d, foreground=False)
            shell = room.shell(current)
            for i in indices:
                box = pod_boxes()[i]
                first, second = (lab(im.crop(box).convert("RGB")) for im in (rendered, shell))
                delta = float(np.linalg.norm(first - second, axis=-1).max())
                delta_by_seat.append({"layout": d, "slot": i, "deltaE": delta})
        measured["R8c"][theme] = {"passed": all(item["deltaE"] <= 2 for item in delta_by_seat),
                                  "slots": delta_by_seat}

        longest = room.empty_desks(20, decor=True)
        planned = room.stage["layouts"]["20"]
        shell = room.shell(planned)
        room.decorate(shell, planned, part="decor.rugJoin")
        rug = shell.crop((RUG_SIDES[0][0], 0, RUG_SIDES[1][1], shell.height))
        rgb = lab(rug.convert("RGB"))
        edges = gradient(rug)
        seams = []
        start = room.stage["room"]["top"]["h"]
        step = room.stage["room"]["mid"]["h"]
        for y in range(start, start + planned["dy"] + 1, step):
            delta_e = float(np.linalg.norm(rgb[y] - rgb[y - 1], axis=-1).mean())
            near = np.concatenate((edges[y - 9:y - 1], edges[y + 1:y + 9]))
            seam_density = float(edges[y - 1:y + 1].mean() / near.mean())
            seams.append({"row": y, "deltaE": delta_e, "edgeRatio": seam_density})
        sample = longest.crop((0, start, 960, start + step))
        old_reference = reference.crop((0, start - step, 960, start))
        full_scene_density = float((gradient(sample) >= EDGE).mean() / (gradient(old_reference) >= EDGE).mean())
        energies = [surface(shell.crop((x0, start + y0, x1, start + y1)))[1] for x0, y0, x1, y1 in AISLES]
        # Compare the wood itself at the native room scale. The full A plate
        # also contains chair, pet and desk outlines that are absent in aisles.
        normalized_reference = reference_energy * wood_energy[theme] / wood_energy["light"]
        material_ratio = float(np.mean(energies) / normalized_reference)
        measured["R9"][theme] = {"passed": material_ratio >= .90 and all(
            seam["deltaE"] <= 6 and seam["edgeRatio"] <= 1.2 for seam in seams),
            "seams": seams, "midWoodEnergyRatio": material_ratio, "fullSceneDensityRatio": full_scene_density}
    for result in measured.values():
        result["passed"] = all(result[theme]["passed"] for theme in rooms)
    return measured


def rug_border_gate(rooms):
    from prep import RUG_SIDES
    from sprites import lab

    measured = {}
    for theme, room in rooms.items():
        # The embroidered edge is less yellow than the daylight wood and more
        # yellow than the night wood. Compare against the adjacent inner floor.
        sign, minimum = (-1, 8) if theme == "light" else (1, 10)
        top = room.stage["room"]["top"]["h"]
        pitch = room.stage["room"]["mid"]["h"]
        layouts = {}
        for number, layout in room.stage["layouts"].items():
            bottom = top + layout["dy"]
            first = top - 24
            shell = room.shell(layout).crop((48, first, 746, bottom + 16))
            pixels = np.asarray(shell)
            colors = lab(shell.convert("RGB"))
            chroma = colors[:, :, 2]
            sides = {}
            seams = range(top, bottom + 1, pitch)
            for name, (x, right) in zip(("left", "right"), RUG_SIDES, strict=True):
                lane = slice(x - 48, right - 48)
                same_column_rows = 0
                motif = pixels[:24, lane]
                indices = np.arange(8, pitch - 8)
                for y in range(top, bottom, pitch):
                    actual = pixels[y - first + indices, lane]
                    same_column_rows += int(np.all(actual == motif[indices % len(motif)], axis=(1, 2)).sum())
                joins = {y: float(np.linalg.norm(colors[y - first, lane] - colors[y - first - 1, lane], axis=1).mean())
                         for y in seams}
                sides[name] = {"sameColumnRows": same_column_rows, "joinDeltaE": joins}
            edge_start = bottom - first
            closure = slice(74 - 48, 720 - 48)
            inside = np.median(chroma[edge_start:edge_start + 6, closure], axis=0)
            bottom_score = (sign * (chroma[edge_start + 6:edge_start + 16, closure] - inside)).max(axis=0)
            bottom_blocks = [(i + 74, float(np.median(bottom_score[i:i + 8])))
                             for i in range(0, len(bottom_score), 8)]
            holes = [i for i, score in bottom_blocks if score < minimum]
            # A two-band room keeps the approved top-to-bottom weave transition.
            join_limit = 6 if layout["mid"] else 10
            layouts[number] = {"passed": not holes and all(
                entry["sameColumnRows"] == (pitch - 16) * layout["mid"]
                and max(entry["joinDeltaE"].values()) <= join_limit for entry in sides.values()),
                               "sides": sides, "bottomMinChroma": min(score for _, score in bottom_blocks),
                               "bottomBrokenBlocks": holes}
        measured[theme] = {"passed": all(layout["passed"] for layout in layouts.values()), "layouts": layouts}
    return {"passed": all(theme["passed"] for theme in measured.values()), "themes": measured}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--stdout", action="store_true")
    parser.add_argument("--reference", type=Path)
    parser.add_argument("--desk-laptop", action="store_true",
                        help="replay the laptop and desk coverage checks against the composed office")
    parser.add_argument("--actions", action="store_true", help="measure the five desk gestures against the ox")
    parser.add_argument("--plates", type=Path, default=OUTPUT)
    parser.add_argument("--parameters", type=Path, default=SOURCE)
    parser.add_argument("--palette", type=Path, default=OUTPUT/"palette.json")
    parser.add_argument("--save", type=Path, default=SOURCE / "audit.json")
    args = parser.parse_args()
    office, sheet = read(args.plates,"office.json"), read(args.plates,"sheet.json")
    palette = json.loads(args.palette.read_text())
    themes = ("light", "dark")
    if args.actions:
        from action_audit import action_gate

        measured = action_gate(args.plates, sheet, read(args.parameters, "prep.json")["actionMarks"])
        print(json.dumps(measured, indent=1))
        return not measured["passed"]
    if args.desk_laptop:
        from sprite_audit import desk_laptop_gate

        rooms = {theme: RoomArt(args.plates, theme) for theme in themes}
        measured = desk_laptop_gate(args.plates, rooms, sheet, palette)
        print(json.dumps(measured, indent=1))
        return not measured["passed"]
    if args.reference is None:
        parser.error("--reference is required for the full asset audit")
    prep = read(args.parameters,"prep.json")
    rooms = None
    if "layouts" in office["stage"]:
        stage = office["stage"]
        rooms = {theme: RoomArt(args.plates, theme) for theme in themes}
        plates = {theme: room.empty_desks(8).convert("RGB") for theme, room in rooms.items()}
        current = stage["layouts"]["8"]
        office["stage"] = located_stage(stage, current)
        office["occluders"] = [
            [[(x + seat["x"], y + seat["y"]) for x, y in polygon]
             for polygon in stage["pods"][seat["pod"]]["occluder"]] for seat in current["seats"]
        ]
    else:
        plates = {theme: Image.open(args.plates / f"office-{theme}.webp").convert("RGB") for theme in themes}
    dom, contrasts = theme_samples(office, palette, plates, prep["contrastSampleBoxes"])
    gold = {t: int(gold_pixels(np.asarray(image.convert("HSV"))).sum()) for t,image in plates.items()}
    gates = {"A5": desk_edges(office,plates,prep["alignment"]), "A6":dict(passed=not any(gold.values()),goldPixels=gold),
             "A7": obstacle_check(office,sheet,args.plates), "A8": contrasts,
             "R4":background_density(office,plates["light"],args.reference)}
    if "edgeRepair1206" in prep:
        from room_edge_repair import REPAIR_BOXES

        gates["R4"] = background_density(office, plates["light"], args.reference, REPAIR_BOXES)
    from sprite_audit import measure
    sprites=measure(args.plates,sheet,prep,palette,office["stage"]["members"]["desks"],
                    fixed_laptop="frame" in office["stage"]["members"]["laptop"])
    gates.update(sprites)
    if sprites:
        counts=asset_gold(args.plates,sheet,palette)
        gates["A6"]["assetGold"]=counts
        gates["A6"]["passed"]=gates["A6"]["passed"] and not any(counts.values())
        objects=objects_contrast(args.plates,sheet,office["stage"],plates,palette)
        gates["A8"]["objects"]=objects
        outlines=silhouette_contrasts(args.plates,sheet,plates,palette,prep["contrastSampleBoxes"])
        gates["A8"]["silhouettes"]=outlines
        gates["A8"]["passed"]=gates["A8"]["passed"] and objects["passed"] and outlines["passed"]
        if (args.plates/"char-ox.webp").exists():
            light=lighting_match(args.plates,sheet,office["stage"],plates,palette)
            gates["A8"]["lighting"]=light
            gates["A8"]["passed"]=gates["A8"]["passed"] and light["passed"]
    also = ["audit.py","prep.py","sprites.py","sprite_audit.py"]
    if prep.get("cast") and all("marks" in job for job in prep["cast"].values()):
        from cast_audit import cast_gate

        gates["Cast"] = cast_gate(args.plates, sheet, prep["cast"], palette, plates["dark"], gates["A7"])
        also.extend(("cast.py", "cast_audit.py", "layout_rooms.py"))
    if "actionMarks" in prep:
        from action_audit import action_gate

        gates["C7"] = action_gate(args.plates, sheet, prep["actionMarks"])
        also.append("action_audit.py")
    if "roomSides" in sheet:
        from feedback_assets import feedback_gate

        gates["Feedback1206"] = feedback_gate(args.plates, sheet, rooms)
        also.append("feedback_assets.py")
    audit = {"files": {p.name:digest(p) for p in args.plates.iterdir() if p.is_file()},
             "scripts": {name:digest(Path(__file__).with_name(name)) for name in also},
             "gates": gates, "domSamples":dom}
    if "Cast" in gates:
        audit["castManifest"] = digest(args.parameters / "prep.json")
    if rooms:
        approved = read(args.parameters, "audit.json")["approved8"]
        gates.update(room_gates(rooms, approved, args.reference))
        if "edgeRepair1206" in prep:
            from room_edge_audit import edge_gates

            gates.update(edge_gates(rooms, args.plates, prep["edgeRepair1206"]))
            gates["RugBorder"] = gates["RugAlignment"]
            audit["scripts"].update({name: digest(Path(__file__).with_name(name))
                                     for name in ("room_edge_audit.py", "room_edge_repair.py", "room_window_lighting.py")})
        else:
            gates["RugBorder"] = rug_border_gate(rooms)
        if "roomSides" in sheet:
            from room_material_audit import material_gates

            gates.update(material_gates(rooms, sheet, args.plates))
            audit["scripts"]["room_material_audit.py"] = digest(Path(__file__).with_name("room_material_audit.py"))
        if "frame" in rooms["light"].stage["members"]["laptop"]:
            from sprite_audit import desk_laptop_gate

            gates["DeskLaptop"] = desk_laptop_gate(args.plates, rooms, sheet, palette)
        audit["approved8"] = approved
    if args.stdout:
        print(json.dumps(audit, indent=1))
    else:
        write(args.save, audit)
        print(json.dumps({name:item["passed"] for name,item in gates.items()}))


if __name__ == "__main__":
    raise SystemExit(main())
