#!/usr/bin/env python3
"""Aperture server renderer: PhotoDoc v1 + base image -> pixels (MM96).

Ground truth for every preview (design docs/design/PHOTO_EDITOR.md section 3.3, ADR-0017).
Every function cites the design section it implements; the rung-1 per-pixel math is a
verbatim port of media-manipulator-ui/lib/photo/colorMath.ts (the golden source) and of
Darkroom's lib/studio/colorMath.ts (eqAdjust, colorBalanceMidtones, vibranceAdjust).

Usage
  photo_render.py --input base.png --doc doc.json --masks <dir> --out rendered.png
                  [--max-megapixels N] [--progress]
  photo_render.py --selftest <goldensDir>      (docs/, golden-docs/, images/ are siblings)

Stage order (design 6.3): geometry (flip/rotate -> perspective -> crop, fill) -> layers in
order (each lerp(in, adjust(in), mask*opacity), blend normal|luminosity|color) -> downscale
to --max-megapixels -> 16-bit PNG out (alpha kept). Float64 for images up to 4 MP (exact
parity with the JS reference), float32 above (memory).

MM221 content layers (docs/design/APERTURE_CONTENT_LAYERS.md 5.3, 6.2, 10.2): a layer with
`kind: "text"` carries glyph OUTLINES the browser shaped once (`shaped`); this script never
shapes, never opens a font and never sees the text. It fills those paths with skia-python
(the photo venv; imported only when a doc has a text layer) into a box-sized raster
(background, shadow, outline, fill), then composites it onto the image so far with the
content blend modes (normal|multiply|screen|overlay), opacity and the layer's mask. A port
of media-manipulator-ui/lib/photo/text/raster.ts, function for function.

MM222 shape layers (design section 7): `kind: "shape"` stores a few params (rect, ellipse,
line, polygon; fill solid or gradient; stroke solid, dashed or dotted; arrow heads) and this
script COMPUTES the paths with the same rules as lib/photo/content/shapePath.ts (shape-paths.json
holds both to 1e-6), then fills and strokes them with skia-python like a text layer.
"""
import argparse
import base64
import json
import math
import os
import sys

import cv2
import numpy as np

LUMA = (0.2126, 0.7152, 0.0722)  # BT.709, section 5 preamble
VIB_LUMA = (0.072186, 0.715158, 0.212656)  # vf_vibrance (r/b swapped, as Darkroom)
HSL_NEUTRAL_SAT = 0.1
COLOR_BALANCE_GAIN = 0.3
SPLIT_TONE_GAIN = 0.25
TINT_GAIN = 0.25
LUT_SIZE = 256
MIN_LUMA = 1e-4
F64_MAX_PIXELS = 4_000_000

_progress_on = False


def progress(frac):
    if _progress_on:
        print("progress %.3f" % max(0.0, min(1.0, frac)), flush=True)


# --------------------------------------------------------------------------------------
# Scalars and colour spaces (colorMath.ts)
# --------------------------------------------------------------------------------------

def clamp01(v):
    return np.clip(v, 0.0, 1.0)


def luma(c):
    return c[..., 0] * LUMA[0] + c[..., 1] * LUMA[1] + c[..., 2] * LUMA[2]


def smoothstep(e0, e1, x):
    if e1 == e0:
        return np.where(x < e0, 0.0, 1.0)
    t = clamp01((x - e0) / (e1 - e0))
    return t * t * (3 - 2 * t)


def srgb_to_linear(v):
    return np.where(v <= 0.04045, v / 12.92, np.power((np.maximum(v, 0) + 0.055) / 1.055, 2.4))


def linear_to_srgb(v):
    return np.where(v <= 0.0031308, v * 12.92, 1.055 * np.power(np.maximum(v, 0), 1 / 2.4) - 0.055)


def rgb_to_hsl(c):
    r, g, b = c[..., 0], c[..., 1], c[..., 2]
    mx = np.maximum(np.maximum(r, g), b)
    mn = np.minimum(np.minimum(r, g), b)
    l = (mx + mn) / 2
    d = mx - mn
    dz = d == 0
    dd = np.where(dz, 1.0, d)
    den = 1 - np.abs(2 * l - 1)
    s = np.where(dz | (den <= 0), 0.0, d / np.where(den <= 0, 1.0, den))
    h = np.where(mx == r, np.fmod((g - b) / dd, 6.0), np.where(mx == g, (b - r) / dd + 2, (r - g) / dd + 4))
    h = h * 60
    h = np.where(h < 0, h + 360, h)
    h = np.where(dz, 0.0, h)
    return h, clamp01(s), l


def hsl_to_rgb(h, s, l):
    hh = np.mod(np.mod(h, 360.0) + 360.0, 360.0) / 60
    c = (1 - np.abs(2 * l - 1)) * s
    x = c * (1 - np.abs(np.mod(hh, 2.0) - 1))
    m = l - c / 2
    z = np.zeros_like(c)
    conds = [hh < 1, hh < 2, hh < 3, hh < 4, hh < 5]
    r = np.select(conds, [c, x, z, z, x], c)
    g = np.select(conds, [x, c, c, x, z], z)
    b = np.select(conds, [z, z, x, c, c], x)
    return np.stack([r + m, g + m, b + m], axis=-1)


def rgb_to_hsv(c):
    h, _, _ = rgb_to_hsl(c)
    mx = c.max(axis=-1)
    mn = c.min(axis=-1)
    s = np.where(mx == 0, 0.0, (mx - mn) / np.where(mx == 0, 1.0, mx))
    return h, s, mx


def hue_to_rgb(deg):
    h = (((deg % 360) + 360) % 360) / 360
    return np.array([
        min(1, max(0, abs(h * 6 - 3) - 1)),
        min(1, max(0, 2 - abs(h * 6 - 2))),
        min(1, max(0, 2 - abs(h * 6 - 4))),
    ])


def rgb_to_lab(c):
    """sRGB -> CIE Lab D65 (colorMath.ts rgbToLab), used by the colorRange mask (5.2)."""
    lin = srgb_to_linear(c)
    r, g, b = lin[..., 0], lin[..., 1], lin[..., 2]
    x = (0.4124564 * r + 0.3575761 * g + 0.1804375 * b) / 0.95047
    y = 0.2126729 * r + 0.7151522 * g + 0.072175 * b
    z = (0.0193339 * r + 0.119192 * g + 0.9503041 * b) / 1.08883

    def f(t):
        return np.where(t > 216 / 24389, np.cbrt(t), (24389 / 27 * t + 16) / 116)

    fx, fy, fz = f(x), f(y), f(z)
    return 116 * fy - 16, 500 * (fx - fy), 200 * (fy - fz)


def range_weight(h, center, width, feather):
    d = np.abs(np.mod(np.mod(h - center, 360.0) + 540.0, 360.0) - 180)
    half = width / 2
    if feather <= 0:
        return np.where(d <= half, 1.0, 0.0)
    return np.where(d <= half, 1.0, np.where(d >= half + feather, 0.0, 1 - (d - half) / feather))


# --------------------------------------------------------------------------------------
# Darkroom formulas (lib/studio/colorMath.ts), verbatim
# --------------------------------------------------------------------------------------

def eq_adjust(c, brightness, contrast, saturation):
    l = luma(c)
    nl = (l - 0.5) * contrast + 0.5 + brightness
    return clamp01(nl[..., None] + (c - l[..., None]) * saturation)


def color_balance_midtone_weight(c):
    l = 0.5 * (c.max(axis=-1) + c.min(axis=-1))
    return clamp01((l - 0.333) * 4 + 0.5) * clamp01((1 - l - 0.333) * 4 + 0.5) * 0.7


def color_balance_midtones(c, rm, gm, bm):
    w = color_balance_midtone_weight(c)[..., None]
    return clamp01(c + w * np.array([rm, gm, bm]))


def vibrance_adjust(c, intensity):
    sat = c.max(axis=-1) - c.min(axis=-1)
    l = c[..., 0] * VIB_LUMA[0] + c[..., 1] * VIB_LUMA[1] + c[..., 2] * VIB_LUMA[2]
    f = 1 + intensity * (1 - np.sign(intensity) * sat)
    return clamp01(l[..., None] + (c - l[..., None]) * f[..., None])


# --------------------------------------------------------------------------------------
# Curves, levels, LUT (5.1)
# --------------------------------------------------------------------------------------

def build_curve_lut(points):
    """Fritsch-Carlson monotone cubic Hermite sampled to 256 entries (buildCurveLut)."""
    n = len(points)
    lut = np.zeros(LUT_SIZE)
    if n < 2:
        return np.arange(LUT_SIZE) / (LUT_SIZE - 1)
    xs = [p["x"] for p in points]
    ys = [p["y"] for p in points]
    h = [xs[i + 1] - xs[i] for i in range(n - 1)]
    d = [(ys[i + 1] - ys[i]) / h[i] for i in range(n - 1)]
    m = [0.0] * n
    m[0] = d[0]
    m[n - 1] = d[n - 2]
    for i in range(1, n - 1):
        m[i] = 0.0 if d[i - 1] * d[i] <= 0 else (d[i - 1] + d[i]) / 2
    for i in range(n - 1):
        if d[i] == 0:
            m[i] = 0.0
            m[i + 1] = 0.0
            continue
        a = m[i] / d[i]
        b = m[i + 1] / d[i]
        s = a * a + b * b
        if s > 9:
            t = 3 / math.sqrt(s)
            m[i] = t * a * d[i]
            m[i + 1] = t * b * d[i]
    seg = 0
    for i in range(LUT_SIZE):
        x = i / (LUT_SIZE - 1)
        if x <= xs[0]:
            lut[i] = ys[0]
            continue
        if x >= xs[n - 1]:
            lut[i] = ys[n - 1]
            continue
        while seg < n - 2 and x > xs[seg + 1]:
            seg += 1
        t = (x - xs[seg]) / h[seg]
        t2 = t * t
        t3 = t2 * t
        y = ((2 * t3 - 3 * t2 + 1) * ys[seg] + (t3 - 2 * t2 + t) * h[seg] * m[seg]
             + (-2 * t3 + 3 * t2) * ys[seg + 1] + (t3 - t2) * h[seg] * m[seg + 1])
        lut[i] = min(1.0, max(0.0, y))
    return lut


def sample_lut(lut, v):
    p = clamp01(v) * (LUT_SIZE - 1)
    i = np.minimum(LUT_SIZE - 2, np.floor(p)).astype(np.int64)
    return lut[i] + (lut[i + 1] - lut[i]) * (p - i)


def levels_channel(v, p):
    span = max(p["inWhite"] - p["inBlack"], 1e-6)
    t = clamp01((v - p["inBlack"]) / span)
    return clamp01(np.power(t, 1 / p["gamma"]) * (p["outWhite"] - p["outBlack"]) + p["outBlack"])


_lut_cache = {}


