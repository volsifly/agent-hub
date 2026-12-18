"""Run with Blender -b assets/xiaoman-full.blend -P scripts/mascot/review_details.py."""
from pathlib import Path

import bpy
from mathutils import Vector

scene = bpy.context.scene
scene.cycles.samples = 4
scene.render.resolution_x = 530
scene.render.resolution_y = 490


def shot(name, target, width, offset):
    camera = scene.camera
    camera.location = Vector(target) + Vector(offset)
    camera.rotation_euler = (-Vector(offset)).to_track_quat('-Z', 'Y').to_euler()
    camera.data.ortho_scale = width
    scene.render.filepath = str(Path(bpy.data.filepath).with_name(f'xiaoman-{name}.png'))
    bpy.ops.render.render(write_still=True)


rest = bpy.data.objects['Relaxed']
rest.hide_render = True
shot('hood', (0, -.07, 1.93), 1, (5, -6, 1))
scene.render.resolution_x, scene.render.resolution_y = 520, 610
shot('hand', (.53, 0, 1.18), .445, (7, -3, 0))
scene.render.resolution_x, scene.render.resolution_y = 530, 490
bpy.data.objects['Face'].hide_render = True
rest.hide_render = False
rest.data.shape_keys.key_blocks['Close'].value = 1
shot('closed', (0, -.09, 2.10), .72, (1, -7, 0))
