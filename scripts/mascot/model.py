"""Blender 4.3: 基于四视图参考图 Gemini_Generated_Image_0c853a08097955a9.jpeg
进行正交四视图轮廓重建 + 360° 四视图融合贴图烘焙 + 独立可动眼部/手部节点构建。

严格保持与 static/mascot.js 兼容的全部交互节点（静态页 JS 零修改）：
- Head（头部旋转枢轴，位于颈部）
  - EyeL / EyeR（左右眼节点，局部原点位于眼中心，供 eye.scale.y 眨眼/开心缩放）
    - IrisL / IrisR（左右虹膜节点，局部初始位置 (0,0,0)，供 iris.position.x/y 鼠标跟随）
- HandL / HandR（左右手节点，根级子节点，供 mascot.js 驱动六种状态动画）
"""

from math import pi, sin, cos, exp, sqrt
from pathlib import Path
import bpy
import bmesh
import numpy as np
from mathutils import Vector

ROOT = Path(__file__).resolve().parents[2]
REF_SHEET = ROOT / "static" / "Gemini_Generated_Image_0c853a08097955a9.jpeg"
BLEND_OUT = ROOT / "assets" / "xiaoman.blend"
GLB_OUT = ROOT / "static" / "xiaoman.glb"

# 四视图参考图实测精确坐标 (2720x1530)
CX_FRONT = 408.5
CX_LEFT = 1085.5   # 角色朝左（展示角色左侧脸，即观众右侧 +X）
CX_RIGHT = 1633.0  # 角色朝右（展示角色右侧脸含 </> 发夹，即观众左侧 -X）
CX_BACK = 2311.5

Y_TOP_PX = 196.0
Y_NECK_PX = 458.0
Y_BOT_PX = 670.0

# 映射到 Three.js OrthographicCamera(-1.52, 1.52, 2.68, -0.06)
Y_TOP_3D = 2.50
Y_BOT_3D = -0.08
SCALE = (Y_TOP_3D - Y_BOT_3D) / (Y_BOT_PX - Y_TOP_PX)  # ~0.005443 units/px
HEAD_PIVOT_Y = Y_TOP_3D - (Y_NECK_PX - Y_TOP_PX) * SCALE  # ~1.074


def px_to_y3d(y_px):
    return Y_TOP_3D - (y_px - Y_TOP_PX) * SCALE


def tb(x, y, z):
    """Three.js (+X右, +Y上, +Z朝镜头) -> Blender (+X右, +Y向后, +Z上)。"""
    return (float(x), float(-z), float(y))


def smooth_1d(arr, k=7):
    pad = k // 2
    ext = np.pad(arr, (pad, pad), mode="edge")
    kernel = np.exp(-0.5 * (np.linspace(-2.0, 2.0, k)) ** 2)
    kernel /= kernel.sum()
    return np.convolve(ext, kernel, mode="valid")


def load_ref_rgb():
    """用 Blender 原生图像加载读取参考图，无需依赖外部 PIL。"""
    img = bpy.data.images.load(str(REF_SHEET))
    w, h = img.size
    px = np.empty(w * h * 4, dtype=np.float32)
    img.pixels.foreach_get(px)
    # Blender 像素从底到顶 -> 翻转为从顶到底 (H, W, 3) in [0, 255]
    rgb = (px.reshape(h, w, 4)[::-1, :, :3] * 255.0).copy()
    bpy.data.images.remove(img)
    return rgb


