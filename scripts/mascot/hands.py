"""Continuous hand cage. Coordinates are length, across the palm, dorsal height."""
from math import cos, sin, pi
import bpy
import bmesh
from mathutils import Vector

# Digit centres and joint loops share a single definition with the armature.
DIGITS = ('Little','Ring','Middle','Index','Thumb')
KNUCKLES = (40,46,48,45)
LENGTHS = (37,47,52,48)
JOINTS = (0,.44,.74,1)


def sheet(s,p):
    u,v,h = p
    # Apply the same proportions to cage and joints. Keep the wrist in
    # the knit opening and flare towards the knuckles over the first 26 px.
    flare = max(0.,min(1.,u/26))
    flare = flare*flare*(3-2*flare)
    v *= 1.08+.30*flare
    h *= 1.05+.21*flare
    # Add more length to the palm than to the fingers.
    u += .36*max(0.,min(u,46))+.20*max(0.,u-46)
    return (s*(255+.5*u+.866*h),815+.866*u-.5*h,v)


def center(i,t):
    if i == 4:
        return Vector((20+37*t,16+31*t-12*t*t+4*sin(pi*t),-4-31*t+11*t*t))
    return Vector((KNUCKLES[i]+LENGTHS[i]*t,
                   (i-1.5)*11.6+(-6,-2,2,7)[i]*t,
                   (-3,0,1,-1)[i]+2*t-9*t*t))


def chains(s,label):
    for i,digit in enumerate(DIGITS):
        points = [sheet(s,center(i,t)) for t in JOINTS]
        parent = 'Wrist'+label
        for k in range(3):
            name = digit+str(k+1)+label
            yield name,points[k],points[k+1],parent
            parent = name


