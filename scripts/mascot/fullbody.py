"""Blender 5.3.1 -b -t 6 -P scripts/mascot/fullbody.py
Coordinates in the turnaround's pixels: x from centre, y down, d towards camera.
"""
import sys
from pathlib import Path
from math import pi
import bpy
import numpy as np
from mathutils import Vector

sys.path.insert(0, str(Path(__file__).resolve().parent))
import model as v4
import hands
import rig

bpy.ops.wm.read_factory_settings(use_empty=True)
bpy.context.preferences.filepaths.save_version = 0
root = v4.ROOT
v4.REF_SHEET = root/'assets/Gemini_Generated_Image_0c853a08097955a9.jpeg'
sheet = v4.load_ref_rgb()
scene = bpy.context.scene
unit = 1/500
origin = (0,1422,0)


def xyz(x,y,d):
    return Vector((x,-d,-y))*unit


def joint(name, pivot, parent=None):
    ob = bpy.data.objects.new(name,None)
    scene.collection.objects.link(ob)
    ob.parent = parent
    ob.location = xyz(*pivot)-xyz(*(parent['pivot'] if parent else origin))
    ob['pivot'] = pivot
    ob.empty_display_size = .035
    return ob


def smooth(x):
    u = np.clip(x,0,1)
    return u*u*(3-2*u)