def extract_silhouettes(rgb):
    """从 FRONT 和 LEFT 视图提取平滑的逐行外轮廓（剔除背景与水平虚线）。"""
    lum = rgb.mean(axis=2)
    sat = rgb.max(axis=2) - rgb.min(axis=2)
    # 剔除浅灰背景及水平灰色虚线 (sat < 10 且 lum > 175)
    fg = (lum < 175.0) | (sat > 14.0)

    ys = np.arange(int(Y_TOP_PX), int(Y_BOT_PX) + 1)
    n = len(ys)
    x_l = np.zeros(n, dtype=np.float32)
    x_r = np.zeros(n, dtype=np.float32)
    z_f = np.zeros(n, dtype=np.float32)
    z_b = np.zeros(n, dtype=np.float32)

    for idx, y in enumerate(ys):
        # FRONT: 搜索范围随高度平滑放宽（头部较窄、双肩较宽）
        hw_search = 175 if y < 460 else 260
        f_x0, f_x1 = int(CX_FRONT - hw_search), int(CX_FRONT + hw_search)
        xs = np.where(fg[y, f_x0:f_x1])[0]
        if len(xs) >= 6:
            x_l[idx] = (f_x0 + xs.min() - CX_FRONT) * SCALE
            x_r[idx] = (f_x0 + xs.max() - CX_FRONT) * SCALE
        elif idx > 0:
            x_l[idx], x_r[idx] = x_l[idx - 1], x_r[idx - 1]

        # LEFT: 角色朝左，x_min 是正面 (+Z)，x_max 是背面 (-Z)
        l_x0, l_x1 = int(CX_LEFT - 170), int(CX_LEFT + 170)
        xs_l = np.where(fg[y, l_x0:l_x1])[0]
        if len(xs_l) >= 6:
            z_f[idx] = (CX_LEFT - (l_x0 + xs_l.min())) * SCALE
            z_b[idx] = ((l_x0 + xs_l.max()) - CX_LEFT) * SCALE
        elif idx > 0:
            z_f[idx], z_b[idx] = z_f[idx - 1], z_b[idx - 1]

    # 轻微高斯平滑轮廓，消除单像素锯齿
    x_l = smooth_1d(x_l, 9)
    x_r = smooth_1d(x_r, 9)
    z_f = smooth_1d(z_f, 9)
    z_b = smooth_1d(z_b, 9)
    return ys, x_l, x_r, z_f, z_b


def inpaint_front_eyes(rgb):
    """在 FRONT 视图副本上，用柔和的自然眼睑肤色覆盖两只眼睛区域，
    使独立可动的 EyeL/EyeR 在眨眼 (scale.y -> 0.08) 时露出干净自然的闭合眼皮！
    """
    out = rgb.copy()
    # 实测眼心：EyeL=(369.1, 357.7), EyeR=(449.7, 358.2)
    # 采样每只眼正上方和正下方的自然肤色做线性垂直过渡 + 椭圆羽化混合
    for (ecx, ecy, rx, ry) in [(369.5, 357.5, 29.0, 15.5), (449.5, 358.0, 29.0, 15.5)]:
        y0, y1 = int(ecy - ry - 4), int(ecy + ry + 4)
        x0, x1 = int(ecx - rx - 4), int(ecx + rx + 4)
        # 采上下边缘肤色均值
        top_skin = rgb[int(ecy - ry - 5):int(ecy - ry - 1), int(ecx - 10):int(ecx + 10)].mean(axis=(0, 1))
        bot_skin = rgb[int(ecy + ry + 2):int(ecy + ry + 6), int(ecx - 10):int(ecx + 10)].mean(axis=(0, 1))
        for y in range(y0, y1 + 1):
            t_v = np.clip((y - (ecy - ry)) / (2.0 * ry), 0.0, 1.0)
            fill_col = top_skin * (1.0 - t_v) + bot_skin * t_v
            for x in range(x0, x1 + 1):
                d = ((x - ecx) / rx) ** 2 + ((y - ecy) / ry) ** 2
                if d < 1.25:
                    w = 1.0 - np.clip((d - 0.65) / 0.60, 0.0, 1.0)
                    out[y, x] = out[y, x] * (1.0 - w) + fill_col * w
    return out


def bilinear_sample(img, x, y):
    """双线性采样 (H, W, 3) 浮点图，支持标量或 numpy 数组。"""
    h, w, _ = img.shape
    x = np.clip(x, 0.0, w - 1.001)
    y = np.clip(y, 0.0, h - 1.001)
    x0 = np.floor(x).astype(np.int32)
    y0 = np.floor(y).astype(np.int32)
    x1 = np.minimum(x0 + 1, w - 1)
    y1 = np.minimum(y0 + 1, h - 1)
    fx = (x - x0)[..., None]
    fy = (y - y0)[..., None]
    c00 = img[y0, x0]
    c10 = img[y0, x1]
    c01 = img[y1, x0]
    c11 = img[y1, x1]
    return (c00 * (1 - fx) + c10 * fx) * (1 - fy) + (c01 * (1 - fx) + c11 * fx) * fy


def make_image_from_rgba(name, rgba_u8):
    h, w, _ = rgba_u8.shape
    flipped = np.ascontiguousarray(rgba_u8[::-1, :, :], dtype=np.float32) / 255.0
    img = bpy.data.images.new(name, width=w, height=h, alpha=True, float_buffer=False)
    img.colorspace_settings.name = "sRGB"
    img.pixels.foreach_set(flipped.ravel())
    img.pack()
    return img


