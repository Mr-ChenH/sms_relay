"""Shared exact dimensions (mm) derived from live EasyEDA Pro PCB1 (smshub_dual_ml307r_v22)."""

# Carrier PCB geometry (origin X=0, Y=0 at PCB South-West corner)
PCB_W = 92.0
PCB_D = 62.0
PCB_T = 1.6
PCB_CORNER_R = 3.0

# Exact M3 mounting hole centers & diameter measured from pcb_v22_native_dump.json
M3_HOLES = [
    (4.373, 4.373),    # SW (adjacent to J1 at X=7.0 -> use CM3x6 small-head dk<=4.8mm, e.g. 4.5mm)
    (87.627, 4.373),   # SE (standard M3x6 pan-head dk=5.5mm)
    (4.373, 57.627),   # NW (standard M3x6 pan-head dk=5.5mm)
    (87.627, 57.627),  # NE (standard M3x6 pan-head dk=5.5mm)
]
M3_CLEAR_D = 3.2
M3_PILOT_D = 2.85       # M3 self-tapping bore in polymer standoff
STANDOFF_OD = 7.2
M3_PAN_HEAD_D = 5.5     # Standard GB/T 818 M3 pan head
M3_PAN_HEAD_H = 2.2
CM3_SMALL_HEAD_D = 4.5  # Small-head CM3x6 screw (dk=4.5mm <= 4.85mm limit, leaves 0.377mm gap to J1)
CM3_SMALL_HEAD_H = 1.2

# Enclosure shell stack-up (+Z up; Z=0 is outer bottom of base_shell)
FLOOR_T = 2.4
STANDOFF_H = 4.6        # >2.2 mm clearance below trimmed THT leads
Z_PCB_BOT = FLOOR_T + STANDOFF_H        # 7.0 mm
Z_PCB_TOP = Z_PCB_BOT + PCB_T           # 8.6 mm
Z_SPLIT = Z_PCB_TOP + 10.2              # 18.8 mm (aligns J1 top & USB-C / SMA split!)
Z_CEIL = Z_PCB_TOP + 20.4               # 29.0 mm (generous headroom above ML307R SIM + SMA nut)
ROOF_T = 2.4
Z_TOP = Z_CEIL + ROOF_T                 # 31.4 mm total closed height

PCB_GAP = 0.60          # 0.60 mm per-side clearance around PCB
WALL_T = 2.80           # Full 2.80 mm structural wall

CAVITY_X0 = -PCB_GAP                    # -0.60
CAVITY_X1 = PCB_W + PCB_GAP             # 92.60
CAVITY_Y0 = -PCB_GAP                    # -0.60
CAVITY_Y1 = PCB_D + PCB_GAP             # 62.60
CAVITY_W = CAVITY_X1 - CAVITY_X0        # 93.20
CAVITY_D = CAVITY_Y1 - CAVITY_Y0        # 63.20
CAVITY_R = PCB_CORNER_R + PCB_GAP       # 3.60

OUTER_X0 = CAVITY_X0 - WALL_T           # -3.40
OUTER_X1 = CAVITY_X1 + WALL_T           # 95.40
OUTER_Y0 = CAVITY_Y0 - WALL_T           # -3.40
OUTER_Y1 = CAVITY_Y1 + WALL_T           # 65.40
OUTER_W = OUTER_X1 - OUTER_X0           # 98.80 (< 100 mm!)
OUTER_D = OUTER_Y1 - OUTER_Y0           # 68.80 (< 100 mm!)
OUTER_R = CAVITY_R + WALL_T             # 6.40
CENTER_X = PCB_W / 2.0                  # 46.00
CENTER_Y = PCB_D / 2.0                  # 31.00

# Stepped rabbet lip at Z_SPLIT (zero-overhang in both print orientations)
LIP_H = 2.0                             # Lid inner tongue extends Z=16.8..18.8 mm
LIP_AXIAL_GAP = 0.20                    # Base inner step sits at Z=16.6 mm
LIP_TONGUE_T = 1.25                     # Lid inner tongue thickness (leaves 1.35mm outer skirt)
LIP_RADIAL_GAP = 0.20                   # Radial clearance between lid tongue & base outer skirt

# Port & connector coordinates from PCB1 readback
J1_X = 12.00
J1_Y = 6.50
J1_PAD1_X = 9.50                        # +5V (Left)
J1_PAD2_X = 14.50                       # GND (Right)
J1_CUT_W = 12.0                         # X = 6.0..18.0 mm
J1_CUT_Z0 = Z_PCB_TOP + 1.0             # 9.6 mm .. 18.8 mm (U-notch in base_shell)

# Full-wall through USB-C opening: 14.0 x 8.6 mm (Z = 18.4..27.0 mm, centered on Z=22.7mm)
# Lets USB-C cable overmolds (up to 13.4 x 8.0 mm) pass completely through the wall to full mating stop,
# with ZERO partial-depth thin wall on base_shell or lid_shell!
USBC_X = 46.00                          # Midpoint of CN1 (38.38) and CN2 (53.62)
USBC_CUT_W = 14.0                       # X = 39.0..53.0 mm
USBC_CUT_Z0 = Z_SPLIT - 0.4             # 18.4 mm (0.4mm flat sill notch in full 2.8mm base wall)
USBC_CUT_Z1 = Z_PCB_TOP + 18.4          # 27.0 mm (leaves solid 4.4mm roof bridge above)

# North wall 4G LTE SMA / coax U-ports aligned with Slot 1 & Slot 2 centers
ANT1_X = 20.60                          # Midpoint of CN4 (9.93) and CN3 (31.27)
ANT2_X = 71.40                          # Midpoint of CN6 (60.73) and CN5 (82.07)
ANT_DIA = 6.50                          # Standard SMA bulkhead Ø6.5 mm mounting bore
ANT_CENTER_Z = Z_SPLIT + 4.2            # 23.0 mm (U-slot opens to Z_SPLIT=18.8, top arch at 26.25)