def paint(kind, x, y, d, angle, side, closed=False):
    """Use local cylindrical coordinates around each piece. Illustration details
    are confined to the visible panels, never projected through the mesh."""
    a = abs(angle)
    sn = np.sin(angle)
    cs = np.cos(angle)

    def sample(u,v):
        return v4.bilinear_sample(sheet,u,v)

    def blend(base,detail,mask):
        return base+(detail-base)*np.asarray(mask)[...,None]

    def band(lo,hi):
        return 1-smooth((a-lo)/(hi-lo))

    def shade(rgb,light):
        return np.array(rgb)*light[...,None]

    if kind=='hair':
        # A single periodic field follows the locks around the crown and nape.
        flow = angle+.095*np.sin((y-222)/32+2*cs)+.045*np.sin(5*angle+y/53)
        lock = 16*flow+1.6*np.sin(4*flow)
        gloss = np.exp(-((y-263-24*np.sin(3*flow))/36)**2)
        fibres = .041*np.sin(113*flow)+.026*np.cos(247*flow)+.018*np.sin(421*flow)
        value = (.92+.22*np.cos(lock)+.082*np.sin(2*lock)+fibres+
                 .42*gloss+.17*np.sin(y/26+4*flow))* (.79+.21*smooth((445-y)/34))
        hair = shade([54,43,47],value)
        # Only the fringe contains the pin. Fade into the locks above the ears.
        fringe = sample(410+x*.98,np.maximum(y,222))
        mask = band(.88,1.34)*smooth((y-211)/28)*smooth((348-y)/28)
        hair = blend(hair,fringe,mask)
        rear = sample(2310-x*.84,np.clip(y,240,414))
        hair = blend(hair,rear,(1-band(2.05,2.52))*smooth((y-225)/46)*smooth((439-y)/40))
        return blend([36,27,32],hair,smooth((y-203)/9))
    if kind=='face':
        skin = shade([240,187,165],.81+.15*np.maximum(cs,0)+.035*np.cos((y-373)/32))
        # Retain the eye corners, taper before reaching hair in the source.
        width = np.interp(y,[268,332,360,390,410,430,445],[18,65,69,66,59,35,11])
        # The reference has a shadow under the lip. Isolate the lip itself
        # so that the shadow cannot stretch diagonally around the jaw.
        jaw = shade([244,195,174], .86+.14*np.maximum(cs,0)-.046*smooth((y-423)/24))
        skin = blend(skin,jaw,smooth((y-380)/28))
        cheeks = band(.88,1.36)*smooth((width-abs(x))/13)*(1-smooth((y-389)/20))
        lips = (1-smooth((abs(x)-13)/6))*(1-smooth((abs(y-413)-3)/5))*band(.42,.68)
        face = blend(skin,sample(410+x,y),np.maximum(cheeks,lips))
        if closed:
            # Relax the inner brows, and replace the exposed eyes with graduated
            # lids. The lash follows the cheek and tapers at both ends.
            face = blend(skin,sample(410+x,y),cheeks)
            eye = abs(x)-39
            relax = np.exp(-((y-334)/11)**2)*smooth((55-abs(x))/26)
            relaxed = sample(410+x,y+4*relax)
            face = blend(face,relaxed,band(.78,1.15)*smooth((344-y)/6)*relax)
            # Continue each side's own skin gradient across the open eye.
            # Median strips reject individual strands of hair and lash tips.
            def strip(row):
                offsets = np.arange(-3,4)
                columns = np.arange(410-58,410+59)
                pixels = sheet[row-1:row+2,columns[:,None]+offsets]
                line = np.median(pixels,axis=(0,2))
                # Smooth only the sampled colours, before drawing the lashes.
                weights = np.exp(-.5*(np.arange(-10,11)/4)**2)
                windows = np.lib.stride_tricks.sliding_window_view(
                    np.pad(line,((10,10),(0,0)),mode='edge'),len(weights),axis=0)
                return windows @ (weights/weights.sum())
            stops = np.stack((strip(342),strip(377)))
            lid_skin = v4.bilinear_sample(stops,x+58,(y-342)/35)
            lid_skin = blend(skin,lid_skin,cheeks)
            # Preserve the bridge, temples and existing cheek colour.
            upper = 344 - .15*eye
            mask = smooth((y-upper+3)/5)*smooth((379-y)/6)
            mask *= smooth((abs(x)-11)/8)*band(1.14,1.38)
            face = blend(face,lid_skin,mask)
            u = eye/21
            arc = 366 - 5.8*u*u - 1.3*u
            pen = smooth((u+1.05)/.44)*smooth((1.16-u)/.31)
            thickness = (2.05+.66*u)*pen
            lash = smooth((thickness+.36-abs(y-arc))/.85)*pen
            for k in range(2):
                dx = eye-14-3*k
                lash = np.maximum(lash,smooth((dx+1)/2)*smooth((6-dx)/3)*
                    smooth((1.55-.16*dx-abs(y-arc+dx*(.75-.2*k)))/.8))
            crease = .25*np.exp(-((y-arc+5.8)/1.15)**2)*pen
            face = blend(face,[161,84,83],crease*band(.9,1.25))
            face = blend(face,[52,26,38],lash*band(.98,1.28))
            # Small upturn at rest keeps the expression soft during a stretch.
            face = blend(face,[243,144,138],.24*np.exp(-(x/12)**2-((y-414)/4)**2)*band(.42,.65))
            smile = smooth((1.25-abs(y-413+.022*x*x))/.93)*smooth((12-abs(x))/5)
            return blend(face,[130,62,69],.9*smile*band(.42,.65))
        # Resolve details smaller than a pixel in the model sheet in local UVs.
        dx = abs(x)-38
        dy = y-360+.21*dx
        iris = np.hypot(dx, y-359)
        theta = np.arctan2(y-359,dx)
        inside = band(.68,1.1)*smooth((11.7-iris)/1.4)*smooth((dy+7)/3)
        rays = .07*np.cos(43*theta)+.06*np.cos(27*theta+iris)
        brown = shade([100,60,44],(.42+.65*smooth((dy+4)/13)+rays)*(.7+.3*smooth((11-iris)/3)))
        brown = blend(brown,[31,20,25],smooth((6.5-iris)/1.1))
        brown = blend(brown,[255,249,234],smooth((1.9-np.hypot(x-np.sign(x)*38+3,y-357))/1.1))
        brown = blend(brown,[225,170,124],smooth((1.05-np.hypot(x-np.sign(x)*38-4,y-365))/.8))
        face = blend(face,brown,inside)
        lid = 351-.19*dx+.013*dx**2-6*smooth((dx-15)/8)
        liner = smooth((2.2-abs(y-lid))/1.25)*smooth((dx+19)/9)*smooth((26-dx)/6)
        face = blend(face,[42,25,29],liner*band(.9,1.24))
        lip = smooth((1.18-abs(y-411.6-.012*x*x))/.9)*smooth((15-abs(x))/6)
        return blend(face,[140,74,66],.72*lip*band(.42,.65))
    if kind in ('neck','jacket'):
        # The neck meets the chest at different angles. Fade angular shading
        # out before the intersection so both surfaces agree along the seam.
        side_light = 1-.09*(1-cs)*smooth((467-y)/18)
        collar_skin = shade([238,183,157],(.62+.33*smooth((y-431)/53))*side_light)
        if kind=='neck':
            return collar_skin
    if kind=='ear':
        return blend(shade([212,141,119],.92+.08*cs),
                     sample(1079-(d-35)*.64,np.clip(y,351,392)),smooth((side*sn+.3)/.91))
    # Periodic weave and soft folds cover the entire circumference, including
    # the areas hidden by hands, pockets or the adjoining limb in the sheet.
    weave = .022*np.cos(140*angle)+.014*np.sin(2*y+60*angle)
    folds = .08*np.cos(y/23+3*angle)+.04*np.sin(y/9+2*angle)
    fabric = shade([48,43,54],.94+.11*cs+.08*np.cos(4*angle)+folds+weave)
    if kind=='jacket':
        front = sample(410+x,np.clip(y,480,867))
        cord = smooth((10-abs(abs(x)-67))/4)*smooth((657-y)/10)*smooth((y-525)/10)
        front = blend(front,sample(410+np.sign(x)*81,np.clip(y,540,660)),cord)
        # A single U-shaped opening and a constant-width binding. Keep the
        # headphones and their baked shadows out of the entire upper chest.
        edge = np.hypot(x,(y-470)*.92)-39
        rib = .07*np.exp(-((edge-1.6)/1.2)**2)-.13*np.exp(-((edge-6)/1.45)**2)
        opening = 35+21*np.exp(-((y-507)/47)**2)-7*smooth((481-y)/22)
        inside = opening-abs(x)
        shirt = shade([236,232,235],.99+.025*np.cos(x/15)+rib
                      -.13*np.exp(-(inside/8)**2)+.012*np.sin(y/6+x/14))
        bib = blend(shirt,collar_skin,1-smooth((edge+.8)/1.7))
        bib = blend(fabric,bib,smooth((inside+1.6)/3.2))
        front = blend(bib,front,smooth((y-549)/37))
        body = blend(fabric,front,band(.72,1.13))
        back = sample(2310-x*.91,np.clip(y,472,860))
        body = blend(body,back,(1-band(1.93,2.43))*smooth((y-604)/28))
        welt = shade([49,41,62],.88+.12*np.cos(3*angle)+.07*np.cos(154*angle))
        return blend(body,welt,smooth((y-835)/6)*(1-band(.33,.59)))
    if kind=='sleeve':
        outer = sample(1082-39*cs,np.clip(y,557,785))
        fabric = blend(fabric,outer,.82*smooth((sn*side-.2)/.7))
        mid = np.interp(y,[501,552,608,667,704,739,766,780,802,815],
                        [102,113,139,172,190,212,228,232,245,252])
        panel = sample(410+side*mid+sn*38,np.clip(y,524,791))
        fabric = blend(fabric,panel,(.64*band(.65,1.32))*smooth((y-537)/48)*smooth((795-y)/46))
        # Gathered cotton, a recessed seam and a rib-knit band. The row
        # coordinate follows the forearm so the border wraps without a step.
        rib = .073*np.cos(36*angle)+.022*np.cos(72*angle)
        light = .94+.105*cs+rib-.25*np.exp(-((y-790)/2.3)**2)
        light += .12*np.exp(-((y-810)/1.3)**2)-.28*smooth((y-813)/3)
        fabric *= (1-.24*np.exp(-((y-788)/3)**2))[...,None]
        return blend(fabric,shade([56,47,70],light),smooth((y-788)/2))
    if kind=='pants':
        front = sample(410+x*.77,np.clip(y,823,915))
        back = sample(2310-x*.79,np.clip(y,873,915))
        return fabric*.84
    if kind=='leg':
        # The side illustration includes fingers and hanging straps, so only
        # sample the unobstructed centres of the trouser panels.
        mid = np.interp(y,[856,947,1050,1190],[67,69,75,82])
        r = np.interp(y,[856,1000,1100,1200,1260,1280],[30,32,46,45,37,24])
        front = sample(410+side*mid+r*sn,np.clip(y,890,1298))
        rear = sample(2310-side*mid-r*sn,np.clip(y,875,1298))
        pants = blend(front,rear,smooth((a-1.04)/1.06))
        pants = blend(fabric*.84,pants,smooth((y-915)/50))
        return blend(pants,shade([44,39,50],1+.12*np.cos(angle*48)),smooth((y-1274)/6))
    if kind=='pocket':
        edge = smooth((y-980)/4)*smooth((990-y)/4)
        return blend(fabric,[87,69,108],edge)
    if kind=='sole':
        rubber = shade([231,226,237], .9+.07*cs+.03*np.cos(y*1.1))
        insert = smooth((abs(sn)-.65)/.24)*smooth((17-abs(d-16-(y-1405)*1.3))/7)
        rubber = blend(rubber,[130,87,182],insert)
        return blend(rubber,[42,37,51],smooth((y-1413+2*np.cos(5*angle))/2))
    if kind=='shoe':
        # Single lateral swoosh on each flank with a continuous outsole.
        sole = shade([223,215,217],.94+.06*cs)
        shoe = blend(fabric,sole,smooth((y-1394+4*cs)/4))
        # Construct continuous leather panels with a swept purple inset.
        panel = shade([223,215,231],.94+.055*np.cos(3*angle))
        stripe = 1354+.19*d+5*np.cos(d/23)
        panel = blend(panel,[137,97,180],1-smooth((abs(y-stripe)-5)/2.5))
        panel = blend(panel,fabric,smooth((d-56-(y-1368)*.54)/5)+smooth((-d-35)/6))
        panel = blend(fabric,panel,smooth((y-1336)/4))
        shoe = blend(shoe,panel,smooth((abs(sn)-.31)/.23)*smooth((y-1333)/14)*smooth((1414-y)/12))
        toe = shade([49,45,56],1+.1*cs+folds)
        toe = blend(toe,[228,223,226],smooth((y-1363-3*cs)/2)*smooth((1384-y-6*sn**2)/2)*band(.6,.7))
        shoe = blend(shoe,toe,band(.40,.64)*smooth((y-1307)/18)*smooth((1414-y)/9))
        shoe = blend(shoe,[119,80,158],smooth((1339-y)/8)*(1-band(1.94,2.4)))
        shoe = blend(shoe,[121,86,156],smooth((1338-y)/11)*smooth((a-.73)/.5))
        return blend(shoe,[39,35,44],smooth((y-1409)/5))
    raise ValueError(kind)