def make_unlit_blend_mat(name, image, alpha_blend=False, double_sided=True):
    """保留四视图原图皮克斯级柔和光影的自发光 PBR 材质（防止 Three.js 强光冲白或泛塑料感）。"""
    mat = bpy.data.materials.new(name)
    mat.use_nodes = True
    mat.use_backface_culling = not double_sided
    nt = mat.node_tree
    nt.nodes.clear()
    out = nt.nodes.new("ShaderNodeOutputMaterial")
    bsdf = nt.nodes.new("ShaderNodeBsdfPrincipled")
    # 少量漫反射 (0.12) 保留轻微转头立体光影，主力 Emission (0.92) 忠实还原原图皮克斯电影质感！
    bsdf.inputs["Base Color"].default_value = (0.0, 0.0, 0.0, 1.0)
    bsdf.inputs["Roughness"].default_value = 0.85
    bsdf.inputs["Metallic"].default_value = 0.0
    if "Specular IOR Level" in bsdf.inputs:
        bsdf.inputs["Specular IOR Level"].default_value = 0.08
    tex = nt.nodes.new("ShaderNodeTexImage")
    tex.image = image
    tex.extension = "EXTEND"
    nt.links.new(tex.outputs["Color"], bsdf.inputs["Emission Color"])
    bsdf.inputs["Emission Strength"].default_value = 0.96
    if alpha_blend:
        nt.links.new(tex.outputs["Alpha"], bsdf.inputs["Alpha"])
        mat.blend_method = "BLEND"
    nt.links.new(bsdf.outputs["BSDF"], out.inputs["Surface"])
    return mat


def make_simple_mat(name, base_rgb, roughness=0.80, emission_strength=0.18):
    mat = bpy.data.materials.new(name)
    mat.use_nodes = True
    nt = mat.node_tree
    nt.nodes.clear()
    out = nt.nodes.new("ShaderNodeOutputMaterial")
    bsdf = nt.nodes.new("ShaderNodeBsdfPrincipled")
    bsdf.inputs["Base Color"].default_value = (*base_rgb, 1.0)
    bsdf.inputs["Roughness"].default_value = roughness
    bsdf.inputs["Emission Color"].default_value = (*base_rgb, 1.0)
    bsdf.inputs["Emission Strength"].default_value = emission_strength
    nt.links.new(bsdf.outputs["BSDF"], out.inputs["Surface"])
    return mat


def make_empty(name, loc_three=(0.0, 0.0, 0.0), parent=None):
    obj = bpy.data.objects.new(name, None)
    obj.empty_display_type = "PLAIN_AXES"
    obj.empty_display_size = 0.08
    obj.location = tb(*loc_three)
    bpy.context.scene.collection.objects.link(obj)
    if parent is not None:
        obj.parent = parent
    return obj


def link_mesh(name, bm, mat=None, parent=None, loc_three=(0.0, 0.0, 0.0), smooth=True, recalc_normals=True):
    if recalc_normals:
        bmesh.ops.recalc_face_normals(bm, faces=bm.faces)
    mesh = bpy.data.meshes.new(name)
    bm.to_mesh(mesh)
    bm.free()
    if smooth:
        mesh.polygons.foreach_set("use_smooth", [True] * len(mesh.polygons))
    mesh.update()
    obj = bpy.data.objects.new(name, mesh)
    obj.location = tb(*loc_three)
    bpy.context.scene.collection.objects.link(obj)
    if mat is not None:
        mesh.materials.append(mat)
    if parent is not None:
        obj.parent = parent
    return obj


