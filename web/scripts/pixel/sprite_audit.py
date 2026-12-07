"""Measure silhouette edges, identity, pose consistency, and state separation."""

from itertools import combinations, product

import numpy as np
from PIL import Image, ImageDraw

from check import OX_DOOR_WALKS, rect
from sprites import lab, remove_small_regions, silhouette_edge


def crop(image, area):
    x,y,w,h=rect(area)
    return image.crop((x,y,x+w,y+h))


def opacity(image):
    return np.asarray(image.getchannel("A"))==255


def foreground_check(atlas,sheet,desk,depth,device,figure,origin,parts,dom,labels):
    from audit import prop_conflicts, visible_behind_labels
    x,y,w,_=rect(desk)
    px,py=x+device["x"],y+device["y"]
    frame=crop(atlas,sheet["props"][device["part"]][device["frame"]])
    hits=[f"laptop/{key}" for key in prop_conflicts(frame,(px,py),parts)]
    visible=visible_behind_labels(frame,(px,py),labels)
    hits.extend(f"laptop/{key}" for key in prop_conflicts(visible,(px,py),dom))
    if px<x or px+frame.width>x+w or not 0<py+frame.height-y<=depth:
        hits.append("laptop base outside desk")
    if np.count_nonzero(np.asarray(frame)[frame.height//2]) < .45*w:
        hits.append("laptop lid below desk-width minimum")
    a,b=px-origin[0],py-origin[1]
    if "occludesBelow" in device:
        # The lower part of a typing pose belongs behind the upright lid.
        limit=max(0,min(figure.height,y+device["occludesBelow"]-origin[1]))
        figure=figure.crop((0,0,figure.width,limit))
    projected=figure.crop((a,b,a+frame.width,b+frame.height))
    if np.logical_and(np.asarray(frame)>0,np.asarray(projected)>0).any():
        hits.append("laptop overlaps pose")
    return hits


def desk_layers(stage, seat, row, figure, offset, props, sheet, unit, unit_origin, plate):
    """Compose the per-seat canvas in the same order as drawSeatUnit."""
    x, y = seat["x"], seat["y"]
    ax, ay = sheet["grids"]["seat"]["anchor"]
    sx, sy = seat["foot"] - ax + offset[0], y - ay + offset[1]
    members = stage["members"]
    contact = row["deskContact"]
    replacements = contact.get("replaces", [])
    above = max(0, min(figure.height, y - sy))
    below = max(0, min(figure.height - above, y + contact["depth"] - max(sy, y)))
    composed = plate.copy()
    composed.alpha_composite(figure.crop((0, 0, figure.width, above)), (sx, sy))
    clip = Image.new("1", unit.size)
    polygons = ImageDraw.Draw(clip)
    for polygon in stage["pods"][seat["pod"]]["occluder"]:
        points = [(x + px - unit_origin[0], y + py - unit_origin[1]) for px, py in polygon]
        polygons.polygon(points, fill=1)
    composed.alpha_composite(Image.composite(unit, Image.new("RGBA", unit.size), clip), unit_origin)
    composed.alpha_composite(figure.crop((0, above, figure.width, above + below)), (sx, sy + above))

    equipment = [part for part in members["deskSets"][seat["deskSet"]] if part["part"] not in replacements]
    if front := contact.get("foreground"):
        equipment.append(front)
    underlays = [members[label] for label in members["desktopUnderlays"]]
    laptops = Image.new("L", plate.size)
    for item in equipment:
        art = crop(props, sheet["props"][item["part"]][item["frame"]])
        px, py = x + item["x"], y + item["y"]
        for label in underlays:
            lx, ly, lw, lh = rect(label, x - px, y - py)
            art.paste((0, 0, 0, 0), (lx, ly, lx + lw, ly + lh))
        if item["part"] == "laptop":
            laptops.paste(255, (px, py, px + art.width, py + art.height), art.getchannel("A"))
        else:
            laptops.paste(0, (px, py, px + art.width, py + art.height), art.getchannel("A"))
        composed.alpha_composite(art, (px, py))
    return composed, laptops, (sx, sy)


def laptop_integrity(laptops, figure, figure_origin, seat, row, catalog, props, sheet):
    """Check that the fixed laptop is visible at its desk registration and clear of the gesture."""
    reference = Image.new("L", laptops.size)
    projected = crop(props, sheet["props"]["laptop"][catalog.get("frame", 1)]).getchannel("A")
    px, py = seat["x"] + catalog["x"], seat["y"] + catalog["y"]
    reference.paste(projected, (px, py))
    expected = np.asarray(reference) > 0
    drawn = np.asarray(laptops) > 0
    protected = Image.new("L", laptops.size)
    sx, sy = figure_origin
    for bounds in row["deskContact"].get("laptopClearance", []):
        left, top, width, height = bounds
        alpha = figure.getchannel("A").crop((left, top, left + width, top + height))
        protected.paste(alpha, (sx + left, sy + top))
    missing = int(np.count_nonzero(expected & ~drawn))
    extra = int(np.count_nonzero(drawn & ~expected))
    through = int(np.count_nonzero(drawn & (np.asarray(protected) > 0)))
    replaced = "laptop" in row["deskContact"].get("replaces", ())
    return {"passed": not (missing or extra or through or replaced) and bool(expected.any()),
            "expected": int(expected.sum()), "visible": int(drawn.sum()), "missing": missing, "extra": extra,
            "gestureCovered": through, "replaced": replaced}


def desk_surface_coverage(before, after, seat, stage):
    """Count visible character and prop pixels on the same desk plane as desk3."""
    x, y = seat["x"], seat["y"]
    width = stage["pods"][seat["pod"]]["floor"][2]
    height = stage["members"]["deskSurfaceHeight"]
    bounds = (x, y, x + width, y + height)
    changed = np.any(np.asarray(before.crop(bounds)) != np.asarray(after.crop(bounds)), axis=-1)
    tabletop = Image.new("1", (width, height))
    bevel = 3
    left, right, bottom = 1, width - 2, height - 1
    ImageDraw.Draw(tabletop).polygon(
        [(left + bevel, 0), (right - bevel, 0), (right, bevel), (right, bottom - bevel),
         (right - bevel, bottom), (left + bevel, bottom), (left, bottom - bevel), (left, bevel)], fill=1)
    surface = np.asarray(tabletop)
    return float(np.count_nonzero(changed & surface) / np.count_nonzero(surface))


def desk_laptop_gate(output, rooms, sheet, palette):
    """Replay every available seated contact frame at all eight desk types."""
    rows = []
    for theme, room in rooms.items():
        current = room.stage["layouts"]["8"]
        plate = room.empty_desks(8)
        fixtures = [room.pod(seat, "unit") for seat in current["seats"]]
        props = Image.open(output / "props.webp").convert("RGBA")
        if theme == "dark":
            props = night_walk_frame(props, palette["nightGrade"])
        for species, states in sheet["states"].items():
            if species == "raccoon":
                continue  # The host works at the head desk, which has no laptop.
            path = output / f"char-{species}.webp"
            if not path.exists():
                continue
            atlas = Image.open(path).convert("RGBA")
            if theme == "dark":
                atlas = night_walk_frame(atlas, palette["nightGrade"])
            for name, row in states.items():
                if "deskContact" not in row:
                    continue
                frames = states[row["source"]]["frames"] if "source" in row else row["frames"]
                flips = row.get("flip", [False] * len(row["order"]))
                for step, (index, offset, flip) in enumerate(zip(row["order"], row["offsets"], flips, strict=True)):
                    figure = crop(atlas, frames[index])
                    if flip:
                        figure = figure.transpose(Image.Transpose.FLIP_LEFT_RIGHT)
                    for number, (seat, (unit, origin)) in enumerate(zip(current["seats"], fixtures, strict=True)):
                        composed, notebook, position = desk_layers(
                            room.stage, seat, row, figure, offset, props, sheet, unit, origin, plate)
                        result = laptop_integrity(notebook, figure, position, seat, row, room.stage["members"]["laptop"],
                                                  props, sheet)
                        result["deskCoverage"] = desk_surface_coverage(plate, composed, seat, room.stage)
                        result["passed"] = result["passed"] and (name != "work" or result["deskCoverage"] >= .4931)
                        rows.append({"theme": theme, "species": species, "state": name, "step": step,
                                     "frame": index, "seat": number, **result})
    work = [row["deskCoverage"] for row in rows if row["state"] == "work"]
    return {"passed": bool(rows) and all(row["passed"] for row in rows), "checked": len(rows),
            "minWorkDeskCoverage": min(work, default=None),
            "maxGestureOverlap": max((row["gestureCovered"] for row in rows), default=0),
            "failures": [row for row in rows if not row["passed"]]}


def iou(a,b):
    return float((a & b).sum()/max(1,(a | b).sum()))


def edges(image):
    return silhouette_edge(opacity(image))


def edge_metrics(image):
    alpha=np.asarray(image.getchannel("A"))
    solid=alpha==255
    tidy=solid.copy()
    remove_small_regions(tidy,True)
    remove_small_regions(tidy,False)
    perimeter=edges(image)
    rgba=np.asarray(image)
    color=lab(rgba[:,:,:3])[perimeter]
    key=lab([255,0,255])
    if not len(color):
        return dict(passed=False,dark=0,clearance=0)
    fraction=float((color[:,0]<=40).mean())
    clearance=float(np.linalg.norm(color-key,axis=1).min())
    return dict(passed=bool(np.isin(alpha,(0,255)).all() and np.array_equal(tidy,solid)
                            and fraction>=.85 and clearance>=25),dark=fraction,clearance=clearance,
                binary=bool(np.isin(alpha,(0,255)).all()),clean=bool(np.array_equal(tidy,solid)))


def visible(image):
    if image.height==128:
        return np.s_[28:108,10:118]
    # Walk cells retain the fixed shoe anchor as their exposed area ends above the lap.
    box=image.getbbox()
    y=box[1]
    view=round((box[3]-y)*.80)
    return np.s_[y:y+view,18:78]


def hue_values(image):
    return np.asarray(image.convert("HSV")).astype(np.int32)


def histogram(image,region):
    pixels=hue_values(image)[region][opacity(image)[region]]
    ids=pixels[:,0]*18//256*3+pixels[:,2]*3//256
    counts=np.bincount(ids,minlength=54)
    return counts/counts.sum()


def color_parts(image,costume,region):
    hsv=hue_values(image)[region]
    lab_colors=lab(np.asarray(image)[:,:,:3])
    solid=opacity(image)[region]
    vest=(np.asarray(costume)==1)&opacity(image)
    hair=solid&(hsv[:,:,0]<42)&(hsv[:,:,1]>=26)&(hsv[:,:,1]<155)&(hsv[:,:,2]>=160)
    means={}
    if vest.any():
        means["coat"]=lab_colors[vest].mean(axis=0)
    if hair.any():
        means["fur"]=lab_colors[region][hair].mean(axis=0)
    return means,int(vest.sum()),int(opacity(image).sum())


def color_metrics(identity,image,bmask,mask,desk_contact=False,upper_body=False):
    base_view,view=visible(identity),visible(image)
    base,base_coat,base_visible=color_parts(identity,bmask,base_view)
    colors,area,visible_area=color_parts(image,mask,view)
    changes={k:float(np.linalg.norm(base[k]-colors[k])) for k in ("coat","fur") if k in base and k in colors}
    density_area=area/max(1,base_coat)
    if image.height!=128:
        density_area=(area/max(1,visible_area))/(base_coat/max(1,base_visible))
    sample=np.s_[28:90,10:118]
    a,b=(sample,sample) if upper_body else (base_view,view)
    intersection=float(np.minimum(histogram(identity,a),histogram(image,b)).sum())
    cloth_visible = area >= 36 if desk_contact else .75 <= density_area <= 1.25
    return dict(passed=intersection>=.80 and len(changes)==2 and all(v<=8 for v in changes.values())
                and cloth_visible,intersection=intersection,deltaE=changes,clothesRatio=density_area,
                clothesPixels=area)


def centroid(mask):
    return float(np.where(mask)[1].mean())


def pose_metrics(reference,image,action,head,ref_head):
    a,b=opacity(reference),opacity(image)
    half=slice(0,64) if action in ("raise","stretch") else slice(None)
    overlap=iou(a[70:108,half],b[70:108,half])
    head_size=(head[2]-head[0],head[3]-head[1])
    canonical_size=(ref_head[2]-ref_head[0],ref_head[3]-ref_head[1])
    dimensions=all(abs(x-y)<=4 for x,y in zip(head_size,canonical_size))
    exposed=108-head[1]
    allowable=exposed<=84 if action in ("doze","slump") else 76<=exposed<=84
    return dict(passed=bool(overlap>=.85 and dimensions and allowable),
                lowerIoU=overlap,headSize=head_size,exposed=exposed)


def contact_pose_metrics(reference,image,action,head,ref_head,depth,desks):
    metrics=pose_metrics(reference,image,action,head,ref_head)
    canonical_size=(ref_head[2]-ref_head[0],ref_head[3]-ref_head[1])
    consistent=all(abs(a-b)<=.22*b for a,b in zip(metrics["headSize"],canonical_size,strict=True))
    reached=image.getbbox()[3]-108
    lowered=metrics["exposed"]<=69 if action=="doze" else metrics["exposed"]<=84
    ratio=None
    if action=="work":
        # Below the muzzle and above the laptop lid, from sleeve to sleeve.
        x=np.flatnonzero(opacity(image)[84])
        ratio=float((x[-1]-x[0])/max(d["w"] for d in desks))
    metrics.update(passed=bool(consistent and lowered and 2<=reached<=depth
                               and (ratio is None or ratio>=.40)),
                   deskReach=reached,shoulderToWidestDesk=ratio)
    return metrics


def planted_center(image):
    return centroid(opacity(image)[104:115,:58])


def contact_anchor_metrics(frame, action, depth):
    solid=opacity(frame)
    reserve_empty=action in ("raise","stretch") or not solid[:28].any()
    plane=frame.getbbox()[3]-108
    return dict(passed=bool(reserve_empty and 2<=plane<=depth),
                contactDepth=plane,forearmCenter=planted_center(frame),reserveClear=bool(reserve_empty))


def anchor_metrics(reference,image,action):
    solid=opacity(image)
    if action=="walk":
        center=centroid(solid)
        row=image.getbbox()[3]-1
        return dict(passed=abs(center-48)<=3 and row==142,center=center,row=row)
    stable=opacity(reference)
    delta=abs(centroid(stable[60:108])-centroid(solid[60:108]))
    width_delta=abs(int(stable[107].sum())-int(solid[107].sum()))
    reserve_empty=action in ("raise","stretch") or not solid[:28].any()
    return dict(passed=bool(delta<=2 and width_delta<=4 and reserve_empty),
                centerDelta=delta,widthDelta=width_delta,reserveClear=bool(reserve_empty))


def state_metrics(frames):
    stable=frames["work"][0]
    sample=np.s_[28:108,10:118]
    base=opacity(stable)[sample]
    targets=(("raise",1,500,10),("doze",0,375,0),("slump",0,225,-8))
    result={}
    for action,i,threshold,change in targets:
        image=frames[action][i]
        delta=int((base^opacity(image)[sample]).sum())
        moved=stable.getbbox()[1]-image.getbbox()[1]
        moves=(moved>=change if action=="raise" else moved<=change if action=="slump" else True)
        result[action]=dict(passed=delta>=threshold and moves,change=delta,headDisplacement=moved)
    return result


def color_variant(image,mask,target):
    if target is None:
        return image
    hsv=np.array(image.convert("HSV"))
    flags=np.asarray(mask)
    for index,key in ((1,"clothes"),(2,"accessory")):
        match=flags==index
        if not match.any():
            continue
        color=Image.new("RGB",(1,1),target[key]).convert("HSV").getpixel((0,0))
        sat=hsv[:,:,1][match].astype(float)
        hsv[:,:,0][match]=color[0]
        hsv[:,:,1][match]=np.clip(sat-sat.mean()+color[1],0,255)
    output=Image.frombytes("HSV",image.size,hsv.tobytes()).convert("RGBA")
    output.putalpha(image.getchannel("A"))
    return output


def variant_metrics(base,costume,targets):
    body=visible(base)
    color_ref,_,_=color_parts(base,costume,body)
    output={}
    for i,target in enumerate(targets):
        image=color_variant(base,costume,target)
        colors=lab(np.asarray(image)[body][:,:,:3])
        sample=np.asarray(costume)[body]
        distances={}
        for source,name in ((1,"coat"),(2,"scarf")):
            found=sample==source
            distances[name]=float(np.linalg.norm(colors[found].mean(axis=0)-color_ref["fur"]))
        output[f"variant.{i}"]=dict(passed=all(v>=15 for v in distances.values()),deltaE=distances)
    return output


SEATED_FACE = np.s_[55:79, 57:95]


def door_walk_histogram(image):
    region = visible(image)
    hue, saturation, value = hue_values(image)[region][opacity(image)[region]].T
    brightness = value * 3 // 256
    hue_band = hue * 18 // 256
    # Hue is unstable for near-black and neutral pixels. Keep them in their own bins.
    hue_band[(brightness == 0) | (saturation < 24)] = 18
    bins = np.bincount(hue_band * 3 + brightness, minlength=57).reshape(19, 3) / len(hue)
    chroma = bins[:18]
    # Share half of each chromatic bin with its immediate neighbours on the hue wheel.
    bins[:18] = (2 * chroma + np.roll(chroma, 1, axis=0) + np.roll(chroma, -1, axis=0)) / 4
    return bins


def dark_eye_pixels(frame, boxes):
    pixels = np.asarray(frame)
    dark = (pixels[:, :, 3] == 255) & (lab(pixels[:, :, :3])[:, :, 0] <= 40)
    return [int(dark[y:b, x:r].sum()) for x, y, r, b in boxes]


def night_walk_frame(frame, gain):
    rgba = np.array(frame)
    rgba[:, :, :3] = np.rint(rgba[:, :, :3] * gain).astype(np.uint8)
    return Image.fromarray(rgba)


def walk_dimensions(frame, marks):
    """Measure the cheek outline below the ears and the upper sleeve caps."""
    solid = opacity(frame)
    left, top, right, bottom = frame.getbbox()
    crown, jaw = marks["headY"]
    cheek_top, cheek_bottom = marks["cheeksY"]
    (shoulder_left, left_y), (shoulder_right, right_y) = marks["shoulders"]
    valid = (top <= crown < cheek_top < cheek_bottom <= jaw < min(left_y, right_y)
             and max(left_y, right_y) < bottom
             and left <= shoulder_left < shoulder_right < right
             and solid[left_y, shoulder_left]
             and solid[right_y, shoulder_right])
    if not valid:
        raise ValueError("C5 head or shoulder landmarks outside the figure")
    cheek_widths = []
    for row in solid[cheek_top:cheek_bottom]:
        x = np.flatnonzero(row)
        if len(x) and row[x[0]:x[-1] + 1].all():
            cheek_widths.append(int(x[-1] - x[0] + 1))
    if not cheek_widths:
        raise ValueError("C5 cheek band must contain a continuous head outline")
    return dict(headWidth=max(cheek_widths), headHeight=jaw - crown,
                shoulderWidth=shoulder_right - shoulder_left + 1, height=bottom - top)


def walk_ratios(size):
    return dict(headAspect=size["headWidth"] / size["headHeight"],
                headToBody=size["headHeight"] / size["height"],
                shouldersToBody=size["shoulderWidth"] / size["height"])


def measure_door_walks(states, masks, head, palette, proportions):
    directions = ("walk", *OX_DOOR_WALKS)
    groups = {key: states[key] for key in directions}
    empty = [f"{key}.{i}" for key, frames in groups.items() for i, frame in enumerate(frames)
             if frame.getbbox() is None]
    if empty:
        return dict(passed=False, emptyFrames=empty)
    identity = states["sit"][0]
    identity_mask = masks["sit"][0]
    identity_head = (head[2] - head[0], head[3] - head[1])
    sit_face = histogram(identity, SEATED_FACE)
    reference = proportions["reference"]
    baseline = walk_ratios(reference["dimensions"])
    side_heights = [frame.getbbox()[3] - frame.getbbox()[1] for frame in groups["walk"]]
    face = proportions["frontFace"]
    x, y, right, bottom = face
    face_region = np.s_[y:bottom, x:right]
    eye_boxes = proportions["eyeBoxes"]
    geometry = {}
    for key, frames in groups.items():
        samples = []
        for i, frame in enumerate(frames):
            sample = anchor_metrics(identity, frame, "walk")
            sample["height"] = frame.getbbox()[3] - frame.getbbox()[1]
            if key in OX_DOOR_WALKS:
                marks = proportions[key][i]
                dimensions = walk_dimensions(frame, marks)
                ratios = walk_ratios(dimensions)
                errors = {name: abs(value / baseline[name] - 1) for name, value in ratios.items()}
                height_error = abs(dimensions["height"] - side_heights[i])
                proportions_passed = max(errors.values()) <= .05 and height_error <= 2
                sample["proportions"] = dict(dimensions=dimensions, ratios=ratios, relativeError=errors,
                                             sideHeightDifference=height_error, passed=proportions_passed)

                # Include the horns and ears for the existing A3 head envelope.
                left, top, right, bottom = frame.getchannel("A").crop((0, 0, frame.width, marks["headY"][1])).getbbox()
                size = (right - left, bottom - top)
                head_matches = all(abs(a - b) <= .22 * b for a, b in zip(size, identity_head, strict=True))
                vest = np.array(masks[key][i])
                vest[109:] = 0
                materials = color_metrics(identity, frame, identity_mask, Image.fromarray(vest), True)["deltaE"]
                colors_match = set(materials) == {"coat", "fur"} and max(materials.values()) <= 8
                sample.update(passed=sample["passed"] and head_matches and colors_match and proportions_passed,
                              headSize=size, materialDeltaE=materials)
                if key == "walkFront":
                    walk_face = histogram(frame, face_region)
                    face_score = float(np.minimum(sit_face, walk_face).sum())
                    sample["faceIntersection"] = face_score
                    sample["passed"] = sample["passed"] and face_score >= .80
            samples.append(sample)
        span = max(s["row"] for s in samples) - min(s["row"] for s in samples)
        cycle_shift = max(abs(samples[i - 1]["center"] - s["center"]) for i, s in enumerate(samples))
        geometry[key] = dict(passed=span <= 1 and cycle_shift <= 2 and all(s["passed"] for s in samples),
                             soleRowSpan=span, maxCenterShift=cycle_shift, frames=samples)

    themes = {"light": groups}
    if palette:
        gain = palette["nightGrade"]
        themes["dark"] = {key: [night_walk_frame(frame, gain) for frame in frames]
                          for key, frames in groups.items()}
    measurements = {}
    for theme, views in themes.items():
        histograms = {key: [door_walk_histogram(frame) for frame in frames] for key, frames in views.items()}
        scores = {}
        for left, right in combinations(directions, 2):
            values = [float(np.minimum(a, b).sum()) for a, b in product(histograms[left], histograms[right])]
            scores[f"{left}/{right}"] = dict(min=min(values), max=max(values))
        eyes = {key: [dark_eye_pixels(frame, eye_boxes) for frame in views[key]] for key in OX_DOOR_WALKS}
        front_has_eyes = all(all(pair) for pair in eyes["walkFront"])
        back_has_no_eyes = all(not any(pair) for pair in eyes["walkBack"])
        score_passed = all(score["min"] >= .80 for score in scores.values())
        measurements[theme] = dict(passed=front_has_eyes and back_has_no_eyes and score_passed,
                                   darkEyePixels=eyes, pairwiseIntersection=scores)
    passed = all(value["passed"] for value in (*geometry.values(), *measurements.values()))
    return dict(passed=passed, eyeBoxes=eye_boxes, identityHeadSize=identity_head,
                proportionReference=reference | {"ratios": baseline}, geometry=geometry, themes=measurements)


def measure(output,sheet,config,palette=None,desks=None,fixed_laptop=False):
    job=config.get("sprites")
    if not job or not (output/f"char-{job['id']}.webp").exists():
        return {}
    name=job["id"]
    art=Image.open(output/f"char-{name}.webp").convert("RGBA")
    masks=Image.open(output/f"char-{name}-mask.png")
    props=Image.open(output/"props.webp").convert("RGBA")
    states={key:[crop(art,d) for d in row["frames"]] for key,row in sheet["states"][name].items()}
    mask_states={key:[crop(masks,d) for d in row["frames"]] for key,row in sheet["states"][name].items()}
    base=states["sit"][0]
    bmask=mask_states["sit"][0]
    head=job["states"]["sit"][0]["head"]
    rows=sheet["states"][name]
    desk_cast=bool(rows["sit"].get("deskContact"))
    tests={f"A{n}":{} for n in (1,2,3,4,9)}
    for action,frames in states.items():
        if name == "ox" and action in OX_DOOR_WALKS:
            continue
        centers=[]
        desk_contact=rows[action].get("deskContact")
        for i,frame in enumerate(frames):
            label=f"{name}.{action}.{i}"
            tests["A1"][label]=edge_metrics(frame)
            actor_mask=mask_states[action][i]
            upper_body=bool(desk_contact and (fixed_laptop or "foreground" in desk_contact))
            colors=color_metrics(base,frame,bmask,actor_mask,desk_cast,upper_body)
            if desk_cast and action=="walk":
                walking=color_metrics(states["walk"][0],frame,mask_states["walk"][0],actor_mask,True)
                colors["walkingIntersection"]=walking["intersection"]
                colors["passed"]=walking["passed"] and len(colors["deltaE"])==2 and max(colors["deltaE"].values())<=8
            tests["A2"][label]=colors
            if desk_contact:
                depth=desk_contact["depth"]
                tests["A4"][label]=contact_anchor_metrics(frame,action,depth)
                tests["A3"][label]=contact_pose_metrics(base,frame,action,job["states"][action][i]["head"],head,depth,desks)
                centers.append(planted_center(frame))
            elif action!="walk":
                tests["A4"][label]=anchor_metrics(base,frame,action)
                tests["A3"][label]=pose_metrics(base,frame,action,job["states"][action][i]["head"],head)
                centers.append(centroid(opacity(frame)[60:108]))
            else:
                tests["A4"][label]=anchor_metrics(base,frame,action)
                centers.append(centroid(opacity(frame)))
        if len(centers)>1:
            delta=max(abs(a-b) for a,b in zip(centers,centers[1:]))
            tests["A4"][f"{name}.{action}.sequence"]=dict(passed=delta<=2,centerDelta=delta)
    for key,regions in config["props"].items():
        for i,box in enumerate(sheet["props"][key]):
            tests["A1"][f"{key}.{i}"]=edge_metrics(crop(props,box))
    tests["A9"]=state_metrics(states)
    if palette:
        tests["A9"].update(variant_metrics(base,bmask,palette["variants"][name]))
    result = {key:dict(passed=all(row["passed"] for row in rows.values()),items=rows) for key,rows in tests.items()}
    if name == "ox" and all(key in states for key in OX_DOOR_WALKS):
        result["C5"] = measure_door_walks(states, mask_states, head, palette, config["doorWalkProportions"])
    return result