def loft(name, kind, rows, parent, side=1, n=48, spacing=9, width=384, color=None):
    """Sections: height, centre, half-width, front depth, rear depth."""
    rows = np.array(rows,float)
    if kind in ('face','shoe','sole','hair','sleeve','jacket','leg','ear','pocket'):
        # Corner cutting keeps the jawline and the toe box smooth in profile.
        for _ in range(3 if kind in ("face","shoe","sole") else 1):
            cuts = np.stack((.75*rows[:-1]+.25*rows[1:],.25*rows[:-1]+.75*rows[1:]),axis=1)
            rows = np.vstack((rows[0],cuts.reshape(-1,5),rows[-1]))
    lo,hi = rows[0,0],rows[-1,0]
    if kind in ('sleeve','leg','jacket'):
        n = max(n,72)
        spacing = 1.6 if kind=='sleeve' else 5
        width = max(width,640)
    elif kind in ('shoe','ear'):
        n = 72
        spacing = 2.5

    def section(u,t):
        # Use the same neckline sampling for the mesh and its UV texture.
        if kind=='jacket':
            t = .47*t+.53*t*t
        y = lo+(hi-lo)*t
        cx,r,f,b = [np.interp(y,rows[:,0],col) for col in rows.T[1:]]
        a = (u-.5)*2*pi
        x = side*cx+r*np.sin(a)
        d = (f+b)/2+(f-b)/2*np.cos(a)
        if kind=='jacket':
            # Round the binding and soften the transition at the clavicle.
            edge = np.hypot(x,(y-470)*.92)-39
            d += 1.5*np.exp(-((edge-3)/3.4)**2)*np.maximum(np.cos(a),0)
            d -= 22*smooth((521-y)/42)*smooth((78-abs(x))/55)*np.maximum(np.cos(a),0)
        if kind in ('sleeve','leg','jacket'):
            # Compressed cloth gathers above the cuff, waistband and ankles.
            crease = {'sleeve':755,'jacket':806,'leg':1232}[kind]
            h = y-crease
            fold = np.sin(h*.19+2*np.sin(3*a)) + .35*np.sin(h*.36-4*a)
            dr = 3.1*fold*np.exp(-(h/39)**2)
            x += dr*np.sin(a)
            d += dr*np.cos(a)
        if kind=='sleeve':
            # Rotate cross sections to meet the wrist squarely. Add a few
            # radial pleats in the extra cloth above the smaller knit opening.
            cuff = smooth((y-700)/73)
            gather = np.exp(-((y-771)/24)**2)*smooth((789-y)/9)
            ripple = 2.2*gather*np.sin(7*a+.06*y)
            radius = r+dr*smooth((788-y)/14)+ripple
            tilt = side*cuff*.5236
            x = side*cx+radius*np.sin(a)*np.cos(tilt)
            d = (f+b)/2+((f-b)/2+dr*smooth((788-y)/14)+ripple)*np.cos(a)
            y = y-radius*np.sin(a)*np.sin(tilt)
        if kind=='hair':
            # Model the ridges and tips as well as their highlights.
            flow = a+.095*np.sin((y-222)/32+2*np.cos(a))+.045*np.sin(5*a+y/53)
            ridge = np.cos(16*flow+1.6*np.sin(4*flow))
            w = smooth((y-210)/80)*smooth((abs(a)-.45)/.65)
            ridge += .21*np.sin(32*flow+2*np.sin(4*flow))
            x += 4*ridge*w*np.sin(a)
            d += 4*ridge*w*np.cos(a)
            y += (7*ridge+3*np.cos(11*a))*w*smooth((y-392)/55)
        if kind=='face':
            d += np.maximum(np.cos(a),0)*(11*np.exp(-(x/10)**2-((y-389)/8)**2)
                   + 4*np.exp(-(x/18)**2-((y-406)/7)**2)
                   - 5*np.exp(-((abs(x)-39)/23)**2-((y-360)/13)**2))
        return x,y,d,a

    m = int((hi-lo)/spacing)+2
    u,t = np.meshgrid(np.arange(n)/n,np.linspace(0,1,m))
    x,y,d,_ = section(u,t)
    pivot = xyz(*parent['pivot'])
    verts = [xyz(*p)-pivot for p in zip(x.flat,y.flat,d.flat)]
    faces,uvs = [],[]
    for j in range(m-1):
        for i in range(n):
            l,h = j*n+i,j*n+(i+1)%n
            faces.append((l,l+n,h+n,h))
            uvs.extend([(i/n,1-j/(m-1)),(i/n,1-(j+1)/(m-1)),
                        ((i+1)/n,1-(j+1)/(m-1)),((i+1)/n,1-j/(m-1))])
    faces.extend([tuple(range(n)),tuple(reversed(range(n*(m-1),n*m)))])
    uvs.extend([(.5,.95)]*n+[(.5,.05)]*n)
    mesh = bpy.data.meshes.new(name)
    mesh.from_pydata(verts,[],faces)
    mesh.polygons.foreach_set('use_smooth',[True]*len(faces))
    mesh.update()
    obj = bpy.data.objects.new(name,mesh)
    scene.collection.objects.link(obj)
    obj.parent = parent
    if color:
        mesh.materials.append(solid(color))
    else:
        layer = mesh.uv_layers.new()
        layer.data.foreach_set('uv',np.asarray(uvs,np.float32).ravel())
        density = {'face':3.6,'hair':2.85,'jacket':3.2,'sleeve':1.9,'shoe':2.7}.get(kind,1.7)
        height = int((hi-lo)*density)+8
        u,t = np.meshgrid(np.linspace(0,1,width),np.linspace(0,1,height))
        tx,ty,td,ang = section(u,t)
        if kind=='sleeve':
            ty = lo+(hi-lo)*t
        rgb = paint(kind, tx,ty,td,ang,side)
        rgba = np.dstack((np.clip(rgb,0,255),np.full((height,width),255))).astype(np.uint8)
        img = v4.make_image_from_rgba(name,rgba)
        mesh.materials.append(v4.make_unlit_blend_mat(name,img))
    if kind=='face':
        # Store the alternative material on a recessed copy for glTF.
        # Both expressions share UVs. The web renderer only draws Face.
        panel = obj.copy()
        panel.data = mesh.copy()
        panel.name = 'Relaxed'
        scene.collection.objects.link(panel)
        panel.data.materials.clear()
        rested = paint(kind,tx,ty,td,ang,side,closed=True)
        rgba[:,:,:3] = np.clip(rested,0,255).astype(np.uint8)
        # Top half is the sustained expression. Short blinks keep the
        # original mouth and brows. Feather across the cheek and nose.
        neutral = rgba.copy()
        lids = smooth((ty-334)/10)*smooth((397-ty)/16)
        neutral[:,:,:3] = np.clip(rgb+(rested-rgb)*lids[...,None],0,255).astype(np.uint8)
        img = v4.make_image_from_rgba('Rest',np.vstack((rgba,neutral)))
        for loop in panel.data.uv_layers.active.data:
            loop.uv.y = .5 + .5*loop.uv.y
        panel.data.materials.append(v4.make_unlit_blend_mat('Rest',img))
        center = xyz(0,360,55)-pivot
        for v in panel.data.vertices:
            v.co = center + (v.co-center)*.88
        panel.shape_key_add(name='Basis')
        settle = panel.shape_key_add(name='Close')
        settle.value = 0
        for i,v in enumerate(mesh.vertices):
            settle.data[i].co = v.co
        obj.shape_key_add(name='Basis')
        blink = obj.shape_key_add(name='Blink')
        gaze = obj.shape_key_add(name='Gaze')
        gaze.slider_min = -1
        gaze.value = blink.value = 0
        for i,(px,py,pd) in enumerate(zip(x.flat,y.flat,d.flat)):
            if pd<63 or not 327<py<392:
                continue
            dx = abs(px)-39
            dy = py-360+.21*dx
            blink.data[i].co.z += unit*.50*dy*smooth((30-abs(dx))/10)*smooth((28-abs(dy))/16)
            gaze.data[i].co.x += unit*5*smooth((20-abs(dx+2))/11)*smooth((12-abs(dy))/6)
    return obj