def parse_cube(text):
    """Port of lib/studio/lutParser.ts parseCubeLut: byte-quantised table, or None."""
    if text in _lut_cache:
        return _lut_cache[text]
    result = None
    try:
        size = 0
        entries = []
        for raw in text.splitlines():
            line = raw.strip()
            if line == "" or line.startswith("#"):
                continue
            if line.startswith("LUT_3D_SIZE"):
                size = int(line.split()[1])
                continue
            if line.startswith("LUT_1D_SIZE"):
                raise ValueError("1D")
            if line.startswith(("TITLE", "DOMAIN_MIN", "DOMAIN_MAX", "LUT_3D_INPUT_RANGE")):
                continue
            parts = line.split()
            if len(parts) >= 3:
                try:
                    entries.extend([float(parts[0]), float(parts[1]), float(parts[2])])
                except ValueError:
                    pass
        if size < 2 or size > 64:
            raise ValueError("size")
        expected = size ** 3
        if len(entries) / 3 < expected:
            raise ValueError("truncated")
        arr = np.floor(np.array(entries[: expected * 3]) * 255 + 0.5)  # Math.round
        arr = np.clip(arr, 0, 255)
        result = (size, arr.reshape(size, size, size, 3))  # [z=b][y=g][x=r][k]
    except (ValueError, IndexError):
        result = None
    if len(_lut_cache) > 8:
        _lut_cache.clear()
    _lut_cache[text] = result
    return result


def sample_lut3d(lut, c):
    n, data = lut
    fx, fy, fz = [clamp01(c[..., k]) * (n - 1) for k in range(3)]
    x0 = np.minimum(n - 2, np.floor(fx)).astype(np.int64)
    y0 = np.minimum(n - 2, np.floor(fy)).astype(np.int64)
    z0 = np.minimum(n - 2, np.floor(fz)).astype(np.int64)
    tx, ty, tz = (fx - x0)[..., None], (fy - y0)[..., None], (fz - z0)[..., None]

    def at(x, y, z):
        return data[z, y, x] / 255

    def lerp(a, b, t):
        return a + (b - a) * t

    c00 = lerp(at(x0, y0, z0), at(x0 + 1, y0, z0), tx)
    c10 = lerp(at(x0, y0 + 1, z0), at(x0 + 1, y0 + 1, z0), tx)
    c01 = lerp(at(x0, y0, z0 + 1), at(x0 + 1, y0, z0 + 1), tx)
    c11 = lerp(at(x0, y0 + 1, z0 + 1), at(x0 + 1, y0 + 1, z0 + 1), tx)
    return lerp(lerp(c00, c10, ty), lerp(c01, c11, ty), tz)


# --------------------------------------------------------------------------------------
# Rung 1 adjustments (5.1); each takes (H,W,3) and the layer params
# --------------------------------------------------------------------------------------

def rescale_to_luma(c, target):
    l = luma(c)
    k = np.where(l < MIN_LUMA, 1.0, target / np.where(l < MIN_LUMA, 1.0, l))
    return clamp01(c * k[..., None])


def ap_exposure(c, p):  # 5.1 exposure
    g = 2.0 ** p["ev"]
    lin = clamp01(srgb_to_linear(c) * g + p["offset"])
    return clamp01(np.power(linear_to_srgb(lin), 1 / p["gamma"]))


def ap_brightness_contrast(c, p):  # 5.1 brightnessContrast
    k = 2.0 ** (p["contrast"] / 50)
    return clamp01((clamp01(c + p["brightness"] / 200) - 0.5) * k + 0.5)


def ap_tone(c, p):  # 5.1 tone
    L = luma(c)
    w_sh = 1 - smoothstep(0, 0.6, L)
    w_hi = smoothstep(0.4, 1, L)
    w_bl = 1 - smoothstep(0, 0.25, L)
    w_wh = smoothstep(0.75, 1, L)
    dl = (0.25 * (p["shadows"] / 100) * w_sh + 0.25 * (p["highlights"] / 100) * w_hi
          + 0.15 * (p["blacks"] / 100) * w_bl + 0.15 * (p["whites"] / 100) * w_wh)
    k = clamp01(L + dl) / np.maximum(L, MIN_LUMA)
    return clamp01(c * k[..., None])


def ap_levels(c, p):  # 5.1 levels: channels first, then master
    out = [levels_channel(levels_channel(c[..., i], p[k]), p["master"]) for i, k in enumerate("rgb")]
    return np.stack(out, axis=-1)


def ap_curves(c, p, cache):  # 5.1 curves
    luts = cache.get("curves")
    if luts is None:
        luts = {k: build_curve_lut(p[k]["points"]) for k in ("master", "r", "g", "b")}
        cache["curves"] = luts
    out = [sample_lut(luts["master"], sample_lut(luts[k], c[..., i])) for i, k in enumerate("rgb")]
    return np.stack(out, axis=-1)


def ap_white_balance(c, p):  # 5.1 whiteBalance, linear light
    t = p["temperature"] / 100
    ti = p["tint"] / 100
    return clamp01(linear_to_srgb(color_balance_midtones(srgb_to_linear(c), t, -ti, -t)))


def ap_vibrance_saturation(c, p):  # 5.1 vibranceSaturation
    return eq_adjust(vibrance_adjust(c, p["vibrance"] / 100), 0, 1, 1 + p["saturation"] / 100)


def ap_hsl(c, p):  # 5.1 hsl (separate +/- lightness accumulators, as the reference)
    h, s, l = rgb_to_hsl(c)
    neutral = np.minimum(1.0, s / HSL_NEUTRAL_SAT)
    dh = np.full(h.shape, float(p["master"]["hue"]))
    s_mul = np.full(h.shape, 1 + p["master"]["saturation"] / 100)
    dl = p["master"]["lightness"] / 100
    l_pos = np.full(h.shape, dl if dl > 0 else 0.0)
    l_neg = np.full(h.shape, 0.0 if dl > 0 else dl)
    for r in p["ranges"]:
        w = range_weight(h, r["center"], r["width"], r["feather"]) * neutral
        dh = dh + w * r["hue"]
        s_mul = s_mul * (1 + (w * r["saturation"]) / 100)
        dlr = (w * r["lightness"]) / 100
        l_pos = l_pos + np.maximum(dlr, 0)
        l_neg = l_neg + np.minimum(dlr, 0)
    s2 = clamp01(s * s_mul)
    l2 = clamp01(l + l_pos * (1 - l) + l_neg * l)
    return clamp01(hsl_to_rgb(h + dh, s2, l2))


def ap_color_balance(c, p):  # 5.1 colorBalance
    L = luma(c)
    w_sh = 1 - smoothstep(0, 0.5, L)
    w_mid = color_balance_midtone_weight(c)
    w_hi = smoothstep(0.5, 1, L)
    out = []
    for i, k in enumerate("rgb"):
        d = COLOR_BALANCE_GAIN * ((w_sh * p["shadows"][k] + w_mid * p["midtones"][k] + w_hi * p["highlights"][k]) / 100)
        out.append(clamp01(c[..., i] + d))
    out = np.stack(out, axis=-1)
    return rescale_to_luma(out, L) if p["preserveLuminosity"] else out


_BW_KEYS = ("reds", "yellows", "greens", "cyans", "blues", "magentas")


def ap_black_white(c, p):  # 5.1 blackWhite (default 30/30 ranges)
    h, S, V = rgb_to_hsv(c)
    L = luma(c)
    mix = np.zeros_like(L)
    for i, k in enumerate(_BW_KEYS):
        mix = mix + range_weight(h, i * 60, 30, 30) * (p[k] / 100)
    gray = clamp01((1 - S) * L + S * mix * V)
    g3 = np.stack([gray, gray, gray], axis=-1)
    if not p.get("tint"):
        return g3
    t = hue_to_rgb(p["tint"]["hue"])
    a = (p["tint"]["saturation"] / 100) * TINT_GAIN
    return clamp01(g3 + a * (t - 0.5))


def ap_channel_mixer(c, p):  # 5.1 channelMixer
    def row(m):
        return clamp01((m["r"] * c[..., 0] + m["g"] * c[..., 1] + m["b"] * c[..., 2] + m["constant"]) / 100)

    r = row(p["r"])
    if p["monochrome"]:
        return np.stack([r, r, r], axis=-1)
    return np.stack([r, row(p["g"]), row(p["b"])], axis=-1)


def hex_to_rgb(h):
    n = int(h[1:], 16)
    return np.array([((n >> 16) & 255) / 255, ((n >> 8) & 255) / 255, (n & 255) / 255])


def ap_photo_filter(c, p):  # 5.1 photoFilter
    f = hex_to_rgb(p["color"])
    d = p["density"] / 100
    out = c + (c * f - c) * d
    return rescale_to_luma(out, luma(c)) if p["preserveLuminosity"] else out


def ap_split_tone(c, p):  # 5.1 splitTone
    L = luma(c)
    e = 0.5 + (p["balance"] / 100) * 0.25
    w_sh = 1 - smoothstep(0, e, L)
    w_hi = smoothstep(e, 1, L)
    s = hue_to_rgb(p["shadows"]["hue"])
    h = hue_to_rgb(p["highlights"]["hue"])
    a = SPLIT_TONE_GAIN * (p["shadows"]["saturation"] / 100) * w_sh
    b = SPLIT_TONE_GAIN * (p["highlights"]["saturation"] / 100) * w_hi
    return clamp01(c + a[..., None] * (s - 0.5) + b[..., None] * (h - 0.5))


def ap_lut(c, p):  # 5.1 lut
    lut = parse_cube(p["cube"]) if p["cube"] else None
    if lut is None:
        return c
    o = sample_lut3d(lut, c)
    return c + (o - c) * p["intensity"]


def ap_posterize(c, p):  # 5.1 posterize
    n = p["levels"] - 1
    return np.floor(clamp01(c) * n + 0.5) / n


def ap_threshold(c, p):  # 5.1 threshold
    v = np.where(luma(c) >= p["level"], 1.0, 0.0)
    return np.stack([v, v, v], axis=-1)


def ap_gamma(c, p):  # 5.1 gamma
    return clamp01(np.power(clamp01(c), 1 / p["gamma"]))


def ap_red_eye(c):  # 5.3 red-eye: r = min(r, (g+b)/2); the area comes from the layer mask
    out = c.copy()
    out[..., 0] = np.minimum(c[..., 0], (c[..., 1] + c[..., 2]) / 2)
    return out


# --------------------------------------------------------------------------------------
# Rung 4 detail (5.4). Mirrors colorMath.ts "Detail (design 5.4, MM99)" stage for stage
# (the UI reference is the math authority): every constant below has the same name there.
# --------------------------------------------------------------------------------------

CLARITY_RADIUS, CLARITY_GAIN = 0.02, 0.6
TEXTURE_RADIUS, TEXTURE_MIN_RADIUS, TEXTURE_GAIN = 0.003, 1.5, 0.5
BILATERAL_RADIUS = 4
NR_CHROMA_SIGMA = 6
DEHAZE_WINDOW_RADIUS = 7
DEHAZE_OMEGA, DEHAZE_PERCENTILE, DEHAZE_MIN_A, DEHAZE_MIN_T, DEHAZE_HAZE_GAIN = 0.95, 99.5, 0.05, 0.1, 0.5
GRAIN_GAIN = 0.2
GRAIN_Y_OFFSET = 0x9E3779B9
GRAIN_SALT = 0x85EBCA6B
GRAIN_ROUGHNESS_MIX = 0.5


def gauss(img, sigma):
    """Separable Gaussian: taps k=-r..r, r=ceil(3 sigma), normalised, edges replicated (gaussBlurPlanes)."""
    if sigma < 1e-3:
        return img
    r = int(math.ceil(3 * sigma))
    k = np.exp(-(np.arange(-r, r + 1) ** 2) / (2 * sigma * sigma))
    k = (k / k.sum()).astype(np.float64)
    src = np.ascontiguousarray(img, dtype=np.float64)
    out = cv2.sepFilter2D(src, -1, k, k, borderType=cv2.BORDER_REPLICATE)
    return out.reshape(src.shape).astype(img.dtype, copy=False)


