"""Prepare alpha cutouts and pack sprite and prop atlases."""

from pathlib import Path

import numpy as np
from PIL import Image, ImageDraw, ImageFilter, ImageOps

from check import digest, rect
from prep import protect_gold, webp


def lab(rgb):
    rgb = np.asarray(rgb, dtype=np.float32) / 255
    linear = np.where(rgb <= 0.04045, rgb / 12.92, ((rgb + 0.055) / 1.055) ** 2.4)
    matrix = np.array([[0.4124564, 0.3575761, 0.1804375],
                       [0.2126729, 0.7151522, 0.0721750],
                       [0.0193339, 0.1191920, 0.9503041]], dtype=np.float32)
    xyz = (linear @ matrix.T) / np.array([0.95047, 1, 1.08883], dtype=np.float32)
    x, y, z = np.moveaxis(np.where(xyz > 0.008856, np.cbrt(xyz), 7.787 * xyz + 16/116), -1, 0)
    return np.stack((116*y - 16, 500*(x-y), 200*(y-z)), axis=-1)


def cutout(image, matte=None):
    rgb = np.asarray(image.convert("RGB"))
    edges = np.concatenate((rgb[0], rgb[-1], rgb[:, 0], rgb[:, -1]))
    key = lab(np.median(edges, axis=0) if matte is None else matte)
    distance = np.linalg.norm(lab(rgb) - key, axis=-1)
    connected = Image.fromarray(np.where(distance <= 10, 255, 0).astype(np.uint8))
    connected = ImageOps.expand(connected, border=1, fill=255)
    ImageDraw.floodfill(connected, (0, 0), 128)
    background = np.asarray(connected)[1:-1, 1:-1] == 128
    adjacent = np.asarray(Image.fromarray(background).filter(ImageFilter.MaxFilter(3)))
    alpha = ~(background | (adjacent & (distance < 25)) | (distance <= 10))
    result = image.convert("RGBA")
    result.putalpha(Image.fromarray(alpha.astype(np.uint8) * 255))
    return result


def remove_small_regions(mask, state):
    visited = np.zeros(mask.shape, dtype=bool)
    height, width = mask.shape
    for y, x in zip(*np.where(mask == state)):
        if visited[y, x]:
            continue
        visited[y, x] = True
        pixels = [(y, x)]
        for yy, xx in pixels:
            for dy, dx in ((-1, 0), (1, 0), (0, -1), (0, 1)):
                v, u = yy + dy, xx + dx
                if 0 <= v < height and 0 <= u < width and not visited[v, u] and mask[v, u] == state:
                    visited[v, u] = True
                    pixels.append((v, u))
        if len(pixels) <= 2:
            for yy, xx in pixels:
                mask[yy, xx] = not state


def finalize(image, snap=True):
    rgba = np.array(image.convert("RGBA"))
    mask = rgba[:, :, 3] >= 128
    remove_small_regions(mask, True)
    remove_small_regions(mask, False)
    if snap:
        colors = lab(rgba[:, :, :3])
        opaque = np.pad(mask, 1)
        nearby = np.lib.stride_tricks.sliding_window_view(np.pad(colors, ((1, 1), (1, 1), (0, 0))), (3, 3), axis=(0, 1))
        nearby = nearby.reshape(*mask.shape, 3, 9).transpose(0, 1, 3, 2)[mask]
        eligible = np.lib.stride_tricks.sliding_window_view(opaque, (3, 3)).reshape(*mask.shape, 9)[mask]
        rgb = rgba[:, :, :3]
        rgb_nearby = np.lib.stride_tricks.sliding_window_view(np.pad(rgb, ((1, 1), (1, 1), (0, 0))), (3, 3), axis=(0, 1))
        rgb_nearby = rgb_nearby.reshape(*mask.shape, 3, 9).transpose(0, 1, 3, 2)[mask]
        center = colors[mask]
        offsets = nearby - center[:, None, :]
        distance = np.where(eligible, np.linalg.norm(offsets, axis=2), -1)
        ends = np.argsort(distance, axis=1)[:, -2:]
        ids = np.arange(len(center))
        first, second = offsets[ids, ends[:, 0]], offsets[ids, ends[:, 1]]
        segment = second - first
        projection = -np.sum(first * segment, axis=1) / np.maximum(1e-6, np.sum(segment ** 2, axis=1))
        line_distance = np.linalg.norm(first + projection[:, None] * segment, axis=1)
        replace = (distance[ids, ends[:, 0]] >= 6) & (projection > 0) & (projection < 1) & (line_distance <= 6)
        pixels = rgb[mask]
        pixels[replace] = rgb_nearby[ids[replace], ends[replace, 0]]
        rgb[mask] = pixels
    rgba[~mask] = 0
    rgba[:, :, 3] = mask * 255
    return Image.fromarray(rgba)