palette = {}
def solid(hexcode):
    if hexcode not in palette:
        rgb = tuple((int(hexcode[j:j+2],16)/255)**2.2 for j in (0,2,4))
        palette[hexcode] = v4.make_simple_mat(hexcode,rgb,.78,.22)
    return palette[hexcode]


def strand(name,parent,points,radius,color):
    path = bpy.data.curves.new(name,'CURVE')
    path.dimensions = '3D'
    path.resolution_u = 8
    path.bevel_depth = radius*unit
    path.bevel_resolution = 2
    path.use_fill_caps = True
    spline = path.splines.new('BEZIER')
    spline.bezier_points.add(len(points)-1)
    for p,(x,y,d,w) in zip(spline.bezier_points,points):
        p.co = xyz(x,y,d)-xyz(*parent['pivot'])
        p.radius = w
        p.handle_left_type = p.handle_right_type = 'AUTO'
    path.materials.append(solid(color))
    obj = bpy.data.objects.new(name,path)
    obj.parent = parent
    scene.collection.objects.link(obj)


def headset(s,label):
    # Local Z points out of the earcup. The logo lives on just one end cap.
    pivot = joint('Headset'+label,(s*48,498,86),chest)
    axis = Vector((s*.91,-.39,-.09)).normalized()
    pivot.rotation_euler = axis.to_track_quat('Z','Y').to_euler()
    for name,r,z,h,color in [
        ('Cushion',36,-12,18,'372f45'),('Shell',36,1,12,'c3b5de'),
        ('Rim',33,8,5,'ece5ff'),('Disc',28,11,4,'514568')]:
        bpy.ops.mesh.primitive_cylinder_add(vertices=48,radius=r*unit,depth=h*unit)
        part = bpy.context.object
        part.name = name+label
        part.parent = pivot
        part.location.z = z*unit
        part.data.materials.append(solid(color))
        bevel = part.modifiers.new('Rolled edge','BEVEL')
        bevel.width = min(4,h*.42)*unit
        bevel.segments = 3
        bpy.ops.object.modifier_apply(modifier=bevel.name)
        for poly in part.data.polygons:
            poly.use_smooth = abs(poly.normal.z)<.999
    for pts in [[(-12,-8),(-15,0),(-14,12),(-5,7),(5,7),(14,12),(15,0),(12,-8)],
                [(-6,0),(-5,-4)],[(6,0),(5,-4)]]:
        line = bpy.data.curves.new('Cat','CURVE')
        line.dimensions = '3D'
        line.bevel_depth = 1.4*unit
        line.bevel_resolution = 2
        line.use_fill_caps = True
        path = line.splines.new('POLY')
        path.points.add(len(pts)-1)
        for point,(x,y) in zip(path.points,pts):
            point.co = (x*unit,y*unit,13.5*unit,1)
        line.materials.append(solid('cd9cff'))
        ob = bpy.data.objects.new('Cat'+label,line)
        scene.collection.objects.link(ob)
        ob.parent = pivot


