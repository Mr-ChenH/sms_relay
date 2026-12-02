"""Reference B-rep assembly of the populated v2.2 board, 4x M3 fasteners, and 2x SMA bulkheads."""

import build123d as bd
from cadgen import model

import specs as s


def _make_screw(head_d, head_h, shank_len=5.8):
    head = bd.Cylinder(head_d / 2, head_h, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN))
    # Only model the shank portion inside the PCB hole (above Z_PCB_BOT) so self-tapping threads in base don't report false overlap
    shank = bd.Pos(0, 0, -s.PCB_T) * bd.Cylinder(
        1.45, s.PCB_T, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    return head + shank


def _make_sma_bulkhead():
    """Standard SMA female bulkhead connector mounted across North wall (local Y=0 at CAVITY_Y1)."""
    # 1. Inner rear 8mm A/F hex flange (circumradius 4.62 mm, 1.8 mm thick inside cavity: Y = -1.82 .. -0.02)
    hex_sk = bd.RegularPolygon(radius=4.62, side_count=6)
    inner_flange = bd.Pos(0, -1.82, 0) * (bd.Rotation(-90, 0, 0) * bd.extrude(hex_sk, 1.80))
    # 2. Rear crimp/solder coax ferrule inside cavity (Y = -5.32 .. -1.82)
    coax_tail = bd.Pos(0, -5.32, 0) * (
        bd.Rotation(-90, 0, 0) * bd.Cylinder(1.9, 3.50, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN))
    )
    # 3. 1/4"-36 threaded barrel passing through Ø6.5mm U-port (Ø6.30 mm, Y = -0.02 .. WALL_T + 7.5)
    barrel = bd.Pos(0, -0.02, 0) * (
        bd.Rotation(-90, 0, 0) * bd.Cylinder(3.15, s.WALL_T + 7.52, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN))
    )
    # 4. Outer lock-washer + 8mm A/F hex nut clamping outside North wall (Y = WALL_T + 0.02 .. WALL_T + 2.72)
    washer = bd.Pos(0, s.WALL_T + 0.02, 0) * (
        bd.Rotation(-90, 0, 0) * bd.Cylinder(4.3, 0.50, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN))
    )
    outer_nut = bd.Pos(0, s.WALL_T + 0.52, 0) * (bd.Rotation(-90, 0, 0) * bd.extrude(hex_sk, 2.20))
    return inner_flange + coax_tail + barrel + washer + outer_nut