def build_lofted_part(name, rgb_front_src, rgb_sheet, ys_all, x_l_all, x_r_all, z_f_all, z_b_all,
                      y_px_start, y_px_end, pivot_y, parent=None, tex_w=1024, tex_h=1024,
                      n_u=96, n_v=64, add_face_relief=False):
    """基于四视图轮廓构建封闭光滑 3D 网格，并烘焙 360° 四视图融合贴图！"""
    # 在 [y_px_start, y_px_end] 内均匀采样 n_v 行
    y_rows_px = np.linspace(y_px_start, y_px_end, n_v)
    xl = np.interp(y_rows_px, ys_all, x_l_all)
    xr = np.interp(y_rows_px, ys_all, x_r_all)
    zf = np.interp(y_rows_px, ys_all, z_f_all)
    zb = np.interp(y_rows_px, ys_all, z_b_all)

    # 顶/底优雅微收封口
    bm = bmesh.new()
    uv_layer = bm.loops.layers.uv.new("UVMap")
    phis = np.linspace(-pi, pi, n_u, endpoint=False)  # phi=0 为正前 (+Z), +pi/2 为右 (+X), -pi/2 为左 (-X)

    # 预计算网格顶点世界坐标 (n_v, n_u, 3) 便于法向估计与四视图纹理烘焙
    P = np.zeros((n_v, n_u, 3), dtype=np.float32)
    for j in range(n_v):
        y3d = px_to_y3d(y_rows_px[j])
        cx = 0.5 * (xl[j] + xr[j])
        rx = max(0.02, 0.5 * (xr[j] - xl[j]))
        rf = max(0.02, zf[j])
        rb = max(0.02, zb[j])
        for i, ph in enumerate(phis):
            sp, cp = sin(ph), cos(ph)
            x = cx + rx * sp
            z = (rf * cp) if cp >= 0.0 else (rb * cp)
            if add_face_relief and cp > 0.2:
                # 细腻微调面部正面立体起伏（鼻梁/鼻尖微翘、脸颊微润）
                dy_nose = (y_rows_px[j] - 392.0) / 14.0
                dx_nose = x / 0.055
                z += 0.042 * exp(-(dy_nose ** 2 + dx_nose ** 2)) * max(0.0, cp)
            P[j, i] = (x, y3d, z)

    # 创建顶点（相对 pivot_y 转为局部坐标）
    rings = []
    for j in range(n_v):
        ring = [bm.verts.new(tb(P[j, i, 0], P[j, i, 1] - pivot_y, P[j, i, 2])) for i in range(n_u)]
        rings.append(ring)

    for j in range(n_v - 1):
        v0 = 1.0 - j / (n_v - 1)
        v1 = 1.0 - (j + 1) / (n_v - 1)
        for i in range(n_u):
            inext = (i + 1) % n_u
            u0 = i / n_u
            u1 = (i + 1) / n_u
            f = bm.faces.new((rings[j][i], rings[j + 1][i], rings[j + 1][inext], rings[j][inext]))
            for lp, uv in zip(f.loops, [(u0, v0), (u0, v1), (u1, v1), (u1, v0)]):
                lp[uv_layer].uv = uv

    # 封顶和封底
    top_c = bm.verts.new(tb(0.0, px_to_y3d(y_px_start) - pivot_y + 0.01, 0.0))
    bot_c = bm.verts.new(tb(0.0, px_to_y3d(y_px_end) - pivot_y - 0.01, 0.0))
    for i in range(n_u):
        inext = (i + 1) % n_u
        f1 = bm.faces.new((top_c, rings[0][i], rings[0][inext]))
        for lp in f1.loops:
            lp[uv_layer].uv = (i / n_u, 0.995)
        f2 = bm.faces.new((bot_c, rings[-1][inext], rings[-1][i]))
        for lp in f2.loops:
            lp[uv_layer].uv = (i / n_u, 0.005)

    # --- 烘焙 360° 四视图融合贴图 (tex_h x tex_w) ---
    # 贴图行 r=0 对应顶部 (v_uv=1.0 -> y_px_start)，行 r=tex_h-1 对应底部 (v_uv=0.0 -> y_px_end)
    # 贴图列 c=0..tex_w-1 对应 phi = -pi .. +pi
    uu = np.linspace(0.0, 1.0, tex_w, endpoint=False, dtype=np.float32)
    vv = np.linspace(0.0, 1.0, tex_h, dtype=np.float32)
    phi_grid = -pi + 2.0 * pi * uu[None, :]  # (1, W)
    y_px_grid = (y_px_start + (y_px_end - y_px_start) * vv)[:, None]  # (H, 1)

    xl_g = np.interp(y_px_grid[:, 0], ys_all, x_l_all)[:, None]
    xr_g = np.interp(y_px_grid[:, 0], ys_all, x_r_all)[:, None]
    zf_g = np.interp(y_px_grid[:, 0], ys_all, z_f_all)[:, None]
    zb_g = np.interp(y_px_grid[:, 0], ys_all, z_b_all)[:, None]

    cx_g = 0.5 * (xl_g + xr_g)
    rx_g = np.maximum(0.02, 0.5 * (xr_g - xl_g))
    rf_g = np.maximum(0.02, zf_g)
    rb_g = np.maximum(0.02, zb_g)

    sp = np.sin(phi_grid)
    cp = np.cos(phi_grid)
    x_g = cx_g + rx_g * sp
    z_g = np.where(cp >= 0.0, rf_g * cp, rb_g * cp)

    # 近似外法向 (nx, nz)
    nx = sp
    nz = cp

    # 四个正交视角投影像素坐标 + 前景遮罩过滤（彻底消除侧面浅灰背景渗入发梢！）
    shrink = 0.965
    xf = CX_FRONT + (x_g * shrink) / SCALE
    xb = CX_BACK - (x_g * shrink) / SCALE
    xl_s = CX_LEFT - (z_g * shrink) / SCALE
    xr_s = CX_RIGHT + (z_g * shrink) / SCALE

    col_front = bilinear_sample(rgb_front_src, xf, y_px_grid)
    col_back = bilinear_sample(rgb_sheet, xb, y_px_grid)
    col_left = bilinear_sample(rgb_sheet, xl_s, y_px_grid)
    col_right = bilinear_sample(rgb_sheet, xr_s, y_px_grid)

    def fg_weight(col):
        lum = col.mean(axis=-1)
        sat = col.max(axis=-1) - col.min(axis=-1)
        # 浅灰/纯白背景权重压至极低 (0.01)，确保绝不把白背景混进头发边缘！
        is_bg = (lum > 188.0) & (sat < 14.0)
        return np.where(is_bg, 0.01, 1.0).astype(np.float32)

    # 正面权重略锐利，彻底消除 45° 处 </> 发夹重影！
    w_f = (np.maximum(0.0, nz) ** 3.2) * fg_weight(col_front)
    w_b = (np.maximum(0.0, -nz) ** 3.2) * fg_weight(col_back)
    w_l = (np.maximum(0.0, nx) ** 3.4) * fg_weight(col_left)
    w_r = (np.maximum(0.0, -nx) ** 3.4) * fg_weight(col_right)
    w_sum = (w_f + w_b + w_l + w_r)[..., None] + 1e-6

    blended = (
        col_front * w_f[..., None]
        + col_back * w_b[..., None]
        + col_left * w_l[..., None]
        + col_right * w_r[..., None]
    ) / w_sum

    rgba = np.concatenate([np.clip(blended, 0, 255), np.full((tex_h, tex_w, 1), 255.0)], axis=-1).astype(np.uint8)
    img = make_image_from_rgba(f"Tex_{name}", rgba)
    mat = make_unlit_blend_mat(f"Mat_{name}", img)
    obj = link_mesh(name, bm, mat=mat, parent=parent)
    return obj, (xl, xr, zf, y_rows_px)


