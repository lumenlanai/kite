#!/usr/bin/env python3
"""README 截图的两道门，同一个脚本，只读。

  check_text.py <文字目录>          文字门：逐场景、逐语言核 shoot.mjs 导出的 text/<id>.<lang>.json
  check_text.py --images <成品目录>   尺寸与体积门：核 out/*.png 的宽高、单张与合计体积、中英成对

任一命中即退出码 1，并打印「场景 / 语言 / 规则 / 命中原文」。
"""
import ipaddress
import json
import re
import struct
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
CFG = json.loads((HERE / "scenes.json").read_text(encoding="utf-8"))
ECO = re.compile(json.loads((ROOT / "scripts/guards/oss-tidy.json").read_text(encoding="utf-8"))["rules"]["eco-name"])

SECRET = re.compile(r"sk-[A-Za-z0-9]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{10,}\.|-----BEGIN")
EMAIL = re.compile(r"[A-Za-z0-9._%+-]+@([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,})")
PHONE = re.compile(r"(?<!\d)1[3-9]\d{9}(?!\d)")
IPV4 = re.compile(r"(?<![\d.])(?:\d{1,3}\.){3}\d{1,3}(?![\d.])")
HAN = re.compile("[\u3400-\u4dbf\u4e00-\u9fff]+")
OK_MAIL = {"example.com", "example.org"}
OK_NETS = [ipaddress.ip_network(n) for n in ("192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24")]
MAX_TOTAL = 8 * 1024 * 1024
LIMIT_KB = {"overview": 1400, "hero": 1400, "feature": 900}


def bad_ip(text):
    hits = []
    for m in IPV4.finditer(text):
        try:
            ip = ipaddress.ip_address(m.group(0))
        except ValueError:
            continue  # 四段数字但不是地址（如版本号）
        if str(ip) != "127.0.0.1" and not any(ip in n for n in OK_NETS):
            hits.append(m.group(0))
    return hits


def rules(text, lang):
    """文字上的 1～6 条规则：返回 [(规则, 命中原文)]。"""
    out = [("eco-name", m.group(0)) for m in ECO.finditer(text)]
    out += [("密钥样式", m.group(0)) for m in SECRET.finditer(text)]
    out += [("电子邮件", m.group(0)) for m in EMAIL.finditer(text) if m.group(1).lower() not in OK_MAIL]
    out += [("手机号", m.group(0)) for m in PHONE.finditer(text)]
    out += [("IPv4", h) for h in bad_ip(text)]
    if lang == "en":
        out += [("英文套出现汉字", m.group(0)) for m in HAN.finditer(text)]
    return out


def check_text(folder):
    files = sorted(Path(folder).glob("*.json"))
    if not files:
        print(f"文字目录里没有导出文件：{folder}")
        return 1
    scene_ids = {s["id"]: s for s in CFG["shots"]}
    failed = 0
    for f in files:
        sid, lang = f.stem.rsplit(".", 1)
        data = json.loads(f.read_text(encoding="utf-8"))
        parts = {"page": data.get("page") or ""}
        term = data.get("terminal")
        if isinstance(term, list):
            parts["terminal"] = "\n".join(term)
        for where, text in parts.items():
            for rule, hit in rules(text, lang):
                failed += 1
                print(f"{sid} / {lang} / {rule}（{where}）/ {hit!r}")
        if scene_ids.get(sid, {}).get("terminal") and not (isinstance(term, list) and any(x.strip() for x in term)):
            failed += 1
            print(f"{sid} / {lang} / 终端非空 / 终端文字为空")
    print(f"文字门：检查 {len(files)} 份，命中 {failed} 处")
    return 1 if failed else 0


def png_size(path):
    head = path.read_bytes()[:24]
    if head[:8] != b"\x89PNG\r\n\x1a\n":
        return None
    return struct.unpack(">II", head[16:24])


def check_images(folder):
    files = sorted(Path(folder).glob("*.png"))
    if not files:
        print(f"成品目录里没有图：{folder}")
        return 1
    failed, total, names = 0, 0, {p.name for p in files}
    for p in files:
        sid, lang, _ = p.name.split(".")
        shot = next((s for s in CFG["shots"] if s["id"] == sid), None)
        if shot is None:
            failed += 1
            print(f"{p.name}：场景不在 scenes.json 里")
            continue
        w, h = CFG["canvas"][shot["layout"]]
        want = (round(w * CFG["scale"]), round(h * CFG["scale"]))
        got = png_size(p)
        kb = p.stat().st_size / 1024
        total += p.stat().st_size
        if got != want:
            failed += 1
            print(f"{p.name}：尺寸 {got}，应为 {want}")
        if kb > LIMIT_KB[shot["layout"]]:
            failed += 1
            print(f"{p.name}：{kb:.0f} KB，超过上限 {LIMIT_KB[shot['layout']]} KB")
        other = f"{sid}.{'en' if lang == 'zh' else 'zh'}.png"
        if other not in names:
            failed += 1
            print(f"{p.name}：缺对应的 {other}")
    if total > MAX_TOTAL:
        failed += 1
        print(f"合计 {total / 1024 / 1024:.1f} MB，超过 8 MB；处理办法：把 scenes.json 的 scale 降到 1.25 再跑")
    print(f"体积门：{len(files)} 张，合计 {total / 1024:.0f} KB，问题 {failed} 处")
    return 1 if failed else 0


if __name__ == "__main__":
    args = sys.argv[1:]
    if len(args) == 2 and args[0] == "--images":
        sys.exit(check_images(args[1]))
    if len(args) == 1 and not args[0].startswith("--"):
        sys.exit(check_text(args[0]))
    print(__doc__)
    sys.exit(2)