def build_carrier_board():
    children = []

    # 1. FR-4 PCB (92 x 62 x 1.6 mm, R3 corners, 4 x M3 holes) at Z_PCB_BOT..Z_PCB_TOP
    pcb_sk = bd.Pos(s.CENTER_X, s.CENTER_Y) * bd.RectangleRounded(s.PCB_W, s.PCB_D, s.PCB_CORNER_R)
    pcb = bd.extrude(pcb_sk, s.PCB_T)
    hole_cuts = [
        bd.Pos(hx, hy, -0.1) * bd.Cylinder(
            s.M3_CLEAR_D / 2, s.PCB_T + 0.2, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        for hx, hy in s.M3_HOLES
    ]
    pcb = bd.Pos(0, 0, s.Z_PCB_BOT) * (pcb - hole_cuts)
    pcb.label = "pcb_fr4"
    pcb.color = "#166534"
    children.append(pcb)

    # Representative trimmed THT solder leads below PCB
    leads_j1 = bd.Pos(s.J1_X, s.J1_Y, s.Z_PCB_BOT - 2.3) * bd.Box(
        7.5, 2.5, 2.3, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    leads_j1.label = "tht_solder_pins"
    leads_j1.color = "#94A3B8"
    children.append(leads_j1)

    # 2. Four M3 mounting screws: SW uses small-head CM3x6 (dk=4.5mm); SE/NW/NE use standard M3x6 pan-head (dk=5.5mm)
    screw_specs = [
        ("m3_screw_sw_cm3", s.M3_HOLES[0], s.CM3_SMALL_HEAD_D, s.CM3_SMALL_HEAD_H),
        ("m3_screw_se",     s.M3_HOLES[1], s.M3_PAN_HEAD_D,    s.M3_PAN_HEAD_H),
        ("m3_screw_nw",     s.M3_HOLES[2], s.M3_PAN_HEAD_D,    s.M3_PAN_HEAD_H),
        ("m3_screw_ne",     s.M3_HOLES[3], s.M3_PAN_HEAD_D,    s.M3_PAN_HEAD_H),
    ]
    for lbl, (sx, sy), hd, hh in screw_specs:
        sc = bd.Pos(sx, sy, s.Z_PCB_TOP) * _make_screw(hd, hh)
        sc.label = lbl
        sc.color = "#CBD5E1"
        children.append(sc)

    # 3. J1 KF301-5.0-2P screw terminal (10.0 x 7.6 x 10.0 mm, mouth facing South)
    j1 = bd.Pos(s.J1_X, s.J1_Y, s.Z_PCB_TOP) * bd.Box(
        10.0, 7.6, 10.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    j1.label = "j1_kf301_5v"
    j1.color = "#2563EB"
    children.append(j1)

    # 4. D2 1N5822 DO-27 Schottky diode
    d2 = bd.Pos(27.0, 5.5, s.Z_PCB_TOP + 3.2) * (bd.Rotation(0, 90, 0) * bd.Cylinder(2.6, 9.2))
    d2.label = "d2_1n5822"
    d2.color = "#1E293B"
    children.append(d2)

    # 5. C1 & C2 470uF 25V (8 x 12 mm radial electrolytic capacitors)
    for idx, (cx, cy) in enumerate([(11.75, 30.50), (80.25, 30.50)], start=1):
        cap = bd.Pos(cx, cy, s.Z_PCB_TOP) * bd.Cylinder(
            4.0, 12.0, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        cap.label = f"cap_470uf_{idx}"
        cap.color = "#0F172A"
        children.append(cap)

    # 6. CN1 & CN2 1x8P female headers + ESP32-C3 SuperMini + USB-C receptacle
    for idx, hx in enumerate([38.38, 53.62], start=1):
        hdr = bd.Pos(hx, 13.09, s.Z_PCB_TOP) * bd.Box(
            2.54, 20.6, 8.5, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        hdr.label = f"cn{idx}_header_1x8p"
        hdr.color = "#1E293B"
        children.append(hdr)

    z_esp_pcb = s.Z_PCB_TOP + 8.5 + 2.5
    esp_pcb = bd.Pos(s.USBC_X, 12.8, z_esp_pcb) * bd.Box(
        18.0, 22.5, 1.6, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    esp_pcb.label = "esp32_c3_supermini"
    esp_pcb.color = "#991B1B"
    children.append(esp_pcb)

    usbc = bd.Pos(s.USBC_X, 3.8, z_esp_pcb + 1.6) * bd.Box(
        8.94, 7.35, 3.2, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
    )
    usbc.label = "esp32_usbc_port"
    usbc.color = "#CBD5E1"
    children.append(usbc)

    # 7. Slot 1 & Slot 2 headers + ML307R-DC core boards + 2 x SMA bulkhead antenna connectors
    for slot_idx, (hdr_x, mod_x) in enumerate([(31.27, s.ANT1_X), (82.07, s.ANT2_X)], start=1):
        m_hdr = bd.Pos(hdr_x, 45.98, s.Z_PCB_TOP) * bd.Box(
            2.54, 15.5, 8.5, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        m_hdr.label = f"slot{slot_idx}_header_1x6p"
        m_hdr.color = "#1E293B"
        children.append(m_hdr)

        z_mod_pcb = s.Z_PCB_TOP + 8.5 + 2.5
        mod_pcb = bd.Pos(mod_x, 45.98, z_mod_pcb) * bd.Box(
            24.2, 20.0, 1.2, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        mod_pcb.label = f"ml307r_slot{slot_idx}"
        mod_pcb.color = "#1D4ED8"
        children.append(mod_pcb)

        sim_tray = bd.Pos(mod_x - 1.5, 45.98, z_mod_pcb + 1.2) * bd.Box(
            14.0, 13.0, 1.8, align=(bd.Align.CENTER, bd.Align.CENTER, bd.Align.MIN)
        )
        sim_tray.label = f"nano_sim_slot{slot_idx}"
        sim_tray.color = "#E2E8F0"
        children.append(sim_tray)

        sma = bd.Pos(mod_x, s.CAVITY_Y1, s.ANT_CENTER_Z) * _make_sma_bulkhead()
        sma.label = f"sma_bulkhead_{slot_idx}"
        sma.color = "#D97706"
        children.append(sma)

    return bd.Compound(children=children, label="populated_carrier_board")


@model
def carrier_board():
    return build_carrier_board()


if __name__ == "__main__":
    carrier_board()
