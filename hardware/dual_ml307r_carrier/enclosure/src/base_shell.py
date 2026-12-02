"""Printable Bottom Shell (base_shell) & Quick Port Test Coupon for SMS Hub v2.2."""

import build123d as bd
from cadgen import model

import specs as s


def build_base_shell():
    # 1. Outer solid block (Z = 0 .. Z_SPLIT)
    outer_sk = bd.Pos(s.CENTER_X, s.CENTER_Y) * bd.RectangleRounded(s.OUTER_W, s.OUTER_D, s.OUTER_R)
    body = bd.extrude(outer_sk, s.Z_SPLIT)

    cav_sk = bd.Pos(s.CENTER_X, s.CENTER_Y) * bd.RectangleRounded(s.CAVITY_W, s.CAVITY_D, s.CAVITY_R)
    cavity = bd.Pos(0, 0, s.FLOOR_T) * bd.extrude(cav_sk, s.Z_SPLIT)
    body = body - cavity

    # 2. Stepped rabbet recess at top rim (Z = 16.6 .. 18.8 mm), SKIPPING the USB-C South span
    #    so the wall below USB-C stays full 2.80 mm thick (eliminating any <0.4mm thin wall!)
    z_step = s.Z_SPLIT - s.LIP_H - s.LIP_AXIAL_GAP
    rab_inset = s.LIP_TONGUE_T + s.LIP_RADIAL_GAP
    rab_sk = bd.Pos(s.CENTER_X, s.CENTER_Y) * bd.RectangleRounded(
        s.CAVITY_W + 2 * rab_inset,
        s.CAVITY_D + 2 * rab_inset,
        s.CAVITY_R + rab_inset,
    )
    rabbet = bd.Pos(0, 0, z_step) * bd.extrude(rab_sk, s.Z_SPLIT - z_step + 1.0)
    usbc_rabbet_keep = bd.Pos(s.USBC_X, s.CAVITY_Y0, z_step - 0.5) * bd.Box(
        s.USBC_CUT_W + 3.2,
        6.0,
        s.Z_SPLIT - z_step + 2.0,
        align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN),
    )
    body = body - (rabbet - usbc_rabbet_keep)

    # 3. Four M3 corner standoffs + center-north anti-flex PCB support post (Z = FLOOR_T .. Z_PCB_BOT)
    interior_envelope = bd.Pos(0, 0, s.FLOOR_T) * bd.extrude(cav_sk, s.STANDOFF_H)
    posts = []
    for hx, hy in s.M3_HOLES:
        cyl = bd.Pos(hx, hy, s.FLOOR_T) * bd.Cylinder(
            s.STANDOFF_OD / 2, s.STANDOFF_H, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        base_cone = bd.Pos(hx, hy, s.FLOOR_T) * bd.Cone(
            s.STANDOFF_OD / 2 + 1.1,
            s.STANDOFF_OD / 2,
            1.4,
            align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN),
        )
        posts.append((cyl + base_cone) & interior_envelope)

    mid_post = bd.Pos(s.CENTER_X, 52.0, s.FLOOR_T) * bd.Cylinder(
        3.0, s.STANDOFF_H, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    posts.append(mid_post)
    for p in posts:
        body = body + p

    pilot_cuts = [
        bd.Pos(hx, hy, 1.0) * bd.Cylinder(
            s.M3_PILOT_D / 2,
            s.Z_PCB_BOT - 1.0 + 0.2,
            align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN),
        )
        for hx, hy in s.M3_HOLES
    ]
    body = body - pilot_cuts

    # 4. South wall J1 (+5V / GND) wire-entry U-notch + open exterior '+' / '-' polarity marks
    j1_cut = bd.Pos(s.J1_X, s.OUTER_Y0 - 1.0, s.J1_CUT_Z0) * bd.Box(
        s.J1_CUT_W,
        s.WALL_T + 3.0,
        s.Z_SPLIT - s.J1_CUT_Z0 + 1.0,
        align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.MIN),
    )
    body = body - j1_cut

    plus_h = bd.Pos(s.J1_PAD1_X, s.OUTER_Y0 - 0.5, 5.4) * bd.Box(
        3.0, 1.0, 0.9, align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.CENTER)
    )
    plus_v = bd.Pos(s.J1_PAD1_X, s.OUTER_Y0 - 0.5, 5.4) * bd.Box(
        0.9, 1.0, 3.0, align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.CENTER)
    )
    minus_h = bd.Pos(s.J1_PAD2_X, s.OUTER_Y0 - 0.5, 5.4) * bd.Box(
        3.0, 1.0, 0.9, align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.CENTER)
    )
    body = body - [plus_h, plus_v, minus_h]

    # 5. Full-wall-thickness lower sill notch (Z = 18.4 .. 18.8 mm) for the 14.0 x 8.6 mm USB-C through-opening
    usbc_sill = bd.Pos(s.USBC_X, s.OUTER_Y0 - 1.0, s.USBC_CUT_Z0) * bd.Box(
        s.USBC_CUT_W,
        s.WALL_T + 3.0,
        s.Z_SPLIT - s.USBC_CUT_Z0 + 1.0,
        align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.MIN),
    )
    body = body - usbc_sill

    # 6. East & West snap detent V-grooves inside outer skirt + fingernail pry bevels outside
    snap_z = s.Z_SPLIT - 1.0
    for x_skirt_inner, sign in [
        (s.CAVITY_X0 - rab_inset, -1),
        (s.CAVITY_X1 + rab_inset, +1),
    ]:
        v_rod = bd.Rotation(0, 45, 0) * bd.Box(0.85, 16.0, 0.85)
        groove = bd.Pos(x_skirt_inner, s.CENTER_Y, snap_z) * v_rod
        body = body - groove

        x_ext = s.OUTER_X0 if sign < 0 else s.OUTER_X1
        pry = bd.Pos(x_ext, s.CENTER_Y, s.Z_SPLIT) * (bd.Rotation(0, 45, 0) * bd.Box(1.3, 12.0, 1.3))
        body = body - pry

    assert body.is_valid, "base_shell B-rep must be valid"
    body.label = "base_shell"
    body.color = "#334155"
    return body


@model
def base_shell():
    return build_base_shell()


@model
def south_ports_test_coupon():
    """Fast 12-minute front-strip test print (Y <= 22mm) to pre-verify J1, CM3 screw, and USB-C cable fit."""
    base = build_base_shell()
    keep_box = bd.Pos(s.CENTER_X, s.OUTER_Y0 - 1.0, -0.5) * bd.Box(
        s.OUTER_W + 2.0,
        26.0,
        s.Z_TOP + 2.0,
        align=(bd.Align.CENTER, bd.Align.MIN, bd.Align.MIN),
    )
    coupon = base & keep_box
    coupon.label = "south_ports_test_coupon"
    coupon.color = "#334155"
    return coupon


if __name__ == "__main__":
    base_shell()
    south_ports_test_coupon()