def build_animated_eyes(head_pivot, rgb_orig, ys_all, z_f_all):
    """直接从参考图 FRONT 视图精准提取高清眼白+上睫毛与深黑咖虹膜，挂到 EyeL/EyeR 与 IrisL/IrisR！"""
    # 实测眼心坐标
    eye_specs = [
        ("L", -1.0, 369.5, 357.5),
        ("R",  1.0, 449.5, 358.0),
    ]

    # 生成高清深黑咖宝石虹膜贴图（取色自参考图深咖大眸）
    size = 256
    yy, xx = np.mgrid[0:size, 0:size].astype(np.float32)
    x = (xx / (size - 1) - 0.5) * 2.0
    y = (yy / (size - 1) - 0.5) * 2.0
    rad = np.sqrt(x * x + y * y)
    t_v = np.clip((y + 0.6) / 1.5, 0.0, 1.0)
    r = 34.0 + 70.0 * (t_v ** 1.7)
    g = 24.0 + 44.0 * (t_v ** 1.8)
    b = 24.0 + 38.0 * (t_v ** 1.9)
    pupil = 1.0 - np.clip((rad - 0.42) / 0.12, 0.0, 1.0)
    r = r * (1 - pupil) + 16.0 * pupil
    g = g * (1 - pupil) + 12.0 * pupil
    b = b * (1 - pupil) + 14.0 * pupil
    # 清晰左偏上白高光 + 极微右下小亮点
    dx1, dy1 = (x + 0.34) / 0.24, (y + 0.28) / 0.22
    hi1 = 1.0 - np.clip((dx1 * dx1 + dy1 * dy1 - 0.65) / 0.35, 0.0, 1.0)
    dx2, dy2 = (x - 0.30) / 0.11, (y - 0.32) / 0.10
    hi2 = (1.0 - np.clip((dx2 * dx2 + dy2 * dy2 - 0.6) / 0.4, 0.0, 1.0)) * 0.55
    hi = np.clip(hi1 + hi2, 0.0, 1.0)
    r = r * (1 - hi) + 255.0 * hi
    g = g * (1 - hi) + 252.0 * hi
    b = b * (1 - hi) + 254.0 * hi
    alpha = (1.0 - np.clip((rad - 0.88) / 0.10, 0.0, 1.0)) * np.clip((y - (-0.78)) / 0.14, 0.0, 1.0)
    iris_rgba = np.stack([np.clip(r, 0, 255), np.clip(g, 0, 255), np.clip(b, 0, 255), np.clip(alpha * 255, 0, 255)], axis=-1).astype(np.uint8)
    mat_iris = make_unlit_blend_mat("Mat_IrisRef", make_image_from_rgba("Tex_IrisRef", iris_rgba), alpha_blend=True)

    # 眼白材质（暖珍珠白 + 顶部眼睑淡影）
    u_s = np.linspace(0.0, 1.0, 128, dtype=np.float32)[None, :]
    v_s = np.linspace(0.0, 1.0, 128, dtype=np.float32)[:, None]
    sh = np.clip((0.40 - v_s) / 0.40, 0.0, 1.0) ** 1.4
    sr = np.broadcast_to(248.0 * (1 - sh * 0.22) + 170.0 * (sh * 0.22), (128, 128))
    sg = np.broadcast_to(242.0 * (1 - sh * 0.25) + 158.0 * (sh * 0.25), (128, 128))
    sb = np.broadcast_to(244.0 * (1 - sh * 0.20) + 166.0 * (sh * 0.20), (128, 128))
    sclera_rgba = np.stack([sr, sg, sb, np.full((128, 128), 255.0)], axis=-1).astype(np.uint8)
    mat_sclera = make_unlit_blend_mat("Mat_ScleraRef", make_image_from_rgba("Tex_ScleraRef", sclera_rgba))
    mat_lash = make_simple_mat("Mat_LashRef", (0.04, 0.03, 0.035), roughness=0.5, emission_strength=0.05)

    for side_name, sgn, ecx_px, ecy_px in eye_specs:
        ex = (ecx_px - CX_FRONT) * SCALE
        ey_world = px_to_y3d(ecy_px)
        ey_local = ey_world - HEAD_PIVOT_Y
        zf_row = float(np.interp(ecy_px, ys_all, z_f_all))
        # 估算该眼位表面 Z
        rx_row = 0.78
        phi_e = np.arcsin(np.clip(ex / rx_row, -0.8, 0.8))
        ez = zf_row * cos(phi_e)
        slope_x = -zf_row * sin(phi_e) / max(0.2, rx_row * cos(phi_e))

        eye_node = make_empty(f"Eye{side_name}", loc_three=(ex, ey_local, ez), parent=head_pivot)

        hw = 0.112
        hh = 0.062

        def top_y(eu):
            u_c = max(-0.999, min(0.999, eu))
            return hh * (0.90 * ((1.0 - u_c ** 4) ** 0.42)) + 0.012 * u_c

        def bot_y(eu):
            u_c = max(-0.999, min(0.999, eu))
            return -hh * 0.90 * ((1.0 - u_c ** 2) ** 0.60) + 0.008 * u_c

        # 1) 眼白
        bm_s = bmesh.new()
        uv_s = bm_s.loops.layers.uv.new("UVMap")
        nu, nv = 20, 10
        grid = []
        for j in range(nv + 1):
            vf = j / nv
            row = []
            for i in range(nu + 1):
                uf = i / nu
                lx_n = (uf - 0.5) * 2.0
                eu = lx_n * sgn
                px = lx_n * hw
                py = bot_y(eu) + vf * (top_y(eu) - bot_y(eu))
                pz = slope_x * px * 0.85 + 0.012 - 0.12 * (px * px)
                row.append(bm_s.verts.new(tb(px, py, pz)))
            grid.append(row)
        for j in range(nv):
            for i in range(nu):
                f = bm_s.faces.new((grid[j][i], grid[j][i + 1], grid[j + 1][i + 1], grid[j + 1][i]))
                for lp, uv in zip(f.loops, [(i / nu, j / nv), ((i + 1) / nu, j / nv), ((i + 1) / nu, (j + 1) / nv), (i / nu, (j + 1) / nv)]):
                    lp[uv_s].uv = uv
        link_mesh(f"Sclera{side_name}", bm_s, mat=mat_sclera, parent=eye_node, recalc_normals=False)

        # 2) 虹膜 IrisL / IrisR（初始位置 (0,0,0)，永不穿模！）
        bm_i = bmesh.new()
        uv_i = bm_i.loops.layers.uv.new("UVMap")
        n_ang = 28
        irx, iry = 0.062, 0.060
        c_v = bm_i.verts.new(tb(0.0, 0.0, 0.026))
        ring = []
        for a in range(n_ang):
            ang = 2.0 * pi * a / n_ang
            px, py = irx * cos(ang), iry * sin(ang)
            pz = slope_x * px * 0.85 + 0.026
            ring.append(bm_i.verts.new(tb(px, py, pz)))
        for a in range(n_ang):
            an = (a + 1) % n_ang
            a0, a1 = 2.0 * pi * a / n_ang, 2.0 * pi * an / n_ang
            f = bm_i.faces.new((c_v, ring[a], ring[an]))
            for lp, uv in zip(f.loops, [(0.5, 0.5), (0.5 + 0.5 * cos(a0), 0.5 + 0.5 * sin(a0)), (0.5 + 0.5 * cos(a1), 0.5 + 0.5 * sin(a1))]):
                lp[uv_i].uv = uv
        link_mesh(f"Iris{side_name}", bm_i, mat=mat_iris, parent=eye_node, recalc_normals=False)

        # 3) 精致猫眼黑上眼线（随眨眼一起丝滑闭合！）
        bm_l = bmesh.new()
        l_rings = []
        n_ul = 22
        pts = []
        thicks = []
        for k in range(n_ul):
            t = k / (n_ul - 1)
            eu = -1.02 + t * 2.24
            px = sgn * eu * hw
            if eu <= 1.0:
                py = top_y(eu) + 0.002
                th = 0.005 + 0.010 * (sin(t * pi) ** 0.6) + 0.006 * (t ** 2)
            else:
                over = eu - 1.0
                py = top_y(0.999) + 0.002 + over * 0.095
                th = max(0.002, 0.015 * (1.0 - over / 0.24))
            pts.append((px, py))
            thicks.append(th)
        for idx, ((px, py), ht) in enumerate(zip(pts, thicks)):
            p0, p1 = pts[max(0, idx - 1)], pts[min(n_ul - 1, idx + 1)]
            tx, ty = p1[0] - p0[0], p1[1] - p0[1]
            tl = sqrt(tx * tx + ty * ty) + 1e-8
            nx, ny = -ty / tl, tx / tl
            if ny < 0:
                nx, ny = -nx, -ny
            bz = slope_x * px * 0.85 + 0.033
            l_rings.append([bm_l.verts.new(tb(px + nx * ht * cos(2 * pi * m / 6),
                                              py + ny * ht * cos(2 * pi * m / 6),
                                              bz + 0.008 * sin(2 * pi * m / 6))) for m in range(6)])
        for idx in range(n_ul - 1):
            for m in range(6):
                mn = (m + 1) % 6
                bm_l.faces.new((l_rings[idx][m], l_rings[idx + 1][m], l_rings[idx + 1][mn], l_rings[idx][mn]))
        bm_l.faces.new(l_rings[0][::-1])
        bm_l.faces.new(l_rings[-1])
        link_mesh(f"UpperLash{side_name}", bm_l, mat=mat_lash, parent=eye_node)


