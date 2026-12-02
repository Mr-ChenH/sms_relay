"""Export standing 3D enclosure deliverables (STL, 3MF, STEP, GLB)."""

from pathlib import Path

from cadgen import export

from assembly import enclosure_assembly, enclosure_exploded
from base_shell import base_shell, south_ports_test_coupon
from lid_shell import lid_shell, lid_shell_print

ROOT = Path(__file__).resolve().parent.parent

if __name__ == "__main__":
    export(
        base_shell(),
        ROOT / "STL/smshub_v22_base_shell.stl",
        ROOT / "3MF/smshub_v22_base_shell.3mf",
        ROOT / "STEP/smshub_v22_base_shell.step",
    )
    export(
        lid_shell_print(),
        ROOT / "STL/smshub_v22_lid_shell_print_ready.stl",
        ROOT / "3MF/smshub_v22_lid_shell_print_ready.3mf",
    )
    export(
        lid_shell(),
        ROOT / "STEP/smshub_v22_lid_shell.step",
    )
    export(
        south_ports_test_coupon(),
        ROOT / "STL/smshub_v22_south_ports_test_coupon.stl",
    )
    export(
        enclosure_assembly(),
        ROOT / "STEP/smshub_v22_enclosure_assembly.step",
        ROOT / "GLB/smshub_v22_enclosure_assembly.glb",
        ROOT / "3MF/smshub_v22_enclosure_assembly.3mf",
    )
    export(
        enclosure_exploded(),
        ROOT / "GLB/smshub_v22_enclosure_exploded.glb",
    )
