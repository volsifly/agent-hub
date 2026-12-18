"""Run with Blender -b assets/xiaoman-full.blend -P scripts/mascot/review360.py."""
from math import pi
from pathlib import Path

import bpy
from mathutils import Matrix

scene = bpy.context.scene
parts = [obj for obj in scene.objects if obj.type == 'MESH' and not obj.hide_render]
bpy.context.view_layer.update()
# Leave the original pose at 0 degrees and rotate linked instances at 30° steps.
for i in range(1, 12):
    offset = Matrix.Translation((1.39 * (i % 6), 0, -2.64 * (i // 6)))
    transform = offset @ Matrix.Rotation(i * pi / 6, 4, 'Z')
    for obj in parts:
        instance = obj.copy()
        instance.parent = None
        scene.collection.objects.link(instance)
        instance.matrix_world = transform @ obj.matrix_world

scene.camera.location = (1.39 * 2.5, -9, -.075)
scene.camera.data.ortho_scale = 8.34
scene.render.resolution_x = 2004
scene.render.resolution_y = 1272
scene.cycles.samples = 3
scene.render.filepath = str(Path(bpy.data.filepath).with_name('xiaoman-360.png'))
bpy.ops.render.render(write_still=True)