def _unsharp_luma(c, sigma, gain, mid_weight=False, thr=0.0):
    L = luma(c)
    d = L - gauss(L, sigma)
    if thr > 0:
        d = np.where(np.abs(d) > thr, d, 0.0)
    shift = gain * d
    if mid_weight:
        shift = shift * (1 - np.abs(2 * L - 1))
    return clamp01(c + shift[..., None])


def ap_sharpen(c, p):  # 5.4 sharpen
    return _unsharp_luma(c, p["radius"], p["amount"] / 100, False, p["threshold"] / 255)


def ap_blur(c, p):  # 5.4 blur: sigma = radius / 2
    return clamp01(gauss(c, p["radius"] / 2))


def ap_clarity(c, p):  # 5.4 clarity
    long_side = max(c.shape[0], c.shape[1])
    return _unsharp_luma(c, CLARITY_RADIUS * long_side, p["amount"] / 100 * CLARITY_GAIN, True)


def ap_texture(c, p):  # 5.4 texture
    long_side = max(c.shape[0], c.shape[1])
    return _unsharp_luma(c, max(TEXTURE_MIN_RADIUS, TEXTURE_RADIUS * long_side), p["amount"] / 100 * TEXTURE_GAIN, False)


def lab_to_rgb(L, a, b):
    fy = (L + 16) / 116
    fx = fy + a / 500
    fz = fy - b / 200

    def finv(f):
        return np.where(f > 6 / 29, f * f * f, (116 * f - 16) * 27 / 24389)

    x, y, z = finv(fx) * 0.95047, finv(fy), finv(fz) * 1.08883
    r = 3.2404542 * x - 1.5371385 * y - 0.4985314 * z
    g = -0.969266 * x + 1.8760108 * y + 0.041556 * z
    bl = 0.0556434 * x - 0.2040259 * y + 1.0572252 * z
    out = np.stack([r, g, bl], axis=-1)
    return clamp01(linear_to_srgb(clamp01(out)))


def bilateral9(plane, sigma_s, sigma_r):
    """Fixed 9x9 bilateral, edges replicated (bilateral9 in colorMath.ts); 81 shifted multiply-adds."""
    R = BILATERAL_RADIUS
    h, w = plane.shape
    pad = np.pad(plane, R, mode="edge")
    acc = np.zeros_like(plane)
    ws = np.zeros_like(plane)
    inv2r = 1 / (2 * sigma_r * sigma_r)
    for dy in range(-R, R + 1):
        for dx in range(-R, R + 1):
            q = pad[R + dy:R + dy + h, R + dx:R + dx + w]
            wt = math.exp(-(dx * dx + dy * dy) / (2 * sigma_s * sigma_s)) * np.exp(-(q - plane) ** 2 * inv2r)
            acc += wt * q
            ws += wt
    return acc / ws


def ap_noise_reduction(c, p):  # 5.4 noiseReduction: 9x9 bilateral on Lab L, Gaussian on Lab a,b
    if p["luminance"] <= 0 and p["color"] <= 0:
        return c
    L, a, b = rgb_to_lab(c.astype(np.float64))
    Lp = L / 100
    if p["luminance"] > 0:
        l = p["luminance"] / 100
        Lp = bilateral9(np.ascontiguousarray(Lp), 2 + l * 6, max(l * 0.2, 1e-3))
    if p["color"] > 0:
        s = p["color"] / 100 * NR_CHROMA_SIGMA
        a = gauss(np.ascontiguousarray(a), s)
        b = gauss(np.ascontiguousarray(b), s)
    return lab_to_rgb(Lp * 100, a, b).astype(c.dtype, copy=False)


def ap_dehaze(c, p):  # 5.4 dehaze
    amt = p["amount"] / 100
    if amt == 0:
        return c
    dark = np.ascontiguousarray(c.min(axis=-1), dtype=np.float64)
    r = DEHAZE_WINDOW_RADIUS
    dark = cv2.erode(dark, np.ones((2 * r + 1, 2 * r + 1), np.uint8))  # clipped-window min
    A = max(float(np.percentile(dark, DEHAZE_PERCENTILE)), DEHAZE_MIN_A)
    if amt > 0:
        t = np.maximum(1 - DEHAZE_OMEGA * (dark / A), DEHAZE_MIN_T)[..., None].astype(c.dtype)
        out = clamp01((c - A) / t + A)
        return c + (out - c) * amt
    k = -amt * DEHAZE_HAZE_GAIN
    return clamp01(c * (1 - k) + A * k)


def ap_vignette(c, p):  # 5.4 vignette
    h, w = c.shape[:2]
    ny = ((np.arange(h) + 0.5) / h * 2 - 1)[:, None]
    nx = ((np.arange(w) + 0.5) / w * 2 - 1)[None, :]
    d_rect = np.maximum(np.abs(nx), np.abs(ny))
    d_circ = np.sqrt((nx * w / 2) ** 2 + (ny * h / 2) ** 2) / math.hypot(w / 2, h / 2)
    r = (p["roundness"] + 100) / 200
    d = d_rect * (1 - r) + d_circ * r
    mid = p["midpoint"] / 100
    v = smoothstep(mid, mid + p["feather"] / 100, d)
    amt = p["amount"] / 100
    prot = 1 - p["highlights"] / 100 * luma(c) if amt < 0 else 1.0
    k = 1 + amt * v * prot
    return clamp01(c * k[..., None])


def _pcg(v):
    """PCG output hash of uint32 words held in uint64 arrays (pcgHash in colorMath.ts)."""
    M = np.uint64(0xFFFFFFFF)
    s = (v.astype(np.uint64) * np.uint64(747796405) + np.uint64(2891336453)) & M
    sh = (s >> np.uint64(28)) + np.uint64(4)
    word = (((s >> sh) ^ s) * np.uint64(277803737)) & M
    return ((word >> np.uint64(22)) ^ word) & M


def grain_hash(x, y, seed):
    """grainHash: pcg(pcg(x ^ seed) ^ (y + 0x9E3779B9)), uint32 arrays (x row vector, y column vector)."""
    M = np.uint64(0xFFFFFFFF)
    h = _pcg(x.astype(np.uint64) ^ np.uint64(seed & 0xFFFFFFFF))
    return _pcg(h ^ ((y.astype(np.uint64) + np.uint64(GRAIN_Y_OFFSET)) & M))