def build_hands():
    """与参考图同色系的 Q 版小手（待机藏于底缘下，工作/等待/开心自动弹起互动！）。"""
    mat_skin = make_simple_mat("Mat_HandSkin", (0.92, 0.72, 0.65), roughness=0.82, emission_strength=0.22)
    mat_cuff = make_simple_mat("Mat_HandCuff", (0.16, 0.14, 0.19), roughness=0.88, emission_strength=0.06)
    mat_trim = make_simple_mat("Mat_HandTrim", (0.42, 0.28, 0.68), roughness=0.80, emission_strength=0.10)

    for side_name, sgn in (("L", -1.0), ("R", 1.0)):
        hand_root = make_empty(f"Hand{side_name}", loc_three=(sgn * 0.56, -0.045, 0.76))
        bm_p = bmesh.new()
        bmesh.ops.create_uvsphere(bm_p, u_segments=20, v_segments=14, radius=1.0)
        for v in bm_p.verts:
            tx, ty, tz = v.co.x, v.co.z, -v.co.y
            taper = 1.0 - 0.22 * max(0.0, -ty)
            v.co = Vector(tb(tx * 0.105 * taper, ty * 0.112 - 0.108, tz * 0.084 * taper))
        link_mesh(f"Palm{side_name}", bm_p, mat=mat_skin, parent=hand_root)

        bm_th = bmesh.new()
        bmesh.ops.create_uvsphere(bm_th, u_segments=12, v_segments=8, radius=1.0)
        for v in bm_th.verts:
            tx, ty, tz = v.co.x, v.co.z, -v.co.y
            px, py, pz = tx * 0.042, ty * 0.068, tz * 0.040
            ang = -sgn * 0.48
            rx, ry = px * cos(ang) - py * sin(ang), px * sin(ang) + py * cos(ang)
            v.co = Vector(tb(rx - sgn * 0.084, ry - 0.098, pz + 0.022))
        link_mesh(f"Thumb{side_name}", bm_th, mat=mat_skin, parent=hand_root)

        bm_cf = bmesh.new()
        n_s, n_h = 20, 5
        c_rings = [[bm_cf.verts.new(tb((0.115 - 0.010 * (j / (n_h - 1))) * cos(2 * pi * i / n_s),
                                       -0.30 + (j / (n_h - 1)) * 0.13,
                                       (0.115 - 0.010 * (j / (n_h - 1))) * 0.88 * sin(2 * pi * i / n_s)))
                    for i in range(n_s)] for j in range(n_h)]
        for j in range(n_h - 1):
            for i in range(n_s):
                inext = (i + 1) % n_s
                bm_cf.faces.new((c_rings[j][i], c_rings[j][inext], c_rings[j + 1][inext], c_rings[j + 1][i]))
        bm_cf.faces.new(c_rings[0][::-1])
        bm_cf.faces.new(c_rings[-1])
        link_mesh(f"Cuff{side_name}", bm_cf, mat=mat_cuff, parent=hand_root)

        bm_tr = bmesh.new()
        tr_rings = [[bm_tr.verts.new(tb((0.108 + 0.010 * cos(2 * pi * k / 8)) * cos(2 * pi * i / 20),
                                        -0.172 + 0.010 * sin(2 * pi * k / 8),
                                        (0.108 + 0.010 * cos(2 * pi * k / 8)) * 0.88 * sin(2 * pi * i / 20)))
                     for k in range(8)] for i in range(20)]
        for i in range(20):
            inext = (i + 1) % 20
            for k in range(8):
                kn = (k + 1) % 8
                bm_tr.faces.new((tr_rings[i][k], tr_rings[inext][k], tr_rings[inext][kn], tr_rings[i][kn]))
        link_mesh(f"CuffTrim{side_name}", bm_tr, mat=mat_trim, parent=hand_root)