def build_hood():
    """Sweep a padded cloth section from one drawcord around the back to the other."""
    n, m = 129, 48
    u, v = np.meshgrid(np.linspace(-1,1,n),np.arange(m)/m*2*pi)
    # Side sections sit above the shoulders. At the back the hood hangs in a V.
    a = np.abs(u)
    keys = [0,.18,.35,.50,.65,.81,.93,1]
    def curve(points):
        data = np.array([keys,points]).T
        for _ in range(3):
            p,q = data[:-1],data[1:]
            data = np.vstack([data[0],np.stack((.75*p+.25*q,.25*p+.75*q),axis=1).reshape(-1,2),data[-1]])
        return np.interp(a,*data.T)
    x = curve([0,63,96,106,99,79,62,54])*np.sign(u)
    d = curve([-114,-98,-60,-10,45,79,95,99])
    top = curve([464,462,460,459,467,483,510,546])
    bottom = curve([607,579,546,518,512,518,539,549])
    length = np.hypot(x,d)
    t = (1-np.cos(v))*.5
    y = top+(bottom-top)*t
    rim = 5*np.exp(-((t-.105)/.076)**2)
    folds = 3.7*np.sin(13*t+1.6*a)*np.sin(pi*t)
    thickness = curve([24,24,23,20,18,12,7,.5])
    radial = (thickness+rim+folds)*np.sin(v)
    x += x/length*radial
    d += d/length*radial
    pivot = xyz(*chest['pivot'])
    verts = [xyz(*p)-pivot for p in zip(x.flat,y.flat,d.flat)]
    faces = []
    for j in range(m):
        for i in range(n-1):
            p = j*n+i
            q = (j+1)%m*n+i
            faces.append((p,p+1,q+1,q))
    faces.extend([tuple(range(0,m*n,n)),tuple(reversed(range(n-1,m*n,n)))])
    mesh = bpy.data.meshes.new('Hood')
    mesh.from_pydata(verts,[],faces)
    mesh.update()
    import bmesh
    bm = bmesh.new()
    bm.from_mesh(mesh)
    bmesh.ops.recalc_face_normals(bm,faces=bm.faces[:])
    bm.to_mesh(mesh)
    bm.free()
    mesh.polygons.foreach_set('use_smooth',[True]*len(mesh.polygons))
    obj = bpy.data.objects.new('Hood',mesh)
    scene.collection.objects.link(obj)
    obj.parent = chest
    mat = solid('8758bc')
    obj.data.materials.append(mat)
    # A narrow stitched edge follows the actual outer lip through both corners.
    for j,radius,color in [(5,2.25,'a276d6'),(9,1.05,'684196')]:
        strand('Hood hem',chest,[(x[j,i],y[j,i],d[j,i],.5 if i in (0,n-1) else 1)
               for i in range(0,n,4)],radius,color)


