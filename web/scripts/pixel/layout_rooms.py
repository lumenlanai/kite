"""Generate the fixed office grid and its walking routes from the v3 design."""

from copy import deepcopy
from itertools import pairwise

ROW_Y = 204
PITCH = 136
COLUMNS = 4
LIMIT = 20
ROOM = {"top": {"h": 398}, "mid": {"h": PITCH}, "bottom": {"h": 142}}
RUG_FIELD = (76, 718)
RUG_JOIN_HEIGHTS = (14, 6)
SLOTS = ((96, 147, 0), (249, 148, 1), (408, 145, 2), (559, 145, 3),
         (84, 154, 1), (245, 152, 3), (406, 148, 0), (559, 151, 2))
BAND_FG = (("lamp", (64, 384, 58, 29)), ("vase", (186, 394, 56, 19)))
BLOCKED = (("leftWall", (0, 30, 47, 510), True), ("rightShelf", (744, 0, 208, 150), False),
           ("hostDesk", (729, 246, 230, 123), False), ("youDesk", (53, 384, 190, 156), False),
           ("cabinet", (648, 416, 273, 124), False), ("plantBL", (0, 380, 75, 160), False))
BAND_BLOCKED = {"youDesk", "cabinet", "plantBL"}
BOTTOM_BAND = ("you", "deliveries", "overflow", "placementZones.Z3", "bandFg")
ROUTES = {"doorway": {"x": 58, "y": 6, "w": 76, "h": 127}, "start": {"x": 96, "y": 133},
          "backAisleY": 149, "laneX": 70, "aisleFromPrev": 78, "walkBody": {"halfW": 30, "h": 142},
          "walkFoot": {"halfW": 12, "depth": 8}, "speed": 80, "maxWalkSeconds": 8,
          "enterStaggerMs": 600, "maxWalkers": 4, "doorHoldMs": 125, "doorClipFrames": 2}


def desk_count(n, on_station):
    return max(1, min(LIMIT, max(n, on_station)))


def slot(i):
    row, column = divmod(i, COLUMNS)
    front = bool(row)
    x, _, desk_set = SLOTS[column + COLUMNS * front]
    return {"x": x, "y": ROW_Y + row * PITCH, "pod": f"{'front' if front else 'rear'}{column}",
            "deskSet": desk_set, "foot": x + 74}


def layout(d, rug_join=False):
    rows = [min(COLUMNS, d - i) for i in range(0, d, COLUMNS)]
    mid = max(0, len(rows) - 2)
    dy = mid * PITCH
    decor = []
    slot_inset = ((23, -38), (15, -39))
    for i in range(d, len(rows) * COLUMNS):
        seat = slot(i)
        variant = i % 2
        dx, dy_inset = slot_inset[variant]
        decor.append({"part": "decor.slot", "variant": variant, "x": seat["x"] + dx, "y": seat["y"] + dy_inset})
    if len(rows) == 1:
        decor.append({"part": "decor.lounge", "variant": 0, "x": 245, "y": ROW_Y + PITCH - 50})
    if mid:
        decor.append({"part": "decor.wing", "variant": 0, "x": 771, "y": 418})
        if rug_join:
            top = ROOM["top"]["h"]
            decor[:0] = [{"part": "decor.rugJoin", "variant": variant, "x": RUG_FIELD[0], "y": y}
                         for variant, y in enumerate((top - RUG_JOIN_HEIGHTS[0], top + dy))]
    return {"rows": rows, "height": 540 + dy, "dy": dy, "seats": [slot(i) for i in range(d)],
            "aisles": [ROUTES["backAisleY"]] + [ROW_Y + i * PITCH + ROUTES["aisleFromPrev"]
                                              for i in range(len(rows) - 1)],
            "decor": decor, "mid": mid}


def route_to(layout, seat, routes=ROUTES):
    row = seat // COLUMNS
    origin = routes["start"]["x"], routes["start"]["y"]
    back = routes["backAisleY"]
    lane = routes["laneX"]
    aisle = layout["aisles"][row]
    points = [origin, (origin[0], back)]
    if row:
        points.extend(((lane, back), (lane, aisle)))
    return [*points, (layout["seats"][seat]["foot"], aisle)]


def facing(a, b):
    if a[0] == b[0]:
        return "front" if a[1] < b[1] else "back"
    return "side"


def approved_seats(members):
    desks = members["desks"]
    if len(desks) != len(SLOTS):
        raise ValueError("approved plate must have eight seats")
    seats = []
    for i, (desk, desk_set) in enumerate(zip(desks, members["deskSetOrder"], strict=True)):
        seat = slot(i)
        if (seat["x"], seat["y"], SLOTS[i][1], seat["deskSet"]) != (
            desk["x"], desk["y"], desk["w"], desk_set
        ):
            raise ValueError(f"approved seat {i} does not match design v3")
        seats.append(seat)
    return seats


def migrate(office, pod_boxes):
    """Keep the approved seat and desk-contact metadata while changing how plates are drawn."""
    result = deepcopy(office)
    stage = result["stage"]
    members = stage["members"]
    approved = approved_seats(members)
    desk_boxes = members.pop("desks")
    obstacles = members.pop("obstacles")
    del members["deskSetOrder"]
    occluders = result.pop("occluders")
    pods = {}
    for i, seat in enumerate(approved):
        x, y, width = seat["x"], seat["y"], desk_boxes[i]["w"]
        x0, y0, x1, y1 = pod_boxes[i]
        pods[seat["pod"]] = {
            "origin": {"x": x0 - x, "y": y0 - y}, "w": x1 - x0, "h": y1 - y0,
            "occluder": [[[px - x, py - y] for px, py in polygon] for polygon in occluders[i]],
            "obstacles": [{**box, "x": box["x"] - x, "y": box["y"] - y} for box in obstacles[i]],
            "floor": [0, -20, width, 69], "deskSet": seat["deskSet"],
        }
    for key in ("xs", "ys"):
        del members[key]
    stage.update(layouts={str(d): layout(d) for d in range(1, LIMIT + 1)}, pods=pods, room=ROOM,
                 bottomBand=list(BOTTOM_BAND),
                 bandFg=[{"part": part, "x": x, "y": y} for part, (x, y, _, _) in BAND_FG],
                 blocked=[{"id": name, "x": x, "y": y, "w": w, "h": h, "wall": wall}
                          for name, (x, y, w, h), wall in BLOCKED])
    result["routes"] = ROUTES
    return result, approved


def sweep(first, last, half_width, height):
    x = min(first[0], last[0]) - half_width
    y = min(first[1], last[1]) - height
    return x, y, abs(last[0] - first[0]) + 2 * half_width, abs(last[1] - first[1]) + height


def route_segments(current, seat, routes):
    return pairwise(route_to(current, seat, routes))