def asset_sources(parameters, root):
    images = {}
    for key, item in parameters.items():
        path = root / item["file"]
        if digest(path) != item["sha256"]:
            raise ValueError(f"{path.name} checksum differs")
        images[key] = Image.open(path).convert("RGBA")
    return images


def cut_cell(images, entry):
    return cutout(images[entry["source"]].crop(tuple(entry["crop"])), entry.get("matte"))


def premultiplied(image, size):
    return image.convert("RGBa").resize(size, Image.Resampling.BOX)


def silhouette_edge(solid):
    padded=np.pad(solid,1)
    enclosed=padded[:-2,1:-1]&padded[2:,1:-1]&padded[1:-1,:-2]&padded[1:-1,2:]
    return solid&~enclosed


def retain_outline(frame,source,size,offset):
    """Snap averaged edge colors to the corresponding generated contour."""
    rgba=np.array(frame)
    raw=np.asarray(source)
    solid=raw[:,:,3]>=128
    perimeter=Image.fromarray(silhouette_edge(solid)).filter(ImageFilter.MaxFilter(11))
    xy=np.argwhere(np.asarray(perimeter)&solid)
    colors=raw[xy[:,0],xy[:,1],:3]
    lab_colors=lab(colors)
    eligible=(lab_colors[:,0]<=40)&(np.linalg.norm(lab_colors-lab([255,0,255]),axis=1)>=25)
    eligible&=~((lab_colors[:,1]>25)&(lab_colors[:,2]<-8))
    xy,colors=xy[eligible],colors[eligible]
    if not len(xy):
        return frame
    scaled=xy*np.array([size[1]/source.height,size[0]/source.width])+np.array([offset[1],offset[0]])
    for y,x in np.argwhere(silhouette_edge(rgba[:,:,3]==255)):
        if lab(rgba[y,x,:3])[0]<=40:
            continue
        delta=np.sum((scaled-np.array([y+.5,x+.5]))**2,axis=1)
        nearest=delta.argmin()
        if delta[nearest]<=25:
            rgba[y,x,:3]=colors[nearest]
    return Image.fromarray(rgba)


def clamp_gold(image):
    rgb = protect_gold(image.convert("RGB"))
    rgb.putalpha(image.getchannel("A"))
    return rgb


def sprite_cell(image, entry, size):
    at = entry["offset"]
    intermediate = Image.new("RGBa", (size[0]*4,size[1]*4))
    dimensions = entry.get("size")
    if dimensions is None:
        dimensions = tuple(side*entry["scale"] for side in image.size)
    raster = premultiplied(image, tuple(round(side*4) for side in dimensions))
    intermediate.paste(raster, tuple(round(value*4) for value in at))
    logical = intermediate.resize(size, Image.Resampling.BOX)
    return clamp_gold(finalize(logical))


