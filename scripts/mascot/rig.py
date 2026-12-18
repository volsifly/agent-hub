"""Build the deform skeleton in the model sheet's pixel coordinate system."""
import bpy
import hands
from mathutils import Vector, Quaternion


def bind(xyz, origin, unit):
    scene = bpy.context.scene
    bpy.ops.object.select_all(action='DESELECT')
    rig = bpy.data.objects.new('XiaomanRig', bpy.data.armatures.new('Xiaoman'))
    scene.collection.objects.link(rig)
    bpy.context.view_layer.objects.active = rig
    rig.select_set(True)
    rig.show_in_front = True
    rig.data.display_type = 'STICK'
    bpy.ops.object.mode_set(mode='EDIT')

    def bone(name, start, end, parent=None):
        b = rig.data.edit_bones.new(name)
        b.head = xyz(*start) - xyz(*origin)
        b.tail = xyz(*end) - xyz(*origin)
        if parent:
            b.parent = rig.data.edit_bones[parent]
            b.use_connect = (b.head-b.parent.tail).length < 1e-5

    bone('Hips',(0,866,0),(0,835,0))
    bone('Spine',(0,835,0),(0,440,0),'Hips')
    bone('Neck',(0,440,0),(0,278,0),'Spine')
    for s,label in [(-1,'L'),(1,'R')]:
        shoulder, elbow, wrist = (106*s,541,0),(173*s,673,0),(255*s,815,0)
        hip, knee, ankle = (68*s,866,0),(76*s,1096,0),(82*s,1310,0)
        bone('UpperArm'+label,shoulder,elbow,'Spine')
        bone('Forearm'+label,elbow,wrist,'UpperArm'+label)
        bone('Wrist'+label,wrist,(284*s,865,0),'Forearm'+label)
        for chain in hands.chains(s,label):
            bone(*chain)
        bone('Thigh'+label,hip,knee,'Hips')
        bone('Shin'+label,knee,ankle,'Thigh'+label)
        bone('Foot'+label,ankle,(97*s,1390,115),'Shin'+label)
    bpy.ops.object.mode_set(mode='OBJECT')
    bpy.context.view_layer.update()
    objects = bpy.data.objects

    def attach(obj, name):
        # Hard accessories and props retain their local object hierarchy.
        world = obj.matrix_world.copy()
        obj.parent = rig
        obj.parent_type = 'BONE'
        obj.parent_bone = name
        obj.matrix_world = world

    def skin(obj, names, joints):
        world = obj.matrix_world.copy()
        obj.parent = rig
        obj.matrix_parent_inverse.identity()
        obj.matrix_basis.identity()
        obj.data.transform(world)
        groups = [obj.vertex_groups.new(name=n) for n in names]
        for v in obj.data.vertices:
            y = origin[1] - v.co.z/unit
            previous = 1.
            for i,(pivot,radius) in enumerate(joints):
                t = max(0.,min(1.,.5+(y-pivot)/(2*radius)))
                weight = t*t*(3-2*t)
                if previous > weight:
                    groups[i].add([v.index],previous-weight,'REPLACE')
                previous = weight
            if previous:
                groups[-1].add([v.index],previous,'REPLACE')
        obj.modifiers.new('Skin','ARMATURE').object = rig

    attach(objects['Head'],'Neck')
    for label in 'LR':
        arm, leg = objects['Arm'+label], objects['Leg'+label]
        palm = objects['Palm'+label]
        palm.parent = rig
        palm.modifiers.new('Skin','ARMATURE').object = rig
        skin(objects['Sleeve'+label],['UpperArm'+label,'Forearm'+label],[(673,58)])
        bpy.data.objects.remove(arm,do_unlink=True)
        skin(objects['Cargo'+label],['Thigh'+label,'Shin'+label],[(1096,69)])
        skin(objects['Ankle'+label],['Shin'+label,'Foot'+label],[(1310,21)])
        for part in list(leg.children):
            if part.name.startswith(('Pocket','Flap seam','Webbing','Strap')):
                attach(part,'Thigh'+label)
        attach(leg,'Foot'+label)
    attach(objects['Chest'],'Spine')
    bpy.context.view_layer.update()
    return rig


def preview(rig):
    """Editable Blender bend test. Web poses are evaluated live after export."""
    from math import sin, cos, pi, asin
    scene = bpy.context.scene
    scene.frame_start, scene.frame_end = 1, 97
    scene.render.fps = 24

    def rotate(name, angle, axis=(1,0,0)):
        pose = rig.pose.bones[name]
        local = pose.bone.matrix_local.to_quaternion().inverted() @ Vector(axis)
        pose.rotation_quaternion = Quaternion(local,angle)
        pose.keyframe_insert(data_path='rotation_quaternion')

    for frame in range(1,98,3):
        scene.frame_set(frame)
        t = (frame-1)*pi/48
        beat = sin(t)
        bend = .42*beat**2
        shin = asin(sin(bend)*230/214)
        hips = rig.pose.bones['Hips']
        hips.location.y = (230*(cos(bend)-1)+214*(cos(shin)-1))/500
        hips.keyframe_insert(data_path='location')
        rotate('Spine', .06*beat, (0,-1,0))
        rotate('Neck', .1*sin(2*t))
        for s,label in [(-1,'L'),(1,'R')]:
            reach = (1-cos(t))*.5
            rotate('UpperArm'+label, -.35*reach+.14*s*beat)
            rotate('Forearm'+label, -1.2*reach-.26*beat**2, (.866,s*.5,0))
            rotate('Wrist'+label, .24*reach)
            for i,digit in enumerate(hands.DIGITS):
                for k in range(3):
                    rotate(digit+str(k+1)+label, -s*reach*(.48,.72,.36)[k]*(.45 if i==4 else 1),
                           (0,-1,0) if i!=4 else (.5*s,0,-.866))
            rotate('Thigh'+label, -bend)
            rotate('Shin'+label, bend+shin)
            rotate('Foot'+label, -shin)
    rig.animation_data.action.name = 'Xiaoman - arm and knee flexion'
    scene.frame_set(1)