def grain_noise(h, w, size, seed, roughness):
    xs = np.arange(w, dtype=np.uint64)[None, :]
    ys = np.arange(h, dtype=np.uint64)[:, None]
    sz = np.uint64(max(1, int(size)))
    n1 = grain_hash(xs // sz, ys // sz, int(seed)).astype(np.float64) / 4294967296.0
    q = roughness / 100 * GRAIN_ROUGHNESS_MIX
    if q <= 0:
        return n1
    n2 = grain_hash(xs, ys, (int(seed) ^ GRAIN_SALT) & 0xFFFFFFFF).astype(np.float64) / 4294967296.0
    return n1 * (1 - q) + n2 * q


def ap_grain(c, p):  # 5.4 grain
    h, w = c.shape[:2]
    n = grain_noise(h, w, p["size"], p["seed"], p["roughness"])
    return clamp01(c + (p["amount"] / 100 * GRAIN_GAIN * (n - 0.5))[..., None].astype(c.dtype))


# --------------------------------------------------------------------------------------
# Masks (5.2), aligned to MM98 "Mask and geometry math as implemented" (UI renderMaskCPU).
# Mask space = the geometry-corrected image (w x h); a layer's mask is computed ONCE on
# the geometry-corrected SOURCE (luminosity / colorRange never see earlier layers' output).
# Pixel (x, y) is sampled at (x + 0.5, y + 0.5); coordinates are normalised to w and h.
# --------------------------------------------------------------------------------------

def snapped_trig(deg):
    """cos/sin of `deg` degrees, exact for multiples of 90 (colorMath.ts snaps |v|<1e-12 -> 0, ~1 -> +-1)."""
    a = math.radians(deg)
    c, s = math.cos(a), math.sin(a)
    out = []
    for v in (c, s):
        if abs(v) < 1e-12:
            v = 0.0
        elif abs(abs(v) - 1) < 1e-12:
            v = math.copysign(1.0, v)
        out.append(v)
    return out[0], out[1]


def _alpha_plane(im, prefer_alpha):
    """8-bit-style coverage in [0,1] from a decoded PNG: alpha when asked (brush) or when the
    image is transparent anywhere (subject cut-out), else the grey/red channel."""
    if im is None:
        return None
    scale = 65535.0 if im.dtype == np.uint16 else 255.0
    if im.ndim == 2:
        return im.astype(np.float64) / scale
    if im.shape[2] == 4:
        a = im[..., 3].astype(np.float64) / scale
        if prefer_alpha or float(a.min()) < 1.0:
            return a
        return im[..., 2].astype(np.float64) / scale  # BGR -> red channel
    if prefer_alpha:
        return np.ones(im.shape[:2])
    return im[..., 2].astype(np.float64) / scale


def sample_alpha(A, w, h):
    """Bilinear with texel centres, indices clamped (u = nx*aw - 0.5), over the whole mask space."""
    ah, aw = A.shape
    xs = (np.arange(w) + 0.5) / w * aw - 0.5
    ys = (np.arange(h) + 0.5) / h * ah - 0.5
    x0 = np.floor(xs).astype(np.int64)
    y0 = np.floor(ys).astype(np.int64)
    tx = (xs - x0)[None, :]
    ty = (ys - y0)[:, None]
    xa, xb = np.clip(x0, 0, aw - 1), np.clip(x0 + 1, 0, aw - 1)
    ya, yb = np.clip(y0, 0, ah - 1), np.clip(y0 + 1, 0, ah - 1)
    top = A[ya][:, xa] * (1 - tx) + A[ya][:, xb] * tx
    bot = A[yb][:, xa] * (1 - tx) + A[yb][:, xb] * tx
    return top * (1 - ty) + bot * ty


def sample_alpha_at(A, nx, ny):
    """UI sampleAlpha at normalised points (arrays): texel centres, indices clamped."""
    ah, aw = A.shape
    return _bilinear(A, nx * aw, ny * ah)


class MaskCtx:
    def __init__(self, masks_dir):
        self.masks_dir = masks_dir
        self.cache = {}

    def subject_alpha(self, ref):
        if ref in self.cache:
            return self.cache[ref]
        plane = None
        path = os.path.join(self.masks_dir, os.path.basename(ref)) if self.masks_dir else None
        if path and os.path.isfile(path):
            plane = _alpha_plane(cv2.imread(path, cv2.IMREAD_UNCHANGED), False)
        self.cache[ref] = plane
        return plane


def _gauss_replicate(m, sigma):
    """Separable Gaussian, taps k=-r..r with r=ceil(3 sigma), normalised, edges replicated."""
    r = int(math.ceil(3 * sigma))
    k = np.exp(-(np.arange(-r, r + 1) ** 2) / (2 * sigma * sigma))
    k = (k / k.sum()).astype(np.float64)
    return cv2.sepFilter2D(np.ascontiguousarray(m), -1, k, k, borderType=cv2.BORDER_REPLICATE)


def mask_component(comp, src, w, h, mctx, space=None):
    """Value plane of one component, or None when a brush/subject has no pixels (skipped, not folded).
    `space` (MM143, a version 2 doc under a geometry): (sx, sy, w0, h0), the source point of every
    output pixel and the source size; gradient, radial, brush and subject are evaluated there."""
    kind = comp["kind"]
    if space is not None:
        px, py, w, h = space
    else:
        px = np.arange(w, dtype=np.float64)[None, :] + 0.5
        py = np.arange(h, dtype=np.float64)[:, None] + 0.5
    if kind == "gradient":  # in pixel space; smoothstep(-f, 1+f, t)
        fx, fy = comp["from"]["x"] * w, comp["from"]["y"] * h
        dx, dy = comp["to"]["x"] * w - fx, comp["to"]["y"] * h - fy
        len2 = dx * dx + dy * dy
        if len2 < 1e-12:
            return np.zeros(src.shape[:2])
        t = ((px - fx) * dx + (py - fy) * dy) / len2
        f = comp["feather"]
        return smoothstep(-f, 1 + f, t)
    if kind == "radial":  # rotate clockwise on screen (y down); rx scales with width, ry with height
        cdx, cdy = px - comp["center"]["x"] * w, py - comp["center"]["y"] * h
        c, s = snapped_trig(comp["rotate"])
        u = cdx * c + cdy * s
        v = -cdx * s + cdy * c
        rx, ry = max(comp["rx"] * w, 1e-6), max(comp["ry"] * h, 1e-6)
        d = np.sqrt((u / rx) ** 2 + (v / ry) ** 2)
        return 1 - smoothstep(1 - comp["feather"], 1, d)
    if kind == "luminosity":
        L = luma(src)
        f = comp["feather"]
        return smoothstep(comp["lo"] - f, comp["lo"], L) * (1 - smoothstep(comp["hi"], comp["hi"] + f, L))
    if kind == "colorRange":  # R = fuzziness/100*60; dE76; max over targets; none = 0
        L, A, B = rgb_to_lab(src)
        R = comp["fuzziness"] / 100 * 60
        best = np.zeros(src.shape[:2])
        for t in comp["colors"]:
            tl, ta, tb = rgb_to_lab(np.array([t["r"], t["g"], t["b"]], dtype=np.float64) / 255)
            de = np.sqrt((L - tl) ** 2 + (A - ta) ** 2 + (B - tb) ** 2)
            best = np.maximum(best, 1 - smoothstep(0.5 * R, R, de))
        return best
    if kind == "brush":  # coverage = the PNG's alpha channel
        try:
            raw = base64.b64decode(comp["png"].split(",", 1)[1])
            im = cv2.imdecode(np.frombuffer(raw, dtype=np.uint8), cv2.IMREAD_UNCHANGED)
        except (ValueError, IndexError):
            im = None
        plane = _alpha_plane(im, True)
        if plane is None:
            return None
        return sample_alpha(plane, w, h) if space is None else sample_alpha_at(plane, px / w, py / h)
    if kind == "subject":  # invert applies to the sampled value BEFORE the fold
        plane = mctx.subject_alpha(comp["maskRef"])
        if plane is None:
            return None
        v = sample_alpha(plane, w, h) if space is None else sample_alpha_at(plane, px / w, py / h)
        return 1 - v if comp.get("invert") else v
    return None


def mask_value(mask, src, mctx, space=None):
    """fold (add=max, subtract=min(m,1-v), intersect=min) -> feather -> invert -> opacity.
    The fold and blur run on the output grid; with `space` (MM143) sigma uses the source size."""
    h, w = src.shape[:2]
    m = np.zeros((h, w))
    for comp in mask["components"]:
        v = mask_component(comp, src, w, h, mctx, space)
        if v is None:
            continue
        mode = comp.get("mode", "add")
        if mode == "add":
            m = np.maximum(m, v)
        elif mode == "subtract":
            m = np.minimum(m, 1 - v)
        else:
            m = np.minimum(m, v)
    if mask["feather"] > 0:
        sigma = mask["feather"] / 100 * 0.05 * (max(space[2], space[3]) if space is not None else max(w, h))
        if sigma >= 1e-3:
            m = _gauss_replicate(m, sigma)
    return clamp01((1 - m if mask["invert"] else m) * mask["opacity"])


# --------------------------------------------------------------------------------------
# Content layers (MM221): text as stored glyph outlines, filled with Skia
# --------------------------------------------------------------------------------------

_skia = None


def skia_module():
    """skia-python (pip skia-python==144.1 in the photo venv). Imported lazily: a doc with no
    content layer (text or shape) never needs it."""
    global _skia
    if _skia is None:
        import skia  # noqa: WPS433 (lazy on purpose)
        _skia = skia
    return _skia


_PATH_ARITY = {"M": 2, "L": 2, "Q": 4, "C": 6, "Z": 0}


def parse_glyph_path(d):
    """'M1,2L3,4Q..Z' -> [(op, [numbers])]; the grammar is checked by the Go sanitizer."""
    out = []
    i, n = 0, len(d)
    while i < n:
        op = d[i]
        if op not in _PATH_ARITY:
            raise ValueError("bad path op %r" % op)
        j = i + 1
        while j < n and d[j] not in _PATH_ARITY:
            j += 1
        body = d[i + 1:j]
        vals = [float(x) for x in body.replace(",", " ").split()] if body else []
        if len(vals) != _PATH_ARITY[op]:
            raise ValueError("bad path arguments for %s" % op)
        out.append((op, vals))
        i = j
    return out


def _affine_compose(p, q):
    return (p[0] * q[0] + p[2] * q[1], p[1] * q[0] + p[3] * q[1], p[0] * q[2] + p[2] * q[3],
            p[1] * q[2] + p[3] * q[3], p[0] * q[4] + p[2] * q[5] + p[4], p[1] * q[4] + p[3] * q[5] + p[5])


def _affine_apply(m, x, y):
    return m[0] * x + m[2] * y + m[4], m[1] * x + m[3] * y + m[5]


KAPPA = 0.5523


def round_rect_cmds(x, y, w, h, r):
    rr = max(0.0, min(r, w / 2, h / 2))
    if rr <= 0:
        return [("M", [x, y]), ("L", [x + w, y]), ("L", [x + w, y + h]), ("L", [x, y + h]), ("Z", [])]
    k = rr * KAPPA
    return [
        ("M", [x + rr, y]), ("L", [x + w - rr, y]),
        ("C", [x + w - rr + k, y, x + w, y + rr - k, x + w, y + rr]), ("L", [x + w, y + h - rr]),
        ("C", [x + w, y + h - rr + k, x + w - rr + k, y + h, x + w - rr, y + h]), ("L", [x + rr, y + h]),
        ("C", [x + rr - k, y + h, x, y + h - rr + k, x, y + h - rr]), ("L", [x, y + rr]),
        ("C", [x, y + rr - k, x + rr - k, y, x + rr, y]), ("Z", []),
    ]


def text_draw_list(layer, W, H, path_cache):
    """raster.ts layerDrawList: [(cmds, affine)] for glyphs and background boxes, the outline
    half-width (px), the shadow (dx, dy, sigma in px). None when the layer has no outlines."""
    sh = layer.get("shaped")
    if not sh:
        return None
    box = layer["box"]
    c, s = snapped_trig(box["rotate"])
    B = (c, s, -s, c, box["x"] * W, box["y"] * H)
    anc = sh.get("anchor") or {"x": 0, "y": 0}
    ax, ay = anc["x"] * box["w"] * W / 2, anc["y"] * box["h"] * H / 2
    glyphs = []
    for run in sh["runs"]:
        font = sh["fonts"][run["font"]]
        sc = run["size"] * H / font["upem"]
        for key, dx, dy in run["items"]:
            d = sh["glyphs"].get(key)
            if not d:
                continue
            cmds = path_cache.get(d)
            if cmds is None:
                cmds = parse_glyph_path(d)
                path_cache[d] = cmds
            if not cmds:
                continue
            X = ax + (run["x0"] + dx) * H
            Y = ay + (run["y0"] + dy) * H
            glyphs.append((cmds, _affine_compose(B, (sc, 0, 0, -sc, X, Y))))
    p = layer["params"]
    bg = []
    if p.get("background") and p["background"]["alpha"] > 0:
        mb = _affine_compose(B, (H, 0, 0, H, ax, ay))
        for x, y, w, h, r in sh.get("bg", []):
            bg.append((round_rect_cmds(x, y, w, h, r), mb))
    o = p.get("outline")
    stroke_r = o["width"] * H if o and o["alpha"] > 0 and o["width"] > 0 else 0.0
    shd = p.get("shadow")
    shadow = (shd["dx"] * H, shd["dy"] * H, shd["blur"] * H / 2) if shd and shd["alpha"] > 0 else None
    return glyphs, bg, stroke_r, shadow


def text_region(glyphs, bg, stroke_r, shadow, W, H):
    """raster.ts layerRegion: the integer pixel box the layer can touch, clipped to the image."""
    x0 = y0 = math.inf
    x1 = y1 = -math.inf

    def grow(items, pad, ox=0.0, oy=0.0):
        nonlocal x0, y0, x1, y1
        for cmds, m in items:
            for _op, v in cmds:
                for k in range(0, len(v), 2):
                    x, y = _affine_apply(m, v[k], v[k + 1])
                    x0, y0 = min(x0, x + ox - pad), min(y0, y + oy - pad)
                    x1, y1 = max(x1, x + ox + pad), max(y1, y + oy + pad)

    grow(bg, 1)
    gp = stroke_r + 1
    grow(glyphs, gp)
    if shadow:
        grow(glyphs, gp + math.ceil(3 * shadow[2]) + 1, shadow[0], shadow[1])
    if x0 == math.inf:
        return None
    rx0, ry0 = max(0, int(math.floor(x0))), max(0, int(math.floor(y0)))
    rx1, ry1 = min(W, int(math.ceil(x1))), min(H, int(math.ceil(y1)))
    if rx1 <= rx0 or ry1 <= ry0:
        return None
    return rx0, ry0, rx1 - rx0, ry1 - ry0


def _skia_path(items, rx, ry, ox=0.0, oy=0.0):
    sk = skia_module()
    path = sk.Path()
    path.setFillType(sk.PathFillType.kWinding)
    for cmds, m in items:
        mm = (m[0], m[1], m[2], m[3], m[4] + ox - rx, m[5] + oy - ry)
        for op, v in cmds:
            if op == "M":
                path.moveTo(*_affine_apply(mm, v[0], v[1]))
            elif op == "L":
                path.lineTo(*_affine_apply(mm, v[0], v[1]))
            elif op == "Q":
                path.quadTo(*_affine_apply(mm, v[0], v[1]), *_affine_apply(mm, v[2], v[3]))
            elif op == "C":
                path.cubicTo(*_affine_apply(mm, v[0], v[1]), *_affine_apply(mm, v[2], v[3]), *_affine_apply(mm, v[4], v[5]))
            else:
                path.close()
    return path


# Skia's raster anti-aliasing supersamples 4 sub-scanlines per pixel (an edge pixel is off the exact
# area by up to ~30/255). The TypeScript reference fills by exact area, so the server draws each
# plane at COVERAGE_SCALE x and box-averages it down: 64 samples of 4x4 each, within a few levels
# of the exact area. Drawn in horizontal strips so one supersampled tile stays small.
COVERAGE_SCALE = 8
COVERAGE_TILE_PX = 1 << 22  # supersampled pixels per strip (4 MB of A8)


def _coverage(path, w, h, stroke_r=0.0):
    """Anti-aliased coverage (0..1, float64 (h, w)) of a path in a w x h region: fill, or a round-join stroke of half width r."""
    sk = skia_module()
    S = COVERAGE_SCALE
    paint = sk.Paint(AntiAlias=True, Color=sk.ColorWHITE)
    if stroke_r > 0:
        paint.setStyle(sk.Paint.kStroke_Style)
        paint.setStrokeWidth(2 * stroke_r)
        paint.setStrokeJoin(sk.Paint.kRound_Join)
        paint.setStrokeCap(sk.Paint.kRound_Cap)
    out = np.zeros((h, w), dtype=np.float64)
    strip = max(1, min(h, COVERAGE_TILE_PX // max(1, w * S * S)))
    surf = sk.Surface.MakeRaster(sk.ImageInfo.MakeA8(w * S, strip * S))
    for y0 in range(0, h, strip):
        rows = min(strip, h - y0)
        canvas = surf.getCanvas()
        canvas.clear(sk.ColorTRANSPARENT)
        canvas.save()
        canvas.scale(S, S)
        canvas.translate(0, -y0)
        canvas.drawPath(path, paint)
        canvas.restore()
        hi = surf.makeImageSnapshot().toarray()[: rows * S]
        out[y0:y0 + rows] = hi.reshape(rows, S, w, S).mean(axis=(1, 3), dtype=np.float64) / 255.0
    return out


def rasterize_text_layer(layer, W, H, path_cache):
    """raster.ts rasterizeTextLayer: (x0, y0, premultiplied RGBA float (h, w, 4)) or None."""
    dl = text_draw_list(layer, W, H, path_cache)
    if dl is None:
        return None
    glyphs, bg, stroke_r, shadow = dl
    reg = text_region(glyphs, bg, stroke_r, shadow, W, H)
    if reg is None:
        return None
    x0, y0, w, h = reg
    gpath = _skia_path(glyphs, x0, y0)
    fill = _coverage(gpath, w, h)
    stroke = _coverage(gpath, w, h, stroke_r) if stroke_r > 0 else None
    bgc = _coverage(_skia_path(bg, x0, y0), w, h) if bg else None
    shadow_c = None
    if shadow:
        spath = _skia_path(glyphs, x0, y0, shadow[0], shadow[1])
        base = _coverage(spath, w, h)
        if stroke_r > 0:
            base = np.maximum(base, _coverage(spath, w, h, stroke_r))
        shadow_c = gauss(base, shadow[2]) if shadow[2] >= 1e-3 else base
    p = layer["params"]
    rgba = np.zeros((h, w, 4), dtype=np.float64)

    def over(plane, color, alpha):
        if plane is None:
            return
        a = (alpha * plane)[..., None]
        col = np.array(list(hex_to_rgb(color)) + [1.0])
        rgba[...] = col * a + rgba * (1 - a)

    if p.get("background"):
        over(bgc, p["background"]["color"], p["background"]["alpha"])
    if p.get("shadow"):
        over(shadow_c, p["shadow"]["color"], p["shadow"]["alpha"])
    if p.get("outline"):
        over(stroke, p["outline"]["color"], p["outline"]["alpha"])
    over(fill, p["fill"]["color"], p["fill"]["alpha"])
    return x0, y0, rgba


# --------------------------------------------------------------------------------------
# Shape layers (MM222, design APERTURE_CONTENT_LAYERS.md section 7): a function-for-function port
# of the UI's lib/photo/content/shapePath.ts (geometry, box-local pixels: centre origin, y down,
# unrotated) and contentRaster.ts (draw list, region, raster). shape-paths.json holds both sides to
# the same numbers within 1e-6 (selftest); the arithmetic is spelled out in the same order as the
# TypeScript so the two land on the same floats.
# --------------------------------------------------------------------------------------

SHAPE_DASH_ON = 2  # dash centreline length, in stroke widths
SHAPE_DASH_OFF = 3  # gap between dash centrelines, in stroke widths
SHAPE_DOT_STEP = 2  # one filled dot every DOT_STEP widths
SHAPE_ARROW_LENGTH = 4  # arrow head length, in stroke widths
SHAPE_ARROW_HALF_WIDTH = 2.5  # arrow head half width, in stroke widths
SHAPE_DASH_FLATTEN_TOLERANCE = 0.05  # px
SHAPE_MAX_STEPS = 256
SHAPE_PATH_TOLERANCE = 1e-6


def _js_round(x):
    """Math.round: half up (toward +infinity), unlike Python's round()."""
    r = math.floor(x)
    return r + 1 if x - r >= 0.5 else r


def _len(dx, dy):
    return math.sqrt(dx * dx + dy * dy)


def ellipse_cmds(cx, cy, rx, ry):
    """shapePath.ts ellipsePath: four cubics (KAPPA), starting at the right."""
    kx = rx * KAPPA
    ky = ry * KAPPA
    return [
        ("M", [cx + rx, cy]),
        ("C", [cx + rx, cy + ky, cx + kx, cy + ry, cx, cy + ry]),
        ("C", [cx - kx, cy + ry, cx - rx, cy + ky, cx - rx, cy]),
        ("C", [cx - rx, cy - ky, cx - kx, cy - ry, cx, cy - ry]),
        ("C", [cx + kx, cy - ry, cx + rx, cy - ky, cx + rx, cy]),
        ("Z", []),
    ]


def _shape_local(p, bw, bh):
    return [-bw / 2 + p["x"] * bw, -bh / 2 + p["y"] * bh]


def shape_line_ends(params, bw, bh):
    pts = params.get("points")
    if not (pts and len(pts) == 2):
        pts = [{"x": 0, "y": 0}, {"x": 1, "y": 1}]
    return _shape_local(pts[0], bw, bh), _shape_local(pts[1], bw, bh)


def shape_base_path(params, bw, bh):
    """(cmds, closed): closed for rect, ellipse and polygon; the open centreline for a line."""
    shape = params.get("shape", "rect")
    if shape == "ellipse":
        return ellipse_cmds(0, 0, bw / 2, bh / 2), True
    if shape == "line":
        a, b = shape_line_ends(params, bw, bh)
        return [("M", a), ("L", b)], False
    if shape == "polygon":
        pts = [_shape_local(p, bw, bh) for p in (params.get("points") or [])]
        if len(pts) < 3:
            return [], True
        cmds = [("M", pts[0])] + [("L", p) for p in pts[1:]] + [("Z", [])]
        return cmds, True
    return round_rect_cmds(-bw / 2, -bh / 2, bw, bh, (params.get("radius") or 0) * min(bw, bh)), True


def _shape_steps(dev, tol):
    if not (dev > tol):
        return 1
    return min(SHAPE_MAX_STEPS, math.ceil(math.sqrt(dev / tol)))


def shape_flatten(cmds, closed, tol=SHAPE_DASH_FLATTEN_TOLERANCE):
    """shapePath.ts flattenLocal: one M/L/C contour as a flat polyline; closed ends on its start."""
    out = []
    px = py = 0.0
    for op, v in cmds:
        if op in ("M", "L"):
            px, py = v[0], v[1]
            out += [px, py]
        elif op == "C":
            dev = 0.75 * max(_len(px - 2 * v[0] + v[2], py - 2 * v[1] + v[3]), _len(v[0] - 2 * v[2] + v[4], v[1] - 2 * v[3] + v[5]))
            n = _shape_steps(dev, tol)
            for k in range(1, n + 1):
                t = k / n
                u = 1 - t
                a = u * u * u
                b = 3 * u * u * t
                cc = 3 * u * t * t
                d = t * t * t
                out += [a * px + b * v[0] + cc * v[2] + d * v[4], a * py + b * v[1] + cc * v[3] + d * v[5]]
            px, py = v[4], v[5]
    if closed and len(out) >= 2 and (out[-2] != out[0] or out[-1] != out[1]):
        out += [out[0], out[1]]
    return out


def _shape_cumulative(pts):
    cum = [0.0]
    for i in range(2, len(pts), 2):
        cum.append(cum[-1] + _len(pts[i] - pts[i - 2], pts[i + 1] - pts[i - 1]))
    return cum


def _shape_point_at(pts, cum, s):
    n = len(cum)
    if s <= 0:
        return [pts[0], pts[1]]
    if s >= cum[n - 1]:
        return [pts[(n - 1) * 2], pts[(n - 1) * 2 + 1]]
    i = 1
    while i < n - 1 and cum[i] < s:
        i += 1
    seg = cum[i] - cum[i - 1]
    f = (s - cum[i - 1]) / seg if seg > 0 else 0
    return [pts[(i - 1) * 2] + (pts[i * 2] - pts[(i - 1) * 2]) * f, pts[(i - 1) * 2 + 1] + (pts[i * 2 + 1] - pts[(i - 1) * 2 + 1]) * f]


def _shape_piece(pts, cum, s0, s1):
    out = [("M", _shape_point_at(pts, cum, s0))]
    for i in range(1, len(cum) - 1):
        if s0 < cum[i] < s1:
            out.append(("L", [pts[i * 2], pts[i * 2 + 1]]))
    out.append(("L", _shape_point_at(pts, cum, s1)))
    return out


def shape_dash_pieces(pts, closed, sw):
    """shapePath.ts dashPieces: the pattern stretched to fit whole (closed: n periods; open: a dash at each end)."""
    cum = _shape_cumulative(pts)
    L = cum[-1]
    on = SHAPE_DASH_ON * sw
    off = SHAPE_DASH_OFF * sw
    out = []
    if not (L > 0):
        return out
    if closed:
        n = max(1, _js_round(L / (on + off)))
        k = L / (n * (on + off))
        for i in range(n):
            out += _shape_piece(pts, cum, i * (on + off) * k, (i * (on + off) + on) * k)
        return out
    if L <= on:
        return _shape_piece(pts, cum, 0, L)
    n = max(1, _js_round((L + off) / (on + off)))
    k = L / (n * on + (n - 1) * off) if n > 1 else 1
    on_k = on * k if n > 1 else L
    for i in range(n):
        s0 = i * (on + off) * k
        out += _shape_piece(pts, cum, s0, min(L, s0 + on_k))
    return out


def shape_dot_centres(pts, closed, sw):
    cum = _shape_cumulative(pts)
    L = cum[-1]
    step = SHAPE_DOT_STEP * sw
    if not (L > 0):
        return [[pts[0], pts[1]]]
    n = max(1, _js_round(L / step))
    count = n if closed else n + 1
    return [_shape_point_at(pts, cum, (i * L) / n) for i in range(count)]


def shape_arrow_head(tx, ty, ux, uy, sw):
    hl = SHAPE_ARROW_LENGTH * sw
    hw = SHAPE_ARROW_HALF_WIDTH * sw
    bx = tx - ux * hl
    by = ty - uy * hl
    nx = -uy
    ny = ux
    return [("M", [tx, ty]), ("L", [bx + nx * hw, by + ny * hw]), ("L", [bx - nx * hw, by - ny * hw]), ("Z", [])]


def shape_geometry(params, bw, bh, sw):
    """shapePath.ts shapeGeometry: {outline (closed path or None), stroke (centrelines), marks (arrow heads, dots)}."""
    base, closed = shape_base_path(params, bw, bh)
    outline = base if closed and base else None
    stroke, marks = [], []
    if not (sw > 0) or not base:
        return {"outline": outline, "stroke": stroke, "marks": marks}
    centre = base
    if params.get("shape", "rect") == "line":
        (ax, ay), (bx, by) = shape_line_ends(params, bw, bh)
        L = _len(bx - ax, by - ay)
        arrow = params.get("arrow") or "none"
        if L > 0 and arrow != "none":
            ux = (bx - ax) / L
            uy = (by - ay) / L
            cut = min((SHAPE_ARROW_LENGTH * sw) / 2, L / 2)
            marks += shape_arrow_head(bx, by, ux, uy, sw)
            if arrow == "both":
                marks += shape_arrow_head(ax, ay, -ux, -uy, sw)
                ax += ux * cut
                ay += uy * cut
            bx -= ux * cut
            by -= uy * cut
        centre = [("M", [ax, ay]), ("L", [bx, by])]
    dash = (params.get("stroke") or {}).get("dash") or "solid"
    if dash == "solid":
        stroke += centre
    else:
        pts = shape_flatten(centre, closed)
        if dash == "dash":
            stroke += shape_dash_pieces(pts, closed, sw)
        else:
            for cx, cy in shape_dot_centres(pts, closed, sw):
                marks += ellipse_cmds(cx, cy, sw / 2, sw / 2)
    return {"outline": outline, "stroke": stroke, "marks": marks}


def shape_stroke_px(layer, H):
    st = layer["params"].get("stroke")
    return st["width"] * H if st and st["alpha"] > 0 and st["width"] > 0 else 0.0


def shape_draw_list(layer, W, H):
    """contentRaster.ts shapeDrawList: (fill, stroke, marks, stroke_r, gradient) as [(cmds, affine)] in
    output pixels; gradient = (x0, y0, x1, y1) or None. None when nothing is visible."""
    p = layer["params"]
    box = layer["box"]
    c, s = snapped_trig(box["rotate"])
    B = (c, s, -s, c, box["x"] * W, box["y"] * H)
    bw = box["w"] * W
    bh = box["h"] * H
    sw = shape_stroke_px(layer, H)
    g = shape_geometry(p, bw, bh, sw)
    fl = p.get("fill")
    fill_visible = bool(fl) and (fl["alpha"] > 0 or (bool(fl.get("gradient")) and fl["gradient"]["alpha"] > 0))
    fill = [(g["outline"], B)] if fill_visible and g["outline"] else []
    stroke = [(g["stroke"], B)] if g["stroke"] else []
    marks = [(g["marks"], B)] if g["marks"] else []
    if not (fill or stroke or marks):
        return None
    gradient = None
    if fill and fl.get("gradient"):
        gr = fl["gradient"]
        x0, y0 = _affine_apply(B, -bw / 2 + gr["from"]["x"] * bw, -bh / 2 + gr["from"]["y"] * bh)
        x1, y1 = _affine_apply(B, -bw / 2 + gr["to"]["x"] * bw, -bh / 2 + gr["to"]["y"] * bh)
        gradient = (x0, y0, x1, y1)
    return fill, stroke, marks, sw / 2, gradient


def shape_region(dl, W, H):
    """contentRaster.ts shapeRegion: the integer pixel box the shape can touch, clipped to the image."""
    fill, stroke, marks, stroke_r, _gradient = dl
    x0 = y0 = math.inf
    x1 = y1 = -math.inf
    for items, pad in ((fill, 1), (stroke, stroke_r + 1), (marks, 1)):
        for cmds, m in items:
            for _op, v in cmds:
                for k in range(0, len(v), 2):
                    x, y = _affine_apply(m, v[k], v[k + 1])
                    x0, y0 = min(x0, x - pad), min(y0, y - pad)
                    x1, y1 = max(x1, x + pad), max(y1, y + pad)
    if x0 == math.inf:
        return None
    rx0, ry0 = max(0, int(math.floor(x0))), max(0, int(math.floor(y0)))
    rx1, ry1 = min(W, int(math.ceil(x1))), min(H, int(math.ceil(y1)))
    if rx1 <= rx0 or ry1 <= ry0:
        return None
    return rx0, ry0, rx1 - rx0, ry1 - ry0


def rasterize_shape_layer(layer, W, H):
    """contentRaster.ts rasterizeShapeLayer: (x0, y0, premultiplied RGBA float (h, w, 4)) or None.
    The fill (solid, or a gradient whose colour AND alpha interpolate unpremultiplied at pixel
    centres, clamped past both ends), then the line (stroke round joins/caps united with the marks,
    1 - (1 - a)(1 - b)) once over it in the stroke colour."""
    dl = shape_draw_list(layer, W, H)
    if dl is None:
        return None
    reg = shape_region(dl, W, H)
    if reg is None:
        return None
    fill, stroke, marks, stroke_r, gradient = dl
    x0, y0, w, h = reg
    p = layer["params"]
    fill_c = _coverage(_skia_path(fill, x0, y0), w, h) if fill else None
    line = _coverage(_skia_path(stroke, x0, y0), w, h, stroke_r) if stroke and stroke_r > 0 else None
    if marks:
        mc = _coverage(_skia_path(marks, x0, y0), w, h)
        line = mc if line is None else line + mc - line * mc
    rgba = np.zeros((h, w, 4), dtype=np.float64)

    def put(a, col):
        k = 1 - a
        rgba[..., :3] = col * a[..., None] + rgba[..., :3] * k[..., None]
        rgba[..., 3] = a + rgba[..., 3] * k

    fl = p.get("fill")
    if fl and fill_c is not None:
        c0, a0 = hex_to_rgb(fl["color"]), fl["alpha"]
        gr = fl.get("gradient")
        if gr and gradient is not None:
            c1, a1 = hex_to_rgb(gr["color"]), gr["alpha"]
            gx0, gy0, gx1, gy1 = gradient
            dx, dy = gx1 - gx0, gy1 - gy0
            l2 = dx * dx + dy * dy
            if l2 > 1e-12:
                px = (x0 + np.arange(w, dtype=np.float64) + 0.5)[None, :]
                py = (y0 + np.arange(h, dtype=np.float64) + 0.5)[:, None]
                t = np.clip(((px - gx0) * dx + (py - gy0) * dy) / l2, 0.0, 1.0)
            else:
                t = np.zeros((h, w))
            col = c0 + (c1 - c0) * t[..., None]
            put((a0 + (a1 - a0) * t) * fill_c, col)
        else:
            put(a0 * fill_c, c0)
    st = p.get("stroke")
    if st and line is not None:
        put(st["alpha"] * line, hex_to_rgb(st["color"]))
    return x0, y0, rgba


def rasterize_content_layer(layer, W, H, path_cache):
    """contentRaster.ts rasterizeContentLayer: any content layer's premultiplied raster, or None."""
    if layer.get("kind") == "shape":
        return rasterize_shape_layer(layer, W, H)
    return rasterize_text_layer(layer, W, H, path_cache)


def content_layer_region(layer, W, H, path_cache):
    """contentRaster.ts contentLayerRegion: the bounds the `text` tolerance class is measured over."""
    if layer.get("kind") == "shape":
        dl = shape_draw_list(layer, W, H)
        return shape_region(dl, W, H) if dl is not None else None
    dl = text_draw_list(layer, W, H, path_cache)
    return text_region(*dl, W, H) if dl is not None else None


def _geometry_mismatch(want, got):
    """The largest coordinate difference between two geometries, or None when their structure differs."""
    if (want is None) != (got is None):
        return None
    if want is None:
        return 0.0
    if len(want) != len(got):
        return None
    worst = 0.0
    for w_cmd, (op, v) in zip(want, got):
        if w_cmd["op"] != op or len(w_cmd["v"]) != len(v):
            return None
        for a, b in zip(w_cmd["v"], v):
            worst = max(worst, abs(a - b))
    return worst


def selftest_shape_paths(root):
    """shape-paths.json (UI `npm run photo:goldens`): recompute every case; each number within 1e-6.
    Returns the number of failures (a missing file fails when shape goldens are present)."""
    path = os.path.join(root, "shape-paths.json")
    if not os.path.isfile(path):
        has_shapes = any(n.startswith("shape_") for n in os.listdir(os.path.join(root, "goldens"))) if os.path.isdir(os.path.join(root, "goldens")) else False
        if has_shapes:
            print("FAIL %-48s missing (copy internal/photo/testdata/shape-paths.json next to goldens/)" % "shape-paths.json")
            return 1
        return 0
    with open(path, "r", encoding="utf-8") as fh:
        cases = json.load(fh)
    fails = 0
    for case in cases:
        got = shape_geometry(case["params"], case["bw"], case["bh"], case["sw"])
        worst = 0.0
        ok = True
        for part in ("outline", "stroke", "marks"):
            d = _geometry_mismatch(case["geometry"][part], got[part])
            if d is None:
                ok = False
                break
            worst = max(worst, d)
        ok = ok and worst <= SHAPE_PATH_TOLERANCE
        if not ok:
            fails += 1
        print("%s %-48s max %s (tol %g)" % ("PASS" if ok else "FAIL", "path " + case["name"], ("%.2e" % worst) if ok or worst else "structure differs", SHAPE_PATH_TOLERANCE))
    print("shape paths: %d cases, %d failed" % (len(cases), fails))
    return fails


def content_blend(mode, cb, cs):
    if mode == "multiply":
        return cb * cs
    if mode == "screen":
        return cb + cs - cb * cs
    if mode == "overlay":
        return np.where(cb <= 0.5, 2 * cb * cs, 1 - 2 * (1 - cb) * (1 - cs))
    return cs


def composite_content(c, alpha, layer, mval, path_cache):
    """raster.ts compositeContentPixel over the layer's region: W3C blend where the backdrop is
    opaque, the source colour where it is not, then source-over; k = opacity x mask."""
    H, W = c.shape[:2]
    ras = rasterize_content_layer(layer, W, H, path_cache)
    if ras is None:
        return c, alpha
    x0, y0, rgba = ras
    h, w = rgba.shape[:2]
    sl = (slice(y0, y0 + h), slice(x0, x0 + w))
    k = np.full((h, w), float(layer.get("opacity", 1.0)))
    if mval is not None:
        k = clamp01(k * mval[sl])
    pa = rgba[..., 3]
    a = pa * k
    safe = np.where(pa > 0, pa, 1.0)
    src = rgba[..., :3] / safe[..., None]
    A = alpha[sl].astype(np.float64) if alpha is not None else np.ones((h, w))
    out_a = a + A * (1 - a)
    cb = c[sl].astype(np.float64)
    blended = (1 - A)[..., None] * src + A[..., None] * content_blend(layer.get("blend", "normal"), cb, src)
    den = np.where(out_a > 0, out_a, 1.0)[..., None]
    mixed = (a[..., None] * blended + (A * (1 - a))[..., None] * cb) / den
    draw = (a > 0) & (pa > 0)
    c = c.copy()
    c[sl] = np.where(draw[..., None], mixed, cb).astype(c.dtype)
    if alpha is not None or np.any(out_a[draw] < 1):
        if alpha is None:
            alpha = np.ones((H, W), dtype=c.dtype)
        else:
            alpha = alpha.copy()
        alpha[sl] = np.where(draw, out_a, A).astype(alpha.dtype)
    return c, alpha


# --------------------------------------------------------------------------------------
# Layer stack
# --------------------------------------------------------------------------------------

def apply_type(c, layer, cache):
    t, p = layer["type"], layer["params"]
    if t == "exposure": return ap_exposure(c, p)
    if t == "brightnessContrast": return ap_brightness_contrast(c, p)
    if t == "tone": return ap_tone(c, p)
    if t == "levels": return ap_levels(c, p)
    if t == "curves": return ap_curves(c, p, cache)
    if t == "whiteBalance": return ap_white_balance(c, p)
    if t == "vibranceSaturation": return ap_vibrance_saturation(c, p)
    if t == "hsl": return ap_hsl(c, p)
    if t == "colorBalance": return ap_color_balance(c, p)
    if t == "blackWhite": return ap_black_white(c, p)
    if t == "channelMixer": return ap_channel_mixer(c, p)
    if t == "photoFilter": return ap_photo_filter(c, p)
    if t == "splitTone": return ap_split_tone(c, p)
    if t == "lut": return ap_lut(c, p)
    if t == "invert": return 1 - c
    if t == "posterize": return ap_posterize(c, p)
    if t == "threshold": return ap_threshold(c, p)
    if t == "gamma": return ap_gamma(c, p)
    if t == "redEye": return ap_red_eye(c)
    if t == "sharpen": return ap_sharpen(c, p)
    if t == "blur": return ap_blur(c, p)
    if t == "noiseReduction": return ap_noise_reduction(c, p)
    if t == "clarity": return ap_clarity(c, p)
    if t == "texture": return ap_texture(c, p)
    if t == "dehaze": return ap_dehaze(c, p)
    if t == "vignette": return ap_vignette(c, p)
    if t == "grain": return ap_grain(c, p)
    return c


def blend_layer(mode, inp, adj):
    """normal replaces; luminosity keeps input chroma with the adjusted luma (shift);
    color keeps the input luma with the adjusted chroma (shift). Section 3.2 / 5."""
    if mode == "normal":
        return adj
    if mode == "luminosity":
        d, base = luma(adj) - luma(inp), inp
    else:
        d, base = luma(inp) - luma(adj), adj
    return clamp01(base + d[..., None])


def resolve_mask(layer, doc):
    m = layer.get("mask")
    if not m:
        return None
    if "ref" in m and "components" not in m:  # D3: {ref} names doc.masks[ref]
        return (doc.get("masks") or {}).get(m["ref"])
    return m


def run_layers(doc, c, mctx, alpha=None, space=None):
    """Returns (rgb, alpha). Content layers (MM221) composite in stack order and may change
    the alpha (text drawn over transparent pixels). `space`: see mask_component (MM143)."""
    src = c  # masks read the geometry-corrected SOURCE, never an earlier layer's output
    layers = [l for l in doc["layers"] if l.get("enabled", True) and l.get("opacity", 1) > 0]
    n = max(1, len(layers))
    cache_by_id = {}
    raster = {}  # one raster per distinct mask object, shared by layers (named masks)
    path_cache = {}
    for i, layer in enumerate(layers):
        if "kind" in layer:
            mask = resolve_mask(layer, doc)
            mval = None
            if mask:
                key = layer["mask"]["ref"] if "ref" in layer["mask"] and "components" not in layer["mask"] else id(mask)
                if key not in raster:
                    raster[key] = mask_value(mask, src, mctx, space)
                mval = raster[key]
            if layer["kind"] in ("text", "shape"):
                c, alpha = composite_content(c, alpha, layer, mval, path_cache)
            c = np.ascontiguousarray(c)
            progress(0.2 + 0.7 * (i + 1) / n)
            continue
        cache = cache_by_id.setdefault(layer["id"], {})
        mask = resolve_mask(layer, doc)
        mval = None
        if mask:
            key = layer["mask"]["ref"] if "ref" in layer["mask"] and "components" not in layer["mask"] else id(mask)
            if key not in raster:
                raster[key] = mask_value(mask, src, mctx, space)
            mval = raster[key]
        adjusted = blend_layer(layer.get("blend", "normal"), c, apply_type(c, layer, cache))
        a = layer.get("opacity", 1.0)
        if mval is not None:
            a = clamp01(a * mval)[..., None]
        if np.isscalar(a) and a >= 1:
            c = adjusted
        else:
            c = c + (adjusted - c) * a
        c = np.ascontiguousarray(c)
        progress(0.2 + 0.7 * (i + 1) / n)
    return c, alpha


# --------------------------------------------------------------------------------------
# Geometry (5.3), aligned to MM98 (UI planGeometry / applyGeometryCPU): the forward order is
# rotate -> flip -> perspective -> crop, evaluated as an inverse mapping of every OUTPUT pixel
# centre into the source, bilinear with texel centres.
# --------------------------------------------------------------------------------------

class Img:
    """float RGB (H,W,3) + optional alpha (H,W) in [0,1]."""

    def __init__(self, rgb, alpha):
        self.rgb = rgb
        self.alpha = alpha


def geometry_is_identity(g):
    return (g["rotate"] == 0 and not g["flipH"] and not g["flipV"] and not g.get("perspective") and not g.get("crop"))


def _js_round(v):
    return int(math.floor(v + 0.5))


def unit_square_to_quad(q):
    """Heckbert's unit square -> quad map; returns (a..h) with the affine special case."""
    (x0, y0), (x1, y1), (x2, y2), (x3, y3) = q
    sx = x0 - x1 + x2 - x3
    sy = y0 - y1 + y2 - y3
    if abs(sx) < 1e-12 and abs(sy) < 1e-12:
        return (x1 - x0, x3 - x0, x0, y1 - y0, y3 - y0, y0, 0.0, 0.0)
    dx1, dx2, dy1, dy2 = x1 - x2, x3 - x2, y1 - y2, y3 - y2
    den = dx1 * dy2 - dx2 * dy1
    g = (sx * dy2 - dx2 * sy) / den
    h = (dx1 * sy - sx * dy1) / den
    return (x1 - x0 + g * x1, x3 - x0 + h * x3, x0, y1 - y0 + g * y1, y3 - y0 + h * y3, y0, g, h)


def _bilinear(plane, sx, sy):
    """Bilinear sample with texel centres (u = sx - 0.5), neighbours clamped to the edge."""
    hh, ww = plane.shape[:2]
    u, v = sx - 0.5, sy - 0.5
    if plane.dtype == np.float32 and plane.size > F64_MAX_PIXELS:
        out = cv2.remap(plane, u.astype(np.float32), v.astype(np.float32), cv2.INTER_LINEAR, borderMode=cv2.BORDER_REPLICATE)
        return out.astype(plane.dtype)
    x0 = np.floor(u).astype(np.int64)
    y0 = np.floor(v).astype(np.int64)
    tx, ty = (u - x0), (v - y0)
    xa, xb = np.clip(x0, 0, ww - 1), np.clip(x0 + 1, 0, ww - 1)
    ya, yb = np.clip(y0, 0, hh - 1), np.clip(y0 + 1, 0, hh - 1)
    if plane.ndim == 3:
        tx, ty = tx[..., None], ty[..., None]
    p00, p01 = plane[ya, xa], plane[ya, xb]
    p10, p11 = plane[yb, xa], plane[yb, xb]
    top = p00 * (1 - tx) + p01 * tx
    bot = p10 * (1 - tx) + p11 * tx
    return top * (1 - ty) + bot * ty


def geometry_plan(g, w0, h0):
    """UI planGeometry: rotated canvas (wr, hr) and the crop window (ox, oy, wo, ho)."""
    c, s = snapped_trig(g["rotate"])
    wr = max(1, _js_round(abs(w0 * c) + abs(h0 * s) - 1e-9))
    hr = max(1, _js_round(abs(w0 * s) + abs(h0 * c) - 1e-9))
    cr = g.get("crop")
    if cr:
        ox = min(wr - 1, _js_round(cr["x"] * wr))
        oy = min(hr - 1, _js_round(cr["y"] * hr))
        wo = max(1, min(wr - ox, _js_round(cr["width"] * wr)))
        ho = max(1, min(hr - oy, _js_round(cr["height"] * hr)))
    else:
        ox = oy = 0
        wo, ho = wr, hr
    return {"g": g, "w0": w0, "h0": h0, "c": c, "s": s, "wr": wr, "hr": hr, "ox": ox, "oy": oy, "wo": wo, "ho": ho}


def geometry_source_grid(plan):
    """UI geometrySourcePoint for every OUTPUT pixel centre: (sx, sy) in source pixels (texel
    edges at integers), each (ho, wo). The inverse order is crop -> perspective -> flip -> rotate."""
    g, w0, h0, c, s = plan["g"], plan["w0"], plan["h0"], plan["c"], plan["s"]
    wr, hr, ox, oy, wo, ho = plan["wr"], plan["hr"], plan["ox"], plan["oy"], plan["wo"], plan["ho"]
    qx = ox + np.arange(wo, dtype=np.float64)[None, :] + 0.5 + np.zeros((ho, 1))
    qy = oy + np.arange(ho, dtype=np.float64)[:, None] + 0.5 + np.zeros((1, wo))
    p = g.get("perspective")
    if p:
        quad = [(p["tl"]["x"], p["tl"]["y"]), (1 + p["tr"]["x"], p["tr"]["y"]),
                (1 + p["br"]["x"], 1 + p["br"]["y"]), (p["bl"]["x"], 1 + p["bl"]["y"])]
        a_, b_, c_, d_, e_, f_, g_, h_ = unit_square_to_quad(quad)
        u, v = qx / wr, qy / hr
        den = g_ * u + h_ * v + 1
        qx, qy = (a_ * u + b_ * v + c_) / den * wr, (d_ * u + e_ * v + f_) / den * hr
    if g["flipH"]:
        qx = wr - qx
    if g["flipV"]:
        qy = hr - qy
    dx, dy = qx - wr / 2, qy - hr / 2
    sx = w0 / 2 + dx * c + dy * s
    sy = h0 / 2 - dx * s + dy * c
    return sx, sy


def apply_geometry(img, g, plan=None, grid=None):
    h0, w0 = img.rgb.shape[:2]
    plan = plan or geometry_plan(g, w0, h0)
    ho, wo = plan["ho"], plan["wo"]
    sx, sy = grid if grid is not None else geometry_source_grid(plan)
    inside = (sx >= 0) & (sx <= w0) & (sy >= 0) & (sy <= h0)
    rgb = _bilinear(img.rgb, sx, sy)
    alpha = _bilinear(img.alpha, sx, sy) if img.alpha is not None else None
    fill = g["fill"]
    if fill != "edge":
        out = ~inside
        if fill == "transparent":
            rgb = np.where(out[..., None], 0.0, rgb)
            base = alpha if alpha is not None else np.ones((ho, wo), dtype=rgb.dtype)
            alpha = np.where(out, 0.0, base)
        else:
            col = hex_to_rgb(fill)
            rgb = np.where(out[..., None], col, rgb)
            if alpha is not None:
                alpha = np.where(out, 1.0, alpha)
    dt = img.rgb.dtype
    return Img(np.ascontiguousarray(rgb, dtype=dt), None if alpha is None else np.ascontiguousarray(alpha, dtype=dt))


# --------------------------------------------------------------------------------------
# I/O and pipeline
# --------------------------------------------------------------------------------------

def read_image(path):
    im = cv2.imread(path, cv2.IMREAD_UNCHANGED)
    if im is None:
        raise SystemExit("cannot decode input image %s" % path)
    scale = 65535.0 if im.dtype == np.uint16 else 255.0
    if im.ndim == 2:
        im = cv2.cvtColor(im, cv2.COLOR_GRAY2BGR)
    alpha = None
    if im.shape[2] == 4:
        alpha = im[..., 3].astype(np.float64) / scale
        im = im[..., :3]
    rgb = cv2.cvtColor(im, cv2.COLOR_BGR2RGB).astype(np.float64) / scale
    return rgb, alpha


def to_working(rgb, alpha):
    big = rgb.shape[0] * rgb.shape[1] > F64_MAX_PIXELS
    dt = np.float32 if big else np.float64
    return Img(np.ascontiguousarray(rgb, dtype=dt), None if alpha is None else np.ascontiguousarray(alpha, dtype=dt))


def downscale(img, max_mp):
    h, w = img.rgb.shape[:2]
    if not max_mp or max_mp <= 0 or h * w <= max_mp * 1e6:
        return img
    s = math.sqrt(max_mp * 1e6 / (h * w))
    nw, nh = max(1, int(math.floor(w * s))), max(1, int(math.floor(h * s)))
    interp = cv2.INTER_AREA if (1 / s) > 2 else cv2.INTER_LANCZOS4  # design 6.3
    rgb = clamp01(cv2.resize(np.ascontiguousarray(img.rgb, dtype=np.float32), (nw, nh), interpolation=interp))
    al = None if img.alpha is None else clamp01(cv2.resize(np.ascontiguousarray(img.alpha, dtype=np.float32), (nw, nh), interpolation=interp))
    return Img(rgb, al)


def render(doc, rgb, alpha, masks_dir, max_mp=0):
    img = to_working(rgb, alpha)
    progress(0.05)
    space = None
    if not geometry_is_identity(doc["geometry"]):
        h0, w0 = img.rgb.shape[:2]
        plan = geometry_plan(doc["geometry"], w0, h0)
        grid = geometry_source_grid(plan)
        img = apply_geometry(img, doc["geometry"], plan, grid)
        if doc.get("version") == 2:  # MM143: masks in source space, sampled through the geometry
            space = (grid[0], grid[1], w0, h0)
    progress(0.2)
    mctx = MaskCtx(masks_dir)
    out_rgb, out_alpha = run_layers(doc, img.rgb, mctx, img.alpha, space)
    out = downscale(Img(out_rgb, out_alpha), max_mp)
    progress(0.95)
    return out


def encode16(img):
    rgb = np.floor(clamp01(img.rgb.astype(np.float64)) * 65535 + 0.5).astype(np.uint16)
    bgr = cv2.cvtColor(rgb, cv2.COLOR_RGB2BGR)
    if img.alpha is not None:
        a = np.floor(clamp01(img.alpha.astype(np.float64)) * 65535 + 0.5).astype(np.uint16)
        bgr = np.dstack([bgr, a])
    return bgr


def to_bytes(img):
    rgb = np.floor(clamp01(img.rgb.astype(np.float64)) * 255 + 0.5).astype(np.uint8)
    a = np.full(rgb.shape[:2], 255, np.uint8) if img.alpha is None else np.floor(clamp01(img.alpha.astype(np.float64)) * 255 + 0.5).astype(np.uint8)
    return rgb, a


def load_doc(path):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)


def run_cli(args):
    doc = load_doc(args.doc)
    rgb, alpha = read_image(args.input)
    out = render(doc, rgb, alpha, args.masks, args.max_megapixels)
    if not cv2.imwrite(args.out, encode16(out)):
        raise SystemExit("cannot write %s" % args.out)
    progress(1.0)
    return 0


# --------------------------------------------------------------------------------------
# Selftest against the UI-generated goldens (design 3.3)
# --------------------------------------------------------------------------------------

DETAIL_TYPES = {"sharpen", "blur", "clarity", "texture", "dehaze", "vignette"}


def tolerance(doc, manifest_border=None):
    """(mean, p99, max, border) for a doc, the loosest of its categories (design 3.3).
    The golden manifest's borderPx (UI-generated) wins over the built-in 2 px for geometry."""
    mean, p99, mx, border = 1.0, 2.0, 4.0, 0
    types = {l["type"] for l in doc["layers"] if "type" in l}
    if not geometry_is_identity(doc["geometry"]):
        mx, border = max(mx, 2.0), 2
    if manifest_border is not None:
        border = int(manifest_border)
    if types & DETAIL_TYPES:
        mean, p99, mx = max(mean, 1.5), 99.0, max(mx, 8.0)
    if "noiseReduction" in types:
        mean, p99, mx = max(mean, 3.0), 99.0, max(mx, 12.0)
    if types == {"grain"}:
        mean, p99, mx = 0.0, 0.0, 0.0
    return mean, p99, mx, border


# MM221 tolerance class `text` (design 6.5): glyph edges are anti-aliased by two different path
# fillers (the TypeScript reference and Skia); positions are identical by construction. Measured
# over the content layers' bounds, alpha included. MM222 shape layers use the same class (their
# paths are held equal separately by shape-paths.json).
TEXT_TOLERANCE = (0.5, 8.0, 64.0)


def content_bounds_mask(doc, H, W):
    """Union of every content layer's region (contentRaster.ts contentLayerRegion: text and, MM222,
    shapes), or None when the doc has none."""
    m = None
    cache = {}
    for layer in doc["layers"]:
        if layer.get("kind") not in ("text", "shape") or not layer.get("enabled", True):
            continue
        reg = content_layer_region(layer, W, H, cache)
        if reg is None:
            continue
        x0, y0, w, h = reg
        if m is None:
            m = np.zeros((H, W), dtype=bool)
        m[y0:y0 + h, x0:x0 + w] = True
    return m


def selftest(goldens_dir):
    goldens_dir = os.path.abspath(goldens_dir)
    root = os.path.dirname(goldens_dir)
    images_dir = os.path.join(root, "images")
    fails = 0
    count = 0
    manifest = {}
    mpath = os.path.join(root, "golden-manifest.json")
    if os.path.isfile(mpath):
        with open(mpath, "r", encoding="utf-8") as fh:
            manifest = json.load(fh)
    for name in sorted(os.listdir(goldens_dir)):
        if not name.endswith(".png"):
            continue
        stem = name[:-4]
        doc_name, image_name = stem.rsplit(".", 1)
        doc_path = None
        for sub in ("golden-docs", "docs"):
            cand = os.path.join(root, sub, doc_name + ".json")
            if os.path.isfile(cand):
                doc_path = cand
                break
        if doc_path is None:
            print("FAIL %-48s no doc json found" % stem)
            fails += 1
            continue
        count += 1
        doc = load_doc(doc_path)
        rgb, alpha = read_image(os.path.join(images_dir, image_name + ".png"))
        out = render(doc, rgb, alpha, os.path.join(root, "masks"), 0)
        got_rgb, got_a = to_bytes(out)
        gold = cv2.imread(os.path.join(goldens_dir, name), cv2.IMREAD_UNCHANGED)
        gold_a = gold[..., 3] if gold.ndim == 3 and gold.shape[2] == 4 else np.full(gold.shape[:2], 255, np.uint8)
        gold_rgb = cv2.cvtColor(gold[..., :3], cv2.COLOR_BGR2RGB)
        entry = manifest.get(stem)
        if entry and (entry["height"], entry["width"]) != tuple(got_rgb.shape[:2]):
            print("FAIL %-48s size %dx%d != manifest %dx%d" % (stem, got_rgb.shape[1], got_rgb.shape[0], entry["width"], entry["height"]))
            fails += 1
            continue
        if gold_rgb.shape != got_rgb.shape:
            print("FAIL %-48s size %s != golden %s" % (stem, got_rgb.shape, gold_rgb.shape))
            fails += 1
            continue
        mean_t, p99_t, max_t, border = tolerance(doc, entry["borderPx"] if entry else None)
        diff = np.abs(got_rgb.astype(np.int16) - gold_rgb.astype(np.int16))
        a_diff = np.abs(got_a.astype(np.int16) - gold_a.astype(np.int16))
        tb = content_bounds_mask(doc, *got_rgb.shape[:2])
        if tb is not None:
            # Outside every content layer's bounds the doc's own class applies; inside, class `text`,
            # on the colour premultiplied by alpha (what is visible: a glyph edge over a transparent
            # pixel has no colour to speak of) and on the alpha itself.
            outside = diff[~tb]
            pm = lambda rgb, a: rgb.astype(np.float64) * (a.astype(np.float64)[..., None] / 255.0)
            pm_diff = np.rint(np.abs(pm(got_rgb, got_a) - pm(gold_rgb, gold_a)))
            inside = np.concatenate([pm_diff[tb].ravel(), a_diff[tb].ravel()])
            o_ok = outside.size == 0 or (float(outside.mean()) <= mean_t and float(np.percentile(outside, 99)) <= p99_t and float(outside.max()) <= max_t)
            mean, p99, mx = float(inside.mean()), float(np.percentile(inside, 99)), float(inside.max())
            amax = float(a_diff[~tb].max()) if (~tb).any() else 0.0
            mean_t, p99_t, max_t = TEXT_TOLERANCE
            ok = o_ok and mean <= mean_t and p99 <= p99_t and mx <= max_t and amax <= 1.0
            if not o_ok:
                print("     %-48s outside the content bounds exceeds the doc tolerance" % stem)
        else:
            if border:
                diff = diff[border:-border, border:-border]
                a_diff = a_diff[border:-border, border:-border]
            mean, p99, mx = float(diff.mean()), float(np.percentile(diff, 99)), float(diff.max())
            amax = float(a_diff.max()) if a_diff.size else 0.0
            ok = mean <= mean_t and p99 <= p99_t and mx <= max_t and amax <= max(1.0, max_t if border else 1.0)
        if not ok:
            fails += 1
        print("%s %-48s mean %.3f p99 %.1f max %.0f alphaMax %.0f (tol mean %.1f p99 %.0f max %.0f)" % (
            "PASS" if ok else "FAIL", stem, mean, p99, mx, amax, mean_t, p99_t, max_t))
    fails += selftest_shape_paths(root)
    print("selftest: %d goldens, %d failed" % (count, fails))
    return 1 if fails or count == 0 else 0


def main(argv=None):
    global _progress_on
    ap = argparse.ArgumentParser(description="Aperture photo renderer")
    ap.add_argument("--input")
    ap.add_argument("--doc")
    ap.add_argument("--masks", default="")
    ap.add_argument("--out")
    ap.add_argument("--max-megapixels", type=float, default=0)
    ap.add_argument("--progress", action="store_true")
    ap.add_argument("--selftest", metavar="GOLDENS_DIR")
    args = ap.parse_args(argv)
    _progress_on = args.progress
    if args.selftest:
        return selftest(args.selftest)
    if not (args.input and args.doc and args.out):
        ap.error("--input, --doc and --out are required")
    return run_cli(args)


if __name__ == "__main__":
    sys.exit(main())