def main():
    bpy.ops.wm.read_factory_settings(use_empty=True)
    bpy.context.preferences.filepaths.save_version = 0

    rgb_sheet = load_ref_rgb()
    ys_all, x_l_all, x_r_all, z_f_all, z_b_all = extract_silhouettes(rgb_sheet)
    rgb_front_no_eyes = inpaint_front_eyes(rgb_sheet)

    # 1) 头部总枢轴节点（mascot.js 驱动 head.rotation.x/y/z）
    head_pivot = make_empty("Head", loc_three=(0.0, HEAD_PIVOT_Y, 0.0))

    # 2) 基于四视图重建 3D 头部网格 + 360° 融合贴图（y_px 196..456）
    build_lofted_part(
        "HeadMesh", rgb_front_no_eyes, rgb_sheet,
        ys_all, x_l_all, x_r_all, z_f_all, z_b_all,
        y_px_start=Y_TOP_PX, y_px_end=456.0, pivot_y=HEAD_PIVOT_Y,
        parent=head_pivot, tex_w=768, tex_h=768, n_u=96, n_v=64, add_face_relief=True,
    )

    # 3) 独立可动眼部（EyeL/EyeR + IrisL/IrisR）
    build_animated_eyes(head_pivot, rgb_sheet, ys_all, z_f_all)

    # 4) 基于四视图重建 3D 颈部 + 耳机 + 连帽衫上半身（y_px 444..670）
    build_lofted_part(
        "BodyMesh", rgb_sheet, rgb_sheet,
        ys_all, x_l_all, x_r_all, z_f_all, z_b_all,
        y_px_start=444.0, y_px_end=Y_BOT_PX, pivot_y=0.0,
        parent=None, tex_w=768, tex_h=768, n_u=96, n_v=56, add_face_relief=False,
    )

    # 5) 独立可动 Q 版小手（HandL / HandR）
    build_hands()

    BLEND_OUT.parent.mkdir(parents=True, exist_ok=True)
    GLB_OUT.parent.mkdir(parents=True, exist_ok=True)
    bpy.ops.wm.save_as_mainfile(filepath=str(BLEND_OUT), compress=True)
    bpy.ops.export_scene.gltf(
        filepath=str(GLB_OUT),
        export_format="GLB",
        export_yup=True,
        export_texcoords=True,
        export_normals=True,
        export_materials="EXPORT",
        export_image_format="AUTO",
        export_animations=False,
    )
    print(f"OK: saved {BLEND_OUT} ({BLEND_OUT.stat().st_size} bytes)")
    print(f"OK: exported {GLB_OUT} ({GLB_OUT.stat().st_size} bytes)")


if __name__ == "__main__":
    main()