def build(s,label,xyz,origin,solid):
    verts, faces, weights, nails = [], [], [], []
    wrist = 'Wrist'+label

    def point(p,groups=None):
        verts.append(xyz(*sheet(s,p))-xyz(*origin))
        weights.append(groups or {wrist:1})
        return len(verts)-1

    def bridge(a,b,nail=False):
        for k in range(len(a)):
            if nail and k in (0,1):
                nails.append(len(faces))
            faces.append((a[k-1],a[k],b[k],b[k-1]))

    # Nine columns span the back and palm. Adjacent digits share the
    # boundary of their sockets, with a recessed web between knuckles.
    grid = {}
    for j,(u,w,thick) in enumerate([(-13,14,12),(0,15,12),(10,17,12),
                                    (20,20,12),(31,22,11),(37,23,9),(46,23.2,6)]):
        for k in range(9):
            v = (k-4)/4
            arc = 2-4*v*v
            end = (38,40,41,46,44,48,43,45,42)[k]
            length = u if j<5 else end-(7 if j==5 else 0)
            # Raised thenar pad and little-finger edge leave a palm hollow.
            pad = (1-abs(j-3)/3)*max(0,v)*6
            radius = thick*(1-.22*v*v)
            for h in (-1,1):
                height = arc+h*radius
                if h<0:
                    height += 2*(1-v*v)-pad
                grid[j,k,h] = point((length,w*v,height))
            if (k in (0,8) and not (k==8 and j==3)) or (j==6 and k%2==0):
                grid[j,k,0] = point((length,w*v,arc))
        if not j:
            continue
        for h in (-1,1):
            for k in range(8):
                faces.append(tuple(grid[r,c,h] for r,c in [(j-1,k),(j,k),(j,k+1),(j-1,k+1)]))
        for k in (0,8):
            if k==8 and j in (3,4):
                continue
            for h in (-1,0):
                faces.append((grid[j-1,k,h],grid[j,k,h],grid[j,k,h+1],grid[j-1,k,h+1]))
    faces.append(tuple([grid[0,k,1] for k in range(9)]+[grid[0,8,0]]+
                       [grid[0,k,-1] for k in reversed(range(9))]+[grid[0,0,0]]))

    ring = [(0,1),(1,1),(1,0),(1,-1),(0,-1),(-1,-1),(-1,0),(-1,1)]
    for i,digit in enumerate(DIGITS):
        thumb = i==4
        previous = [grid[3+k,8,h] if thumb else grid[6,2*i+1+k,h] for k,h in ring]
        socket = previous
        for t,size in [(.095,1.06),(.21,1),(.36,.90),(.44,.96),(.52,.88),(.66,.78),
                       (.74,.81),(.80,.76),(.92,.70),(.965,.61),(1,.29)]:
            p = center(i,t)
            tangent = (center(i,t+.01)-center(i,t-.01)).normalized()
            across = Vector((1,-1,0) if thumb else (0,1,0))
            dorsal = tangent.cross(across).normalized()
            across = dorsal.cross(tangent).normalized()
            if thumb:
                dorsal.negate()
            radius = (4.8,5.45,5.65,5.4,6.7)[i]*size
            segment = min(2,sum(t>=j for j in JOINTS[1:]))
            name = digit+str(segment+1)+label
            prior = wrist if not segment else digit+str(segment)+label
            portion = min(1,.5+(t-JOINTS[segment])*6)
            if segment==0:
                portion = min(1,t*4)
            group = {name:portion,prior:1-portion}
            current = []
            for k in range(8):
                a = k*pi/4
                h = cos(a)
                surface = p+radius*(across*sin(a)+dorsal*h*(.88 if h>0 else 1.06))
                if thumb and t<.36:
                    # Ease the broad thenar pad into the shaft. Starting a
                    # circular ring inside the palm folds the web back on itself.
                    root = verts[socket[k]]
                    end = center(i,.36)+6.5*(across*sin(a)+dorsal*h)
                    target = xyz(*sheet(s,end))-xyz(*origin)
                    verts.append(root.lerp(target,t/.36))
                    weights.append(group)
                    current.append(len(verts)-1)
                else:
                    current.append(point(surface,group))
            bridge(previous,current,.80<t<=.965)
            previous = current
        faces.append(tuple(previous))

    mesh = bpy.data.meshes.new('Palm'+label)
    mesh.from_pydata(verts,[],faces)
    mesh.materials.append(solid('edb49b'))
    mesh.materials.append(solid('f7c6b6'))
    for index in nails:
        mesh.polygons[index].material_index = 1
    bm = bmesh.new()
    bm.from_mesh(mesh)
    assert all(e.is_manifold for e in bm.edges)
    bmesh.ops.recalc_face_normals(bm,faces=bm.faces[:])
    bm.to_mesh(mesh)
    bm.free()
    mesh.polygons.foreach_set('use_smooth',[True]*len(mesh.polygons))
    obj = bpy.data.objects.new(mesh.name,mesh)
    bpy.context.scene.collection.objects.link(obj)
    groups = {}
    for index,mix in enumerate(weights):
        for name,w in mix.items():
            if w>0:
                if name not in groups:
                    groups[name] = obj.vertex_groups.new(name=name)
                groups[name].add([index],w,'REPLACE')
    bpy.context.view_layer.objects.active = obj
    sub = obj.modifiers.new('Finger loops','SUBSURF')
    sub.levels = 2
    bpy.ops.object.modifier_apply(modifier=sub.name)
    # Relax only the web and thenar pad, leaving nail beds and joint loops intact.
    patch = obj.vertex_groups.new(name='Web smoothing')
    middle = xyz(*sheet(s,(30,21,-5)))-xyz(*origin)
    unit = xyz(1,0,0).length
    for v in obj.data.vertices:
        influence = min(1.,(29-(v.co-middle).length/unit)/16)
        if influence>0:
            patch.add([v.index],influence,'REPLACE')
    soften = obj.modifiers.new('Thumb web','SMOOTH')
    soften.vertex_group = patch.name
    soften.factor = .68
    soften.iterations = 15
    bpy.ops.object.modifier_apply(modifier=soften.name)
    obj.vertex_groups.remove(obj.vertex_groups['Web smoothing'])