chest = joint('Chest',(0,835,0))
head = joint('Head',(0,440,0),chest)
loft('Bob','hair',[
    (203,-8,1,-14,-16),(205,-8,18,6,-38),(210,-7,38,30,-53),(218,-3,63,58,-71),
    (234,0,87,82,-93),(255,0,101,98,-107),(285,0,113,109,-116),
    (313,0,121,113,-119),(332,0,124,102,-123),(351,0,127,64,-128),
    (384,0,132,38,-132),(411,0,130,23,-120),(430,0,119,11,-107),
    (442,0,103,-4,-84),(450,0,64,-28,-64)],head,n=168,spacing=2.6,width=1536)
loft('Face','face',[
    (268,0,18,89,44),(279,0,39,97,32),(298,0,57,108,20),(312,0,65,114,14),
    (335,0,72,112,5),(358,0,74,107,1),(382,0,73,107,0),
    (399,0,69,105,3),(414,0,60,101,8),(427,0,49,98,5),
    (440,0,28,93,35),(446,0,9,85,60),(447,0,3,76,72)],
    head,n=160,spacing=1.5,width=1280)
loft('NeckSkin','neck',[(393,0,32,58,-32),(464,0,29,56,-24),(521,0,48,74,-49)],chest)
loft('Hoodie','jacket',[
    (456,0,39,32,-73),(467,0,60,54,-70),(495,0,96,82,-83),
    (529,0,122,99,-88),(581,0,124,106,-89),(660,0,121,110,-85),
    (715,0,128,116,-89),(793,0,147,128,-94),(819,0,144,124,-90),
    (838,0,135,114,-81),(863,0,136,111,-78),(872,0,124,97,-70)],
    chest,n=112,width=1536)
loft('Waist','pants',[(789,0,123,96,-68),(855,0,128,91,-77),
    (894,0,128,73,-68),(911,0,105,52,-45),(922,0,66,24,-19),(926,0,16,9,-8)],chest)