def prop_cell(image, size, name, fill=False):
    bbox = image.getchannel("A").getbbox()
    if bbox is None:
        raise ValueError(f"{name}: empty cutout")
    image = image.crop(bbox)
    if not fill and not name.startswith(("paper.","door.","gold","desk.paper","desk.sticky","desk.pencils")):
        scale = min(size[0]/image.width,size[1]/image.height)
        raster_size = tuple(round(value*scale) for value in image.size)
    else:
        raster_size = size
    layer = Image.new("RGBa",size)
    stage = premultiplied(image,raster_size)
    offset=((size[0]-stage.width)//2,(size[1]-stage.height)//2)
    layer.paste(stage,offset)
    frame = finalize(layer,snap=False)
    frame = retain_outline(frame,image,raster_size,offset)
    return frame if name in ("goldNote","goldHalo") else clamp_gold(frame)


def clothing_mask(frame, region):
    rgba = np.array(frame)
    hue,saturation,value = np.moveaxis(np.asarray(frame.convert("HSV")),-1,0)
    opaque = rgba[:,:,3] == 255
    y = np.arange(frame.height)[:,None]
    cloth = opaque & (y >= region["vestFrom"]) & (hue >= 139) & (hue <= 209) & (saturation >= 18) & (value >= 25) & (value <= 177)
    scarf = opaque & (y >= region["scarfFrom"]) & (y <= region["scarfTo"]) & ((hue < 13) | (hue > 245)) & (saturation >= 88) & (value >= 52)
    if region.get("neck"):
        left,top,right,bottom = region["neck"]
        red,green,blue = np.moveaxis(rgba[:,:,:3].astype(float),-1,0)
        x = np.arange(frame.width)[None,:]
        scarf &= (x>=left)&(x<right)&(y>=top)&(y<bottom)&(red>1.55*green)&(red>1.25*blue)
        torso=rgba[:,:,:3]
        cloth &= torso[:,:,2].astype(float) > 1.10*torso[:,:,1]
    if "screen" in region:
        left,top,right,bottom = region["screen"]
        cloth[top:bottom,left:right] = False
        scarf[top:bottom,left:right] = False
    return Image.fromarray(np.where(cloth,1,np.where(scarf,2,0)).astype(np.uint8))


def new_atlas(sheet, name, mode):
    dimensions = sheet["atlases"][name]
    return Image.new(mode,(dimensions["width"],dimensions["height"]))


def save_mask(layer, path):
    palette = [0,0,0,255,0,0,0,255,0] + [0]*(768-9)
    layer = Image.frombytes("P",layer.size,layer.tobytes())
    layer.putpalette(palette)
    layer.save(path,format="PNG",optimize=True,transparency=0)


def replace_lower_rows(frame, colors, images, entry):
    patch = entry["lowerPatch"]
    image = cut_cell(images, patch)
    image = image.crop(image.getbbox())
    donor = sprite_cell(image, patch, frame.size)
    settings = {key: value for key, value in entry["mask"].items() if key != "screen"}
    donor_mask = clothing_mask(donor, settings)
    y = patch["fromRow"]
    lower = (0, y, frame.width, frame.height)
    frame.paste(donor.crop(lower), (0, y))
    colors.paste(donor_mask.crop(lower), (0, y))


def prepare_sprites(root, output, sheet, config):
    images = asset_sources(config["spriteSources"],root)
    job = config["sprites"]
    identity = job["id"]
    body = new_atlas(sheet,f"char-{identity}.webp","RGBA")
    mask = new_atlas(sheet,f"char-{identity}-mask.png","L")
    props = new_atlas(sheet,"props.webp","RGBA")
    avatars = new_atlas(sheet,"avatars.webp","RGBA")
    for name,entries in config["props"].items():
        for entry,frame_box in zip(entries,sheet["props"][name],strict=True):
            x,y,w,h = rect(frame_box)
            props.paste(prop_cell(cut_cell(images,entry),(w,h),name,entry.get("fill",False)),(x,y))
    for name,entries in job["states"].items():
        frames = sheet["states"][identity][name]["frames"]
        foreground = job.get("desktop",{}).get(name)
        for entry,frame_box in zip(entries,frames,strict=True):
            x,y,w,h = rect(frame_box)
            frame = sprite_cell(cut_cell(images,entry),entry,(w,h))
            colors = clothing_mask(frame,entry["mask"])
            if "lowerPatch" in entry:
                replace_lower_rows(frame, colors, images, entry)
            if foreground:
                a,b,u,v = rect(sheet["props"][foreground["part"]][foreground["frame"]])
                device = props.crop((a,b,a+u,b+v))
                point = foreground["x"], foreground["y"]
                frame.alpha_composite(device,point)
                colors.paste(0,point,device.getchannel("A"))
                frame = clamp_gold(finalize(frame,snap=False))
            body.paste(frame,(x,y))
            mask.paste(colors, (x,y))
    base_x,base_y,_,_ = rect(sheet["states"][identity]["sit"]["frames"][0])
    area = tuple(v+(base_x if i%2==0 else base_y) for i,v in enumerate(job["avatarCrop"]))
    avatar = body.crop(area)
    x,y,w,h = rect(sheet["avatars"][identity])
    avatars.paste(finalize(premultiplied(avatar,(w,h))), (x,y))
    for file, layer in (
        (f"char-{identity}.webp",body),("props.webp",props),("avatars.webp",avatars)
    ):
        if file=="avatars.webp" and "avatarSource" in job:
            raw=config["spriteSources"][job["avatarSource"]]["file"]
            (output/file).write_bytes((root/raw).read_bytes())
        else:
            (output/file).write_bytes(webp(layer))
    save_mask(mask, output/f"char-{identity}-mask.png")
