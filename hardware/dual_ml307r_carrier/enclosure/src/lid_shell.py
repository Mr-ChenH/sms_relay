"""Printable Top Lid (lid_shell & lid_shell_print) for SMS Hub Dual-ML307R v2.2 Carrier Board."""

import build123d as bd
from cadgen import model

import specs as s


def build_lid_shell():
    lid_h = s.Z_TOP - s.Z_SPLIT  # 12.6 mm

    # 1. Main upper shell (Z = Z_SPLIT .. Z_TOP)
    outer_sk = bd.Pos(s.CENTER_X, s.CENTER_Y) * bd.RectangleRounded(s.OUTER_W, s.OUTER_D, s.OUTER_R)
    body = bd.Pos(0, 0, s.Z_SPLIT) * bd.extrude(outer_sk, lid_h)

    cav_sk = bd.Pos(s.CENTER_X, s.CENTER_Y) * bd.RectangleRounded(s.CAVITY_W, s.CAVITY_D, s.CAVITY_R)
    cavity = bd.Pos(0, 0, s.Z_SPLIT - 1.0) * bd.extrude(cav_sk, (s.Z_CEIL - s.Z_SPLIT) + 1.0)
    body = body - cavity

    # 2. Inner alignment tongue extending down to Z = Z_SPLIT - LIP_H (16.8 mm)
    tongue_z0 = s.Z_SPLIT - s.LIP_H
    t_outer_sk = bd.Pos(s.CENTER_X, s.CENTER_Y) * bd.RectangleRounded(
        s.CAVITY_W + 2 * s.LIP_TONGUE_T,
        s.CAVITY_D + 2 * s.LIP_TONGUE_T,
        s.CAVITY_R + s.LIP_TONGUE_T,
    )
    tongue = bd.Pos(0, 0, tongue_z0) * bd.extrude(t_outer_sk, s.LIP_H) - (
        bd.Pos(0, 0, tongue_z0 - 0.5) * bd.extrude(cav_sk, s.LIP_H + 1.0)
    )

    tongue_keepouts = [
        bd.Pos(s.J1_X, s.CAVITY_Y0, tongue_z0 - 0.5) * bd.Box(
            s.J1_CUT_W + 3.0, 6.0, s.LIP_H + 1.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        ),
        bd.Pos(s.USBC_X, s.CAVITY_Y0, tongue_z0 - 0.5) * bd.Box(
            s.USBC_CUT_W + 4.0, 6.0, s.LIP_H + 1.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        ),
        bd.Pos(s.ANT1_X, s.CAVITY_Y1, tongue_z0 - 0.5) * bd.Box(
            s.ANT_DIA + 5.0, 6.0, s.LIP_H + 1.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        ),
        bd.Pos(s.ANT2_X, s.CAVITY_Y1, tongue_z0 - 0.5) * bd.Box(
            s.ANT_DIA + 5.0, 6.0, s.LIP_H + 1.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        ),
    ]
    tongue = tongue - tongue_keepouts
    body = body + tongue

    snap_z = s.Z_SPLIT - 1.0
    for x_tongue_outer in (s.CAVITY_X0 - s.LIP_TONGUE_T, s.CAVITY_X1 + s.LIP_TONGUE_T):
        bead = bd.Pos(x_tongue_outer, s.CENTER_Y, snap_z) * (bd.Rotation(0, 45, 0) * bd.Box(0.60, 14.0, 0.60))
        body = body + bead
    body = body - (bd.Pos(0, 0, tongue_z0 - 0.5) * bd.extrude(cav_sk, (s.Z_CEIL - tongue_z0) + 0.5))

    # 3. Full-wall 14.0 x 8.6 mm South USB-C through-opening (accommodates cable overmolds right up to full stop!)
    usbc_thru = bd.Pos(s.USBC_X, s.OUTER_Y0 - 1.0, tongue_z0 - 1.0) * bd.Box(
        s.USBC_CUT_W,
        s.WALL_T + 4.0,
        s.USBC_CUT_Z1 - (tongue_z0 - 1.0),
        align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.MIN),
    )
    body = body - usbc_thru

    # 4. North wall 2 x Ø6.5 mm SMA / 4G coax U-ports
    ant_cuts = []
    for ax in (s.ANT1_X, s.ANT2_X):
        cyl_arch = bd.Pos(ax, s.CAVITY_Y1 - 1.0, s.ANT_CENTER_Z) * (
            bd.Rotation(-90, 0, 0)
            * bd.Cylinder(s.ANT_DIA / 2, s.WALL_T + 3.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN))
        )
        u_leg = bd.Pos(ax, s.CAVITY_Y1 - 1.0, tongue_z0 - 1.0) * bd.Box(
            s.ANT_DIA,
            s.WALL_T + 3.0,
            s.ANT_CENTER_Z - (tongue_z0 - 1.0),
            align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.MIN),
        )
        ant_cuts.extend([cyl_arch, u_leg])
    body = body - ant_cuts

    # 5. Top roof J1 screwdriver holes (Ø4.0 mm) + OPEN-TOP 0.55 mm deep '+' / '-' polarity engravings!
    #    Aligned with Align.MIN starting at Z_TOP - 0.55 and extending 1.0 mm ABOVE Z_TOP so they cut cleanly out the top face!
    screw_access = [
        bd.Pos(px, s.J1_Y, s.Z_CEIL - 0.5) * bd.Cylinder(
            2.0, s.ROOF_T + 1.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        for px in (s.J1_PAD1_X, s.J1_PAD2_X)
    ]
    engrave_z0 = s.Z_TOP - 0.55
    top_plus_h = bd.Pos(s.J1_PAD1_X, s.J1_Y + 4.2, engrave_z0) * bd.Box(
        3.0, 0.9, 1.5, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    top_plus_v = bd.Pos(s.J1_PAD1_X, s.J1_Y + 4.2, engrave_z0) * bd.Box(
        0.9, 3.0, 1.5, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    top_minus = bd.Pos(s.J1_PAD2_X, s.J1_Y + 4.2, engrave_z0) * bd.Box(
        3.0, 0.9, 1.5, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    body = body - screw_access - [top_plus_h, top_plus_v, top_minus]

    # 6. Top roof ventilation slots over Slot 1 ML307R, Slot 2 ML307R, and D2 Schottky diode
    vent_cuts = []
    for base_x in (s.ANT1_X, s.ANT2_X):
        for dx in (-8.0, -4.0, 0.0, 4.0, 8.0):
            slot_2d = bd.Pos(base_x + dx, 46.0) * (bd.Rotation(0, 0, 90) * bd.SlotOverall(13.0, 2.2))
            vent_cuts.append(bd.Pos(0, 0, s.Z_CEIL - 0.5) * bd.extrude(slot_2d, s.ROOF_T + 1.0))

    for dx in (-4.0, 0.0, 4.0):
        d2_slot = bd.Pos(27.0 + dx, 6.5) * (bd.Rotation(0, 0, 90) * bd.SlotOverall(7.5, 2.0))
        vent_cuts.append(bd.Pos(0, 0, s.Z_CEIL - 0.5) * bd.extrude(d2_slot, s.ROOF_T + 1.0))

    body = body - vent_cuts

    assert body.is_valid, "lid_shell B-rep must be valid"
    body.label = "lid_shell"
    body.color = "#475569"
    return body


@model
def lid_shell():
    return build_lid_shell()


@model
def lid_shell_print():
    """Upside-down orientation (flat roof on Z=0) ready for direct zero-support FDM slicing."""
    lid = build_lid_shell()
    flipped = bd.Pos(0, s.PCB_D, s.Z_TOP) * (bd.Rotation(180, 0, 0) * lid)
    flipped.label = "lid_shell_print"
    flipped.color = "#475569"
    return flipped


if __name__ == "__main__":
    lid_shell()
    lid_shell_print()