build_hood()
for s,label in [(-1,'L'),(1,'R')]:
    headset(s,label)
    strand('Band'+label,chest,[(s*45,486,73,1),(s*50,462,41,1),
        (s*44,455,-18,1),(s*20,466,-52,1)],8,'cdbde2')
    strand('Zip',chest,[(s*50,536,94,.55),(s*36,580,104,.85),
        (s*35,672,107,1),(s*40,791,123,1),(s*45,864,106,.8)],1.6,'b5a7be')
    strand('Drawcord',chest,[(s*62,537,91,.75),(s*65,576,96,1),
        (s*68,619,95,1),(s*68,641,95,.36)],4,'925fb9')
    strand('Aglet',chest,[(s*68,635,95,.85),(s*68,646,95,.85)],2.6,'bf9cff')
    arm = joint('Arm'+label,(s*106,541,0),chest)
    hands.build(s,label,xyz,origin,solid)
    leg = joint('Leg'+label,(s*68,866,0))
    loft('Sleeve'+label,'sleeve',[
        (501,102,7,14,-15),(514,108,25,32,-33),(552,113,43,50,-57),
        (608,139,49,49,-58),(667,172,51,48,-54),(704,190,52,51,-48),
        (735,209,53,54,-52),(750,218,51,52,-50),(761,224,45,46,-46),
        (773,231,48,48,-47),(781,235,44,45,-43),(787,239,37,38,-37),
        (789,240,28,28,-28),(792,242,26,26,-26),(803,248,25,25,-25),
        (811,253,26,26,-26),(814,255,25,25,-25),(816,256,16,16,-16)],arm,s)
    loft('Cargo'+label,'leg',[
        (856,65,62,77,-71),(902,66,67,80,-80),(947,69,64,76,-72),
        (994,73,64,80,-69),(1050,75,59,73,-65),(1096,76,58,76,-64),
        (1127,79,53,67,-53),(1191,82,62,61,-69),(1227,82,48,50,-56),
        (1251,82,56,57,-61),(1276,82,33,43,-39),(1303,82,30,39,-38)],
        leg,s,width=512)
    loft('Ankle'+label,'ankle',[(1284,82,26,29,-27),(1346,82,25,31,-22)],leg,s,color='d8a48f')
    strand('Heel loop',leg,[(s*88,1348,-53,.75),(s*88,1308,-58,1),
        (s*88,1303,-42,1),(s*88,1334,-38,1)],5,'8763ab')
    trainer = [
        (1296,92,10,49,28),(1313,89,28,62,-41),(1329,90,36,72,-55),
        (1356,93,39,100,-60),(1376,96,45,139,-65),(1393,98,48,144,-69),
        (1410,99,50,133,-62),(1419,99,43,117,-54),(1422,99,27,102,-41)]
    loft('Trainer'+label,'shoe',trainer,leg,s,spacing=4)
    loft('Outsole'+label,'sole',[(1390,98,47,141,-66),(1395,98,50,147,-70),
        (1407,99,51,144,-68),(1415,99,49,131,-61),(1420,99,44,118,-53),
        (1423,99,30,106,-46)],leg,s,spacing=2)
    # Follow the instep rather than stretching the laces across the toe.
    def on_shoe(offset, row):
        ys,centres,radii,fronts,backs = zip(*trainer)
        cx,r,f,b = [np.interp(row,ys,c) for c in (centres,radii,fronts,backs)]
        front = (f+b)/2+(f-b)/2*np.sqrt(1-(offset/r)**2)
        return (s*cx+offset,row,front+1.9,1)
    # A padded tongue, rolled collar and metal eyelets frame each lace.
    loft('Tongue'+label,'tongue',[(1294,91,10,55,39),(1300,91,19,58,35),
        (1314,90,21,65,33),(1338,91,19,81,43)],leg,s,spacing=3,color='4c405d')
    strand('Collar',leg,[(s*113,1325,38,1),(s*121,1320,-5,1),
        (s*92,1315,-44,1),(s*60,1320,-5,1),(s*68,1325,38,1)],5,'9271ba')
    for edge in (-1,1):
        strand('Piping',leg,[on_shoe(edge*21,y) for y in range(1320,1367,5)],2,'8f79ad')
    for i in range(4):
        row = 1325+i*11
        for edge in (-1,1):
            px,py,pd,_ = on_shoe(edge*21,row)
            bpy.ops.mesh.primitive_torus_add(major_radius=3.4*unit,minor_radius=1.05*unit,
                major_segments=16,minor_segments=6)
            ring = bpy.context.object
            ring.name = 'Eyelet'
            ring.parent = leg
            ring.location = xyz(px,py,pd+1)-xyz(*leg['pivot'])
            ring.rotation_euler = Vector((edge*.66,-.65,.85)).to_track_quat('Z','Y').to_euler()
            ring.data.materials.append(solid('b8a7d5'))
        for slope in ((0,) if i == 0 else (-1,1)):
            points = []
            for t in (-1,-.65,0,.65,1):
                px,py,pd,w = on_shoe(t*21,row if not slope else row-5.5+5.5*slope*t)
                points.append((px,py,pd+1.0+1.6*(1-t*t)*(1+slope),w))
            strand('Lace',leg,points,1.95,'eeeaf9')
    for depth in range(-30,100,20):
        span = 24 if abs(depth-30)<50 else 17
        strand('Grip',leg,[(s*99+t*span,1423,depth-6*abs(t),1)
                          for t in (-1,0,1)],2.1,'393446')
    strand('Strap',leg,[(s*86,842,64,1),(s*115,879,62,1),(s*140,912,0,1),
        (s*115,880,-63,1),(s*86,842,-54,1)],7,'765095')
    strand('Webbing',leg,[(s*137,974,13,1),(s*149,1042,5,1),(s*150,1097,7,1)],3,'8662a9')
    loft('Pocket'+label,'pocket',[(942,123,10,41,-42),(954,126,16,56,-53),
        (986,128,16,54,-51),(990,127,12,49,-46),(1054,124,15,44,-47),
        (1063,123,9,33,-39)],leg,s,width=256)
    strand('Flap seam',leg,[(s*132,982,44,.3),(s*144,982,19,1),
        (s*144,982,-19,1),(s*132,982,-44,.3)],2,'846699')
    # The gaps between the locks stay open in silhouette.
    for k in range(3):
        strand('Lock',head,[(s*(80+6*k),266+13*k,27-k*20,.8),
            (s*(104+4*k),333,24-k*17,1.2),(s*(114+6*k),399,12-k*14,1.18),
            (s*(95+11*k),445-4*k,8-k*22,.03)],9-k*2,['32252a','3b2c30','48353a'][k])
    strand('Wisp',head,[(s*41,226,14,.3),(s*95,259,47,1),
        (s*123,336,29,1),(s*133,396,14,.85),(s*116,421,6,.05)],2,'3a2b31')
    loft('Ear'+label,'ear',[(346,81,4,46,28),(355,85,11,53,19),
        (377,85,12,55,15),(396,82,7,49,25),(402,81,3,43,31)],head,s,spacing=4,width=160)
    # Tapered flyaways break up the edge of the bob and frame the cheek.
    for k in range(4):
        strand('Silk',head,[(s*(71+k*4),256+8*k,53-k*8,.25),
            (s*(105+k*4),311,48-k*6,.8),(s*(115+k*5),358,36-k*7,1),
            (s*(122+3*k),404-k*2,18-k*10,.7),
            (s*(103+6*k),444-k*4,7-k*12,.02)],1.5+k*.4,['45323a','2d2229'][k%2])
    strand('Temple',head,[(s*58,307,67,.9),(s*73,352,61,1.15),
        (s*74,397,52,.86),(s*83,427,41,.04)],6,'36292c')

strand('Crown',head,[(-112,275,5,.2),(-58,216,12,.9),(-8,200,18,1),
                     (23,223,30,.1)],2.4,'392c32')

# The arch is attached to the head and appears only in the listening pose.
strand('MusicArch',head,[(-130,366,39,1),(-122,273,32,1),(-80,220,23,1),
    (0,194,17,1),(80,220,23,1),(122,273,32,1),(130,366,39,1)],8,'9c7ed1')

# Export before adding cameras, studio lighting and review instances.
bpy.ops.object.select_all(action='DESELECT')
for ob in scene.objects:
    if ob.type=='CURVE':
        ob.select_set(True)
bpy.context.view_layer.objects.active = bpy.context.selected_objects[0]
bpy.ops.object.convert(target='MESH')
bpy.ops.object.select_all(action='DESELECT')
# One joined prop. Only the web typing pose brings it into view.
def keycap(pos, size, color):
    bpy.ops.mesh.primitive_cube_add(size=1,location=pos)
    block = bpy.context.object
    block.dimensions = size
    bpy.ops.object.transform_apply(location=False,rotation=False,scale=True)
    block.data.materials.append(solid(color))
    edge = block.modifiers.new('Rounded edges','BEVEL')
    edge.width = .005
    edge.segments = 2
    bpy.ops.object.modifier_apply(modifier=edge.name)
    return block


board = keycap((0,0,0),(.91,.31,.035),'543d85')
caps = [board]
for row in range(4):
    for col in range(12):
        caps.append(keycap(((col-5.5)*.072,(row-1.5)*.07,.024),
                           (.063,.061,.022),'ae89ed' if col in (0,11) else 'e5dcff'))
for cap in caps:
    cap.select_set(True)
bpy.context.view_layer.objects.active = board
bpy.ops.object.join()
board.name = 'Keyboard'
board.parent = chest
board.location = xyz(0,813,315)-xyz(*chest['pivot'])
board.rotation_euler.x = .37
skeleton = rig.bind(xyz,origin,unit)
bpy.ops.export_scene.gltf(filepath=str(root/'static/xiaoman-full.glb'),export_animations=False,
                          export_morph_normal=False,export_image_format='JPEG',export_jpeg_quality=97)
rig.preview(skeleton)
rest = bpy.data.objects['Relaxed']
rest.hide_render = True
rest.hide_set(True)
arch = bpy.data.objects['MusicArch']
arch.hide_render = True
arch.hide_set(True)
board.hide_render = True
board.hide_set(True)
scene.render.engine = 'CYCLES'
scene.cycles.samples = 8
scene.cycles.max_bounces = 1
scene.cycles.use_denoising = True
scene.view_settings.view_transform = 'Standard'
scene.world = bpy.data.worlds.new('Studio')

scene.world.node_tree.nodes.get('Background').inputs[0].default_value = (.83,.84,.89,1)
bpy.ops.object.camera_add(location=(0,-8,1.25),rotation=(pi/2,0,0))
cam = scene.camera = bpy.context.object
cam.data.type = 'ORTHO'
cam.data.ortho_scale = 2.77
scene.render.resolution_x,scene.render.resolution_y = 520,860
scene.render.resolution_percentage = 100
for area in bpy.context.screen.areas:
    if area.type == 'VIEW_3D':
        space = area.spaces.active
        space.overlay.show_overlays = False
        space.region_3d.view_perspective = 'CAMERA'
        space.shading.type = 'MATERIAL'
bpy.ops.wm.save_as_mainfile(filepath=str(root/'assets/xiaoman-full.blend'),compress=True)
# Render linked copies for a single, directly comparable turnaround.
parts = [ob for ob in scene.objects if ob.type=='MESH' and not ob.hide_render]
bpy.context.view_layer.update()
from mathutils import Matrix
for i,angle in enumerate([-.5*pi,.5*pi,pi]):
    for ob in parts:
        copy = ob.copy()
        copy.parent = None
        scene.collection.objects.link(copy)
        copy.matrix_world = Matrix.Translation((1.46*(i+1),0,0)) @ Matrix.Rotation(angle,4,'Z') @ ob.matrix_world
scene.render.resolution_x = 1752
scene.render.resolution_y = 800
cam.location.x = 2.19
cam.data.ortho_scale = 5.84
scene.render.filepath = str(root/'assets/xiaoman-full-review.png')
bpy.ops.render.render(write_still=True)
