#!/usr/bin/env python3
"""
Generator, Strict DRC Verifier & 1:1 A4 PDF Builder for SMS Hub Dual-ML307R Carrier PCB
Version: v2.2 Final Review-Verified Switchless Pure-THT Edition
Board: 92.0 mm x 62.0 mm (2-Layer, JLCPCB Free <=100x100mm Prototyping Tier)
Enforced DRC Clearance Threshold: 0.450 mm across:
  - Pad-to-Pad, Track-to-Pad, Track-to-Track (F.Cu & B.Cu including thermal reliefs)
  - Copper-to-Board-Edge (including all four R3.0mm rounded corners; pour inset = 1.100mm)
  - Zero Floating Copper Islands on B.Cu (verified on 0.010mm / 10um RLE raster + automatic sliver removal)
  - 100% Netlist Continuity + 2D B.Cu Ground Plane Flood-Fill + USB_5V Isolation Assertion

Key Fixes in v2.2 (Addressing Round-2 & Final Audit):
  1. Hardware MODEM_5V Power-Loss Sense (R11=10k, R12=10k -> ESP32 GPIO1): Paired with bridge firmware
     v2.2.1-usb-bridge (unified >1.65V x3 cold-start & recovery threshold, per-slot desiredPowerOn state
     retention across J1 power cycles, and POWER_STATUS_NO_RAIL failure ack when J1 is unpowered).
  2. Rounded B.Cu Ground Pour (1.10mm inset, R1.90mm corners) + Copper-to-Edge DRC (>=0.450mm).
  3. 10um-Verified Zero Floating Copper Islands on B.Cu + JP1 Standard 2.54mm (100mil) Jumper Pitch.
"""

from __future__ import annotations
import math
import re
import zipfile
from collections import deque
from dataclasses import dataclass
from pathlib import Path
from typing import List, Tuple
from PIL import Image, ImageDraw

BOARD_W = 92.0
BOARD_H = 62.0
CORNER_R = 3.0
POUR_INSET_MM = 1.100             # Gives exact 1.100mm copper-to-edge on straight sides AND R3 corners!
DRC_MIN_CLEARANCE_MM = 0.450
BCU_ANTIPAD_CLEARANCE_MM = 0.450  # +0.90mm diameter expansion around non-GND features on B.Cu


@dataclass
class Pad:
    ref: str
    pin: str
    label: str
    x: float
    y: float
    net: str
    drill_d: float = 1.05
    pad_w: float = 1.68
    pad_h: float = 1.68
    shape: str = "circle"       # "circle", "rect", "oval"
    slot_w: float = 0.0


@dataclass
class Track:
    net: str
    layer: str                  # "F.Cu" or "B.Cu"
    width: float
    pts: List[Tuple[float, float]]


@dataclass
class SilkRect:
    x0: float
    y0: float
    x1: float
    y1: float
    title: str = ""


@dataclass
class SilkText:
    x: float
    y: float
    text: str
    size: float = 1.1
    layer: str = "F.SilkS"


def rounded_rect_outline(x0: float, y0: float, x1: float, y1: float, r: float, segs_per_corner: int = 12) -> List[Tuple[float, float]]:
    pts: List[Tuple[float, float]] = []
    corners = [
        (x0 + r, y0 + r, 180.0, 270.0),
        (x1 - r, y0 + r, 270.0, 360.0),
        (x1 - r, y1 - r, 0.0,   90.0),
        (x0 + r, y1 - r, 90.0,  180.0),
    ]
    for cx, cy, a0, a1 in corners:
        for step in range(segs_per_corner + 1):
            ang = math.radians(a0 + (a1 - a0) * step / segs_per_corner)
            pts.append((round(cx + r * math.cos(ang), 4), round(cy + r * math.sin(ang), 4)))
    pts.append(pts[0])
    return pts


def build_design():
    pads: List[Pad] = []
    tracks: List[Track] = []
    rects: List[SilkRect] = []
    texts: List[SilkText] = []
    holes: List[Tuple[float, float, float]] = [
        (4.5, 4.5, 3.2),
        (87.5, 4.5, 3.2),
        (4.5, 57.5, 3.2),
        (87.5, 57.5, 3.2),
    ]

    # 1. U1: ShenXin ESP32-C3 SuperMini (Center X=46.0, USB-C facing UP & pointing South y=0)
    esp_left_pins = [
        ("1",  "5V",  "USB_5V",      "rect"),
        ("2",  "GND", "GND",         "circle"),
        ("3",  "3V3", "NC_3V3",      "circle"),
        ("4",  "IO4", "ESP_IO4",     "circle"),
        ("5",  "IO3", "ESP_IO3",     "circle"),
        ("6",  "IO2", "NC_IO2",      "circle"),
        ("7",  "IO1", "MODEM_SENSE", "circle"),  # Hardware MODEM_5V power-good sense (R11/R12)
        ("8",  "IO0", "NC_IO0",      "circle"),
    ]
    esp_right_pins = [
        ("9",  "IO5",  "ESP_IO5",  "circle"),
        ("10", "IO6",  "ESP_IO6",  "circle"),
        ("11", "IO7",  "ESP_IO7",  "circle"),
        ("12", "IO8",  "NC_IO8",   "circle"),
        ("13", "IO9",  "NC_IO9",   "circle"),
        ("14", "IO10", "ESP_IO10", "circle"),
        ("15", "IO20", "NC_IO20",  "circle"),
        ("16", "IO21", "NC_IO21",  "circle"),
    ]
    for k, (pin, lbl, net, shp) in enumerate(esp_left_pins):
        y = round(4.20 + k * 2.54, 4)
        pads.append(Pad("U1", pin, lbl, 38.38, y, net, 1.00, 1.66, 1.66, shp))
        texts.append(SilkText(40.3, y - 0.4, lbl, 0.88))
    for k, (pin, lbl, net, shp) in enumerate(esp_right_pins):
        y = round(4.20 + k * 2.54, 4)
        pads.append(Pad("U1", pin, lbl, 53.62, y, net, 1.00, 1.66, 1.66, shp))
        texts.append(SilkText(49.6, y - 0.4, lbl, 0.88))

    rects.append(SilkRect(37.0, 1.0, 55.0, 23.6, "U1: ESP32-C3 SuperMini"))
    texts.append(SilkText(40.5, 24.1, "ESP32-C3 (UP)", 0.95))
    texts.append(SilkText(41.2, 1.6, "USB-C OUT v", 0.92))

    # 2. M1 (Slot 1) & M2 (Slot 2): XiaoLanJing ML307R (SIM-slot UP, Shield DOWN, Antennas North)
    for idx, (ref, x_body, txd_net, rxd_net, en_net) in enumerate([
        ("M1", 8.50,  "M1_TXD", "M1_RXD", "M1_EN"),
        ("M2", 59.30, "M2_TXD", "M2_RXD", "M2_EN"),
    ], start=1):
        x_opt = round(x_body + 1.43, 4)       # M1: 9.93  | M2: 60.73
        x_act = round(x_opt + 21.34, 4)       # M1: 31.27 | M2: 82.07

        active_east_defs = [
            ("A1", "VIN", "MODEM_5V",      "rect"),
            ("A2", "GND", "GND",           "circle"),
            ("A3", "TXD", txd_net,         "circle"),
            ("A4", "RXD", rxd_net,         "circle"),
            ("A5", "EN",  en_net,          "circle"),
            ("A6", "BAT", f"NC_{ref}_BAT", "circle"),
        ]
        opt_west_defs = [
            ("B1", "+5V",  "MODEM_5V"),
            ("B2", "GND",  "GND"),
            ("B3", "DP",   f"NC_{ref}_DP"),
            ("B4", "DN",   f"NC_{ref}_DN"),
            ("B5", "NET",  f"NC_{ref}_NET"),
            ("B6", "BOOT", f"NC_{ref}_BOOT"),
        ]
        for k, (pin, lbl, net, shp) in enumerate(active_east_defs):
            y = round(39.63 + k * 2.54, 4)
            pads.append(Pad(ref, pin, lbl, x_act, y, net, 1.05, 1.66, 1.66, shp))
            texts.append(SilkText(x_act - 4.6, y - 0.4, lbl, 0.88))
        for k, (pin, lbl, net) in enumerate(opt_west_defs):
            y = round(39.63 + k * 2.54, 4)
            pads.append(Pad(ref, pin, lbl, x_opt, y, net, 1.05, 2.80, 1.66, "oval", slot_w=2.05))
            texts.append(SilkText(x_opt + 1.8, y - 0.4, lbl, 0.78))

        rects.append(SilkRect(x_body, 38.00, round(x_body + 24.20, 4), 58.00, f"{ref}: ML307R SLOT {idx}"))
        texts.append(SilkText(x_body + 2.2, 58.8, f"SLOT {idx} ML307R (SIM UP)", 1.02))
        texts.append(SilkText(x_body + 3.2, 55.5, "4G ANT ^       GPS ^", 0.88))

    # Dedicated Oscilloscope Droop Test Points right beside M1 & M2 VIN/GND
    pads.append(Pad("TP1", "1", "V1", 35.60, 39.63, "MODEM_5V", 0.95, 1.64, 1.64, "rect"))
    pads.append(Pad("TP1", "2", "G1", 35.60, 42.17, "GND",      0.95, 1.64, 1.64, "circle"))
    texts.append(SilkText(34.3, 43.7, "TP1", 0.78))

    pads.append(Pad("TP2", "1", "V2", 86.80, 39.63, "MODEM_5V", 0.95, 1.64, 1.64, "rect"))
    pads.append(Pad("TP2", "2", "G2", 86.80, 42.17, "GND",      0.95, 1.64, 1.64, "circle"))
    texts.append(SilkText(85.5, 43.7, "TP2", 0.78))

    # 3. Isolated External 5V Input J1 (KF301-2P 5.08mm 10A Screw Terminal at South-Left)
    #    + D2 (1N5822 3A Reverse-Polarity Schottky at y=5.50, x=21.50..34.20)
    pads.append(Pad("J1", "2", "GND",    11.20, 5.50, "GND",       1.40, 2.45, 2.45, "circle"))
    pads.append(Pad("J1", "1", "EXT+5V", 16.28, 5.50, "EXT_5V_IN", 1.40, 2.45, 2.45, "rect"))
    rects.append(SilkRect(8.5, 1.8, 19.0, 9.2))
    texts.append(SilkText(8.5, 9.8, "J1:EXT 5V/3A", 0.82))

    pads.append(Pad("D2", "A", "A", 21.50, 5.50, "EXT_5V_IN", 1.45, 2.45, 2.45, "circle"))
    pads.append(Pad("D2", "K", "K", 34.20, 5.50, "MODEM_5V",  1.45, 2.45, 2.45, "rect"))
    rects.append(SilkRect(24.0, 3.7, 31.7, 7.3))
    texts.append(SilkText(22.2, 8.0, "D2:1N5822(3A)", 0.80))

    # 4. Hardware MODEM_5V Power-Loss Sense Divider (R11=10k, R12=10k -> U1.7 IO1) in Center Zone
    #    + Optional Bench USB->MODEM Bridge D1 (1N5822, DNP) + JP1 (Standard 2.54mm Jumper, OPEN by default!)
    pads.append(Pad("R12", "1", "SNS", 41.20, 27.60, "MODEM_SENSE", 0.95, 1.66, 1.66, "rect"))
    pads.append(Pad("R12", "2", "GND", 48.82, 27.60, "GND",         0.95, 1.66, 1.66, "circle"))
    rects.append(SilkRect(42.7, 26.7, 47.3, 28.5))
    texts.append(SilkText(49.9, 27.2, "R12:10k", 0.72))

    pads.append(Pad("R11", "1", "SNS", 41.20, 31.20, "MODEM_SENSE", 0.95, 1.66, 1.66, "circle"))
    pads.append(Pad("R11", "2", "5V",  48.82, 31.20, "MODEM_5V",    0.95, 1.66, 1.66, "rect"))
    rects.append(SilkRect(42.7, 30.3, 47.3, 32.1))
    texts.append(SilkText(49.9, 30.8, "R11:10k", 0.72))

    pads.append(Pad("D1", "K", "K", 41.20, 36.20, "USB_5V_D", 1.45, 2.40, 2.40, "rect"))
    pads.append(Pad("D1", "A", "A", 53.90, 36.20, "USB_5V",   1.45, 2.40, 2.40, "circle"))
    rects.append(SilkRect(43.7, 34.5, 51.4, 37.9))
    texts.append(SilkText(41.2, 38.4, "D1:1N5822(OPT)", 0.74))

    # JP1 with EXACT 2.54mm (100mil) standard jumper cap pitch!
    pads.append(Pad("JP1", "1", "USB", 46.23, 42.20, "USB_5V_D", 1.00, 1.66, 1.66, "circle"))
    pads.append(Pad("JP1", "2", "MOD", 48.77, 42.20, "MODEM_5V", 1.00, 1.66, 1.66, "rect"))
    rects.append(SilkRect(44.9, 40.9, 50.1, 43.5))
    texts.append(SilkText(40.2, 44.2, "JP1:2.54mm(OPEN)", 0.74))

    # 5. Bulk Electrolytic Caps C1, C2 (470uF/10V D8mm, P=3.50mm) & Ceramic C3, C4 (100nF, P=5.08mm)
    pads.append(Pad("C1", "1", "+", 10.00, 30.50, "MODEM_5V", 0.95, 1.76, 1.76, "rect"))
    pads.append(Pad("C1", "2", "-", 13.50, 30.50, "GND",      0.95, 1.76, 1.76, "circle"))
    texts.append(SilkText(7.2, 35.3, "C1:470uF(+L)", 0.78))

    pads.append(Pad("C3", "1", "1", 10.00, 22.00, "MODEM_5V", 0.90, 1.68, 1.68, "rect"))
    pads.append(Pad("C3", "2", "2", 15.08, 22.00, "GND",      0.90, 1.68, 1.68, "circle"))
    texts.append(SilkText(10.0, 23.8, "C3:104", 0.78))

    pads.append(Pad("C2", "1", "+", 78.50, 30.50, "MODEM_5V", 0.95, 1.76, 1.76, "rect"))
    pads.append(Pad("C2", "2", "-", 82.00, 30.50, "GND",      0.95, 1.76, 1.76, "circle"))
    texts.append(SilkText(75.5, 35.3, "C2:470uF(+L)", 0.78))

    pads.append(Pad("C4", "1", "1", 76.92, 22.00, "MODEM_5V", 0.90, 1.68, 1.68, "rect"))
    pads.append(Pad("C4", "2", "2", 82.00, 22.00, "GND",      0.90, 1.68, 1.68, "circle"))
    texts.append(SilkText(77.0, 23.8, "C4:104", 0.78))

    # 6. Series 1kR Resistors (R1..R6, y=16.20 -> 23.82) + Shunt/Pull-Down Resistors (R7..R10, y=27.60 -> 35.22)
    for ref, x, net_bot, net_top in [
        ("R2", 25.50, "ESP_IO4", "M1_TXD"),
        ("R1", 29.50, "ESP_IO3", "M1_RXD"),
        ("R3", 33.50, "ESP_IO5", "M1_EN"),
    ]:
        pads.append(Pad(ref, "1", f"{ref}_B", x, 16.20, net_bot, 0.95, 1.68, 1.68, "rect"))
        pads.append(Pad(ref, "2", f"{ref}_T", x, 23.82, net_top, 0.95, 1.68, 1.68, "circle"))
        rects.append(SilkRect(x - 1.0, 17.7, x + 1.0, 22.3))
        texts.append(SilkText(x - 1.0, 14.0, ref, 0.82))
    texts.append(SilkText(26.2, 25.0, "3x1kR", 0.82))

    pads.append(Pad("R8", "1", "GND", 18.50, 27.60, "GND",    0.95, 1.68, 1.68, "circle"))
    pads.append(Pad("R8", "2", "EN",  18.50, 35.22, "M1_EN",  0.95, 1.68, 1.68, "rect"))
    rects.append(SilkRect(17.5, 29.1, 19.5, 33.7))
    texts.append(SilkText(16.6, 36.0, "R8:10k", 0.74))

    pads.append(Pad("R7", "1", "GND", 22.20, 27.60, "GND",    0.95, 1.68, 1.68, "circle"))
    pads.append(Pad("R7", "2", "RXD", 22.20, 35.22, "M1_RXD", 0.95, 1.68, 1.68, "rect"))
    rects.append(SilkRect(21.2, 29.1, 23.2, 33.7))
    texts.append(SilkText(20.8, 36.0, "R7:DNP", 0.74))

    for ref, x, net_bot, net_top in [
        ("R6", 59.50, "ESP_IO10", "M2_EN"),
        ("R5", 63.50, "ESP_IO7",  "M2_TXD"),
        ("R4", 67.50, "ESP_IO6",  "M2_RXD"),
    ]:
        pads.append(Pad(ref, "1", f"{ref}_B", x, 16.20, net_bot, 0.95, 1.68, 1.68, "rect"))
        pads.append(Pad(ref, "2", f"{ref}_T", x, 23.82, net_top, 0.95, 1.68, 1.68, "circle"))
        rects.append(SilkRect(x - 1.0, 17.7, x + 1.0, 22.3))
        texts.append(SilkText(x - 1.0, 14.0, ref, 0.82))
    texts.append(SilkText(60.5, 25.0, "3x1kR", 0.82))

    pads.append(Pad("R10", "1", "GND", 66.50, 27.60, "GND",   0.95, 1.68, 1.68, "circle"))
    pads.append(Pad("R10", "2", "EN",  66.50, 35.22, "M2_EN", 0.95, 1.68, 1.68, "rect"))
    rects.append(SilkRect(65.5, 29.1, 67.5, 33.7))
    texts.append(SilkText(64.8, 36.0, "R10:10k", 0.74))

    pads.append(Pad("R9", "1", "GND", 70.80, 27.60, "GND",    0.95, 1.68, 1.68, "circle"))
    pads.append(Pad("R9", "2", "RXD", 70.80, 35.22, "M2_RXD", 0.95, 1.68, 1.68, "rect"))
    rects.append(SilkRect(69.8, 29.1, 71.8, 33.7))
    texts.append(SilkText(69.3, 36.0, "R9:DNP", 0.74))

    # Center Board Title Silkscreen
    texts.append(SilkText(36.2, 55.6, "SMS-HUB DUAL ML307R", 1.15))
    texts.append(SilkText(36.6, 53.2, "SWITCHLESS THT v2.2", 0.95))
    texts.append(SilkText(36.8, 51.0, "USB=MCU | J1=MODEMS", 0.85))
    texts.append(SilkText(36.8, 48.8, "IO1=5V-SNS >=0.45mm", 0.82))

    # =========================================================================
    # ROUTING (Zero dead copper islands, >=0.450mm clearance everywhere!)
    # =========================================================================

    # --- 1. Power Bus: EXT_5V_IN & MODEM_5V (1.80 mm) ---
    tracks.append(Track("EXT_5V_IN", "F.Cu", 1.80, [
        (16.28, 5.50), (21.50, 5.50),
    ]))

    # Optional USB_5V: U1.1 (38.38, 4.20) -> up center of U1 (x=45.20) -> East to D1.A (53.90, 36.20) on B.Cu
    tracks.append(Track("USB_5V", "B.Cu", 1.00, [
        (38.38, 4.20), (45.20, 4.20), (45.20, 24.50), (53.90, 24.50), (53.90, 36.20),
    ]))
    # D1.K (41.20, 36.20) -> JP1.1 (46.23, 42.20) on F.Cu
    tracks.append(Track("USB_5V_D", "F.Cu", 1.00, [
        (41.20, 36.20), (41.20, 42.20), (46.23, 42.20),
    ]))

    # MODEM_5V Left Branch on F.Cu (1.80 mm — keeps B.Cu West of U1 100% free of tracks -> ZERO U1.L dead copper!):
    tracks.append(Track("MODEM_5V", "F.Cu", 1.80, [
        (34.20, 5.50), (34.20, 9.20), (10.00, 9.20), (10.00, 22.00),
        (10.00, 30.50), (9.93, 32.00), (9.93, 39.63),
    ]))
    # Connect C1.1 (10.00, 30.50) -> M1.A1 (31.27, 39.63) -> TP1.1 (35.60, 39.63) on B.Cu
    tracks.append(Track("MODEM_5V", "B.Cu", 1.80, [
        (10.00, 30.50), (10.00, 37.50), (29.00, 37.50), (31.27, 39.63), (35.60, 39.63),
    ]))
    # Connect TP1.1 (35.60, 39.63) -> East to x=39.80 (well clear of TP1.2 at y=42.17!) -> JP1.2 (48.77, 42.20)
    # -> x=56.60 (well clear of M2.B2 spoke and D1.A!) -> M2.B1 (60.73, 39.63) & R11.2 (48.82, 31.20) on B.Cu!
    tracks.append(Track("MODEM_5V", "B.Cu", 1.80, [
        (35.60, 39.63), (39.80, 39.63), (39.80, 46.20), (48.77, 46.20), (48.77, 42.20),
    ]))
    tracks.append(Track("MODEM_5V", "B.Cu", 1.80, [
        (48.77, 46.20), (56.60, 46.20), (56.60, 39.63), (60.73, 39.63),
    ]))
    # Feed R11.2 (48.82, 31.20) cleanly on F.Cu straight down from JP1.2 (48.77, 42.20) between D1 pads!
    tracks.append(Track("MODEM_5V", "F.Cu", 0.80, [
        (48.77, 42.20), (48.82, 41.00), (48.82, 31.20),
    ]))
    tracks.append(Track("MODEM_5V", "B.Cu", 1.80, [
        (60.73, 39.63), (63.00, 37.50), (78.50, 37.50), (79.80, 37.50), (82.07, 39.63), (86.80, 39.63),
    ]))
    tracks.append(Track("MODEM_5V", "B.Cu", 1.80, [
        (78.50, 37.50), (78.50, 30.50), (76.92, 28.90), (76.92, 22.00),
    ]))

    # --- 2. MODEM_SENSE (U1.7 IO1 <-> R12.1 <-> R11.1) ---
    # Exit U1.7 horizontally East at y=19.44 so its B.Cu anti-pad stays well away from the
    # U1.7/U1.8 anti-pad cusp at (38.54, 20.71), preventing any micro copper sliver!
    tracks.append(Track("MODEM_SENSE", "B.Cu", 0.50, [
        (38.38, 19.44), (41.20, 19.44), (41.20, 27.60),
    ]))
    tracks.append(Track("MODEM_SENSE", "F.Cu", 0.50, [
        (41.20, 27.60), (41.20, 31.20),
    ]))

    # --- 3. Slot 1 UART & EN Signals (100% Planar on F.Cu!) ---
    tracks.append(Track("ESP_IO4", "F.Cu", 0.50, [
        (38.38, 11.82), (27.50, 11.82), (25.50, 13.82), (25.50, 16.20),
    ]))
    tracks.append(Track("ESP_IO3", "F.Cu", 0.50, [
        (38.38, 14.36), (31.00, 14.36), (29.50, 15.86), (29.50, 16.20),
    ]))
    tracks.append(Track("ESP_IO5", "F.Cu", 0.50, [
        (53.62, 4.20), (47.50, 4.20), (47.50, 24.20), (36.00, 24.20), (36.00, 16.20), (33.50, 16.20),
    ]))

    tracks.append(Track("M1_TXD", "F.Cu", 0.50, [
        (25.50, 23.82), (25.50, 44.71), (31.27, 44.71),
    ]))
    tracks.append(Track("M1_RXD", "F.Cu", 0.50, [
        (29.50, 23.82), (29.50, 28.80), (33.43, 32.73), (33.43, 47.25), (31.27, 47.25),
    ]))
    tracks.append(Track("M1_RXD", "F.Cu", 0.50, [
        (31.27, 47.25), (22.20, 47.25), (22.20, 35.22),
    ]))
    tracks.append(Track("M1_EN", "F.Cu", 0.50, [
        (33.50, 23.82), (33.50, 26.30), (37.80, 26.30), (37.80, 49.79), (31.27, 49.79),
    ]))
    tracks.append(Track("M1_EN", "F.Cu", 0.50, [
        (31.27, 49.79), (18.50, 49.79), (18.50, 35.22),
    ]))

    # --- 4. Slot 2 UART & EN Signals (100% Planar on F.Cu!) ---
    tracks.append(Track("ESP_IO10", "F.Cu", 0.50, [
        (53.62, 16.90), (57.80, 16.90), (59.50, 16.20),
    ]))
    tracks.append(Track("ESP_IO7", "F.Cu", 0.50, [
        (53.62, 9.28), (61.00, 9.28), (63.50, 11.78), (63.50, 16.20),
    ]))
    tracks.append(Track("ESP_IO6", "F.Cu", 0.50, [
        (53.62, 6.74), (64.50, 6.74), (67.50, 9.74), (67.50, 16.20),
    ]))

    tracks.append(Track("M2_EN", "F.Cu", 0.50, [
        (59.50, 23.82), (59.50, 35.22), (66.50, 35.22), (66.50, 49.79), (82.07, 49.79),
    ]))
    tracks.append(Track("M2_RXD", "F.Cu", 0.50, [
        (67.50, 23.82), (68.90, 25.22), (68.90, 35.22), (70.80, 35.22), (70.80, 47.25), (82.07, 47.25),
    ]))
    tracks.append(Track("M2_TXD", "F.Cu", 0.50, [
        (63.50, 23.82), (65.40, 20.01), (74.20, 20.01), (74.20, 44.71), (82.07, 44.71),
    ]))

    # --- 5. Perpendicular Thermal Relief Spokes tying every GND pad into B.Cu Solid Ground Plane ---
    for p in pads:
        if p.net != "GND":
            continue
        if p.ref == "U1":
            rx = round(p.pad_w / 2.0 + BCU_ANTIPAD_CLEARANCE_MM + 0.45, 4)
            tracks.append(Track("GND", "B.Cu", 0.50, [(round(p.x - rx, 4), p.y), (round(p.x + rx, 4), p.y)]))
        elif p.ref in ("M1", "M2", "TP1", "TP2"):
            rx = round(p.pad_w / 2.0 + BCU_ANTIPAD_CLEARANCE_MM + 0.35, 4)
            tracks.append(Track("GND", "B.Cu", 0.50, [(round(p.x - rx, 4), p.y), (round(p.x + rx, 4), p.y)]))
        else:
            ry = round(p.pad_h / 2.0 + BCU_ANTIPAD_CLEARANCE_MM + 0.35, 4)
            tracks.append(Track("GND", "B.Cu", 0.50, [(p.x, round(p.y - ry, 4)), (p.x, round(p.y + ry, 4))]))

    return pads, tracks, rects, texts, holes


# =============================================================================
# STRICT GEOMETRIC DRC, BOARD-EDGE CHECK & ZERO-DEAD-COPPER B.CU VERIFIER
# =============================================================================
def pt_seg_dist(px: float, py: float, x1: float, y1: float, x2: float, y2: float) -> float:
    dx, dy = x2 - x1, y2 - y1
    l2 = dx * dx + dy * dy
    if l2 == 0.0:
        return math.hypot(px - x1, py - y1)
    t = max(0.0, min(1.0, ((px - x1) * dx + (py - y1) * dy) / l2))
    return math.hypot(px - (x1 + t * dx), py - (y1 + t * dy))


def seg_seg_dist(a1, a2, b1, b2) -> float:
    def orient(A, B, C):
        return (B[0] - A[0]) * (C[1] - A[1]) - (B[1] - A[1]) * (C[0] - A[0])

    def on_seg(A, B, P):
        return min(A[0], B[0]) - 1e-9 <= P[0] <= max(A[0], B[0]) + 1e-9 and min(A[1], B[1]) - 1e-9 <= P[1] <= max(A[1], B[1]) + 1e-9

    o1, o2 = orient(a1, a2, b1), orient(a1, a2, b2)
    o3, o4 = orient(b1, b2, a1), orient(b1, b2, a2)
    if (o1 * o2 < 0 and o3 * o4 < 0) or (abs(o1) < 1e-9 and on_seg(a1, a2, b1)) or (abs(o2) < 1e-9 and on_seg(a1, a2, b2)) or (abs(o3) < 1e-9 and on_seg(b1, b2, a1)) or (abs(o4) < 1e-9 and on_seg(b1, b2, a2)):
        return 0.0
    return min(
        pt_seg_dist(a1[0], a1[1], b1[0], b1[1], b2[0], b2[1]),
        pt_seg_dist(a2[0], a2[1], b1[0], b1[1], b2[0], b2[1]),
        pt_seg_dist(b1[0], b1[1], a1[0], a1[1], a2[0], a2[1]),
        pt_seg_dist(b2[0], b2[1], a1[0], a1[1], a2[0], a2[1]),
    )


def dist_to_rounded_board_edge(x: float, y: float) -> float:
    """Exact signed distance inside rounded rectangle [0..BOARD_W] x [0..BOARD_H] with radius CORNER_R."""
    cx = min(max(x, CORNER_R), BOARD_W - CORNER_R)
    cy = min(max(y, CORNER_R), BOARD_H - CORNER_R)
    if cx != x and cy != y:
        # In one of the 4 corner quadrants
        return CORNER_R - math.hypot(x - cx, y - cy)
    return min(x, BOARD_W - x, y, BOARD_H - y)


def pad_exact_clearance_to_seg(p: Pad, a1: Tuple[float, float], a2: Tuple[float, float], half_w: float) -> float:
    if p.shape == "rect":
        rx0, rx1 = p.x - p.pad_w / 2.0, p.x + p.pad_w / 2.0
        ry0, ry1 = p.y - p.pad_h / 2.0, p.y + p.pad_h / 2.0
        if rx0 <= a1[0] <= rx1 and ry0 <= a1[1] <= ry1:
            return -half_w
        if rx0 <= a2[0] <= rx1 and ry0 <= a2[1] <= ry1:
            return -half_w
        edges = [((rx0, ry0), (rx1, ry0)), ((rx1, ry0), (rx1, ry1)), ((rx1, ry1), (rx0, ry1)), ((rx0, ry1), (rx0, ry0))]
        return min(seg_seg_dist(a1, a2, e0, e1) for e0, e1 in edges) - half_w
    half_dx = max(0.0, (p.pad_w - p.pad_h) / 2.0)
    return seg_seg_dist(a1, a2, (p.x - half_dx, p.y), (p.x + half_dx, p.y)) - p.pad_h / 2.0 - half_w


def pad_exact_clearance_to_pad(p1: Pad, p2: Pad) -> float:
    def rect_edges(p: Pad):
        rx0, rx1 = p.x - p.pad_w / 2.0, p.x + p.pad_w / 2.0
        ry0, ry1 = p.y - p.pad_h / 2.0, p.y + p.pad_h / 2.0
        return [((rx0, ry0), (rx1, ry0)), ((rx1, ry0), (rx1, ry1)), ((rx1, ry1), (rx0, ry1)), ((rx0, ry1), (rx0, ry0))]

    if p1.shape == "rect" and p2.shape == "rect":
        dx = max(0.0, abs(p1.x - p2.x) - (p1.pad_w + p2.pad_w) / 2.0)
        dy = max(0.0, abs(p1.y - p2.y) - (p1.pad_h + p2.pad_h) / 2.0)
        return math.hypot(dx, dy)
    if p1.shape == "rect":
        return min(pad_exact_clearance_to_seg(p2, e0, e1, 0.0) for e0, e1 in rect_edges(p1))
    if p2.shape == "rect":
        return min(pad_exact_clearance_to_seg(p1, e0, e1, 0.0) for e0, e1 in rect_edges(p2))
    h1 = max(0.0, (p1.pad_w - p1.pad_h) / 2.0)
    h2 = max(0.0, (p2.pad_w - p2.pad_h) / 2.0)
    return seg_seg_dist((p1.x - h1, p1.y), (p1.x + h1, p1.y), (p2.x - h2, p2.y), (p2.x + h2, p2.y)) - (p1.pad_h + p2.pad_h) / 2.0


def _rle_connected_components(img: Image.Image) -> Tuple[int, List[int], List[Tuple[int, int, int, int]], List[int], bytes, int, int]:
    """Fast 4-connected RLE union-find over an 8-bit binary image (255 = copper, 0 = clear)."""
    w, h = img.size
    raw = img.tobytes()
    parent: List[int] = []
    run_y: List[int] = []
    run_x0: List[int] = []
    run_x1: List[int] = []
    prev_runs: List[Tuple[int, int, int]] = []

    def find(i: int) -> int:
        while parent[i] != i:
            parent[i] = parent[parent[i]]
            i = parent[i]
        return i

    for y in range(h):
        row = raw[y * w : (y + 1) * w]
        cur_runs: List[Tuple[int, int, int]] = []
        p_idx = 0
        p_len = len(prev_runs)
        for m in re.finditer(b"\xff+", row):
            x0, x1 = m.start(), m.end()
            rid = len(parent)
            parent.append(rid)
            run_y.append(y)
            run_x0.append(x0)
            run_x1.append(x1)
            cur_runs.append((x0, x1, rid))
            while p_idx < p_len and prev_runs[p_idx][1] <= x0:
                p_idx += 1
            k = p_idx
            while k < p_len and prev_runs[k][0] < x1:
                ra, rb = find(rid), find(prev_runs[k][2])
                if ra != rb:
                    parent[rb] = ra
                k += 1
        prev_runs = cur_runs

    root_map: dict[int, int] = {}
    areas: List[int] = []
    bboxes: List[Tuple[int, int, int, int]] = []
    run_comp: List[int] = [0] * len(parent)
    for rid in range(len(parent)):
        r = find(rid)
        cid = root_map.get(r)
        span = run_x1[rid] - run_x0[rid]
        ry, rx0, rx1 = run_y[rid], run_x0[rid], run_x1[rid]
        if cid is None:
            cid = len(areas)
            root_map[r] = cid
            areas.append(span)
            bboxes.append((rx0, ry, rx1 - 1, ry))
        else:
            areas[cid] += span
            bx0, by0, bx1, by1 = bboxes[cid]
            bboxes[cid] = (min(bx0, rx0), min(by0, ry), max(bx1, rx1 - 1), max(by1, ry))
        run_comp[rid] = cid

    return len(areas), areas, bboxes, run_comp, raw, w, h


def analyze_bcu_gnd_pour_and_islands(pads: List[Pad], tracks: List[Track], holes: List[Tuple[float, float, float]]) -> Tuple[List[str], List[Tuple[float, float, float]]]:
    """
    Rasterize the exact B.Cu Ground Pour at 0.010 mm (10 um = 100 px/mm, 0.0001 mm^2/px!) resolution:
      1. Identify any disconnected floating pour slivers of ANY size (>= 0.0001 mm^2) and emit
         %LPC*% cleanup flashes if any exist.
      2. Re-verify at 10 um resolution after cleanup that EXACTLY ONE connected component exists
         on the B.Cu GND plane (0 floating islands) and ALL 17 GND pads belong to it!
    """
    RES = 100.0  # 100 pixels/mm = 0.010 mm (10 um) resolution!
    gw = int(round(BOARD_W * RES)) + 1
    gh = int(round(BOARD_H * RES)) + 1
    exp2 = BCU_ANTIPAD_CLEARANCE_MM * 2.0

    def draw_obround(dr: ImageDraw.ImageDraw, cx: float, cy: float, w_mm: float, h_mm: float, fill_val: int) -> None:
        hw, hh = w_mm * RES / 2.0, h_mm * RES / 2.0
        px, py = cx * RES, cy * RES
        if hw >= hh:
            dx = hw - hh
            if dx > 0:
                dr.rectangle([px - dx, py - hh, px + dx, py + hh], fill=fill_val)
            dr.ellipse([px - dx - hh, py - hh, px - dx + hh, py + hh], fill=fill_val)
            dr.ellipse([px + dx - hh, py - hh, px + dx + hh, py + hh], fill=fill_val)
        else:
            dy = hh - hw
            dr.rectangle([px - hw, py - dy, px + hw, py + dy], fill=fill_val)
            dr.ellipse([px - hw, py - dy - hw, px + hw, py - dy + hw], fill=fill_val)
            dr.ellipse([px - hw, py + dy - hw, px + hw, py + dy + hw], fill=fill_val)

    def draw_pad_shape(dr: ImageDraw.ImageDraw, p: Pad, extra_mm: float, fill_val: int) -> None:
        w_mm, h_mm = p.pad_w + extra_mm, p.pad_h + extra_mm
        px, py = p.x * RES, p.y * RES
        hw, hh = w_mm * RES / 2.0, h_mm * RES / 2.0
        if p.shape == "rect":
            dr.rectangle([px - hw, py - hh, px + hw, py + hh], fill=fill_val)
        elif p.shape == "circle":
            dr.ellipse([px - hw, py - hh, px + hw, py + hh], fill=fill_val)
        else:
            draw_obround(dr, p.x, p.y, w_mm, h_mm, fill_val)

    def draw_stroke(dr: ImageDraw.ImageDraw, pts: List[Tuple[float, float]], width_mm: float, fill_val: int) -> None:
        r_px = width_mm * RES / 2.0
        w_px = max(1, int(round(width_mm * RES)))
        for i in range(len(pts) - 1):
            x1, y1 = pts[i][0] * RES, pts[i][1] * RES
            x2, y2 = pts[i + 1][0] * RES, pts[i + 1][1] * RES
            dr.line([(x1, y1), (x2, y2)], fill=fill_val, width=w_px)
            dr.ellipse([x1 - r_px, y1 - r_px, x1 + r_px, y1 + r_px], fill=fill_val)
            dr.ellipse([x2 - r_px, y2 - r_px, x2 + r_px, y2 + r_px], fill=fill_val)

    def render_pour_image(flashes: List[Tuple[float, float, float]]) -> Image.Image:
        img = Image.new("L", (gw, gh), 0)
        dr = ImageDraw.Draw(img)
        pour_pts = rounded_rect_outline(POUR_INSET_MM, POUR_INSET_MM, BOARD_W - POUR_INSET_MM, BOARD_H - POUR_INSET_MM, CORNER_R - POUR_INSET_MM)
        dr.polygon([(px * RES, py * RES) for px, py in pour_pts], fill=255)

        for hx, hy, _ in holes:
            hr = 3.10 * RES
            dr.ellipse([hx * RES - hr, hy * RES - hr, hx * RES + hr, hy * RES + hr], fill=0)
        for tr in tracks:
            if tr.layer == "B.Cu" and tr.net != "GND":
                draw_stroke(dr, tr.pts, tr.width + exp2, 0)
        for p in pads:
            draw_pad_shape(dr, p, exp2, 0)
        for fx, fy, fd in flashes:
            fr = fd * RES / 2.0
            dr.ellipse([fx * RES - fr, fy * RES - fr, fx * RES + fr, fy * RES + fr], fill=0)

        # Paint back GND thermal spokes and GND pads
        for tr in tracks:
            if tr.layer == "B.Cu" and tr.net == "GND":
                draw_stroke(dr, tr.pts, tr.width, 255)
        for p in pads:
            if p.net == "GND":
                draw_pad_shape(dr, p, 0.0, 255)
        return img

    img0 = render_pour_image([])
    cnt0, areas0, bboxes0, _, _, _, _ = _rle_connected_components(img0)
    main_cid = max(range(cnt0), key=lambda i: areas0[i])
    cleanup_flashes: List[Tuple[float, float, float]] = []
    for cid in range(cnt0):
        if cid == main_cid:
            continue
        bx0, by0, bx1, by1 = bboxes0[cid]
        cx_mm = round((bx0 + bx1) / (2.0 * RES), 3)
        cy_mm = round((by0 + by1) / (2.0 * RES), 3)
        diag_mm = math.hypot(bx1 - bx0, by1 - by0) / RES
        d_mm = round(max(0.24, diag_mm + 0.08), 3)
        cleanup_flashes.append((cx_mm, cy_mm, d_mm))

    img_final = render_pour_image(cleanup_flashes) if cleanup_flashes else img0
    post_cnt, post_areas, post_bboxes, _, raw_final, fw, _ = _rle_connected_components(img_final)
    errs = []
    if post_cnt != 1:
        sliver_info = [
            f"area={post_areas[c]/(RES*RES):.5f}mm^2 bbox=({post_bboxes[c][0]/RES:.2f},{post_bboxes[c][1]/RES:.2f})-({post_bboxes[c][2]/RES:.2f},{post_bboxes[c][3]/RES:.2f})"
            for c in range(post_cnt) if post_areas[c] != max(post_areas)
        ]
        errs.append(f"B.CU POUR STILL HAS {post_cnt - 1} FLOATING ISLANDS AT 10um: {sliver_info}")

    for p in pads:
        if p.net == "GND":
            ix, iy = int(round(p.x * RES)), int(round(p.y * RES))
            if raw_final[iy * fw + ix] == 0:
                errs.append(f"GND PAD ISOLATED FROM B.CU PLANE: {p.ref}.{p.pin} at ({p.x},{p.y})")
    return errs, cleanup_flashes


def run_drc_and_continuity(pads: List[Pad], tracks: List[Track], holes: List[Tuple[float, float, float]]) -> Tuple[float, List[Tuple[float, float, float]]]:
    min_clr = min(BCU_ANTIPAD_CLEARANCE_MM, POUR_INSET_MM)
    worst_desc = f"B.Cu GND pour anti-pad gap ({BCU_ANTIPAD_CLEARANCE_MM:.3f}mm)"
    errors = []

    # 1. Pad-to-Pad clearance
    for i in range(len(pads)):
        for j in range(i + 1, len(pads)):
            p1, p2 = pads[i], pads[j]
            if p1.net == p2.net:
                continue
            clr = pad_exact_clearance_to_pad(p1, p2)
            if clr < min_clr:
                min_clr = clr
                worst_desc = f"Pad {p1.ref}.{p1.pin}({p1.net}) <-> Pad {p2.ref}.{p2.pin}({p2.net})"
            if clr < DRC_MIN_CLEARANCE_MM:
                errors.append(f"PAD-PAD CLEARANCE {clr:.3f}mm (<{DRC_MIN_CLEARANCE_MM:.3f}mm): {p1.ref}.{p1.pin} vs {p2.ref}.{p2.pin}")

    # 2. Track-to-Pad clearance
    for tr in tracks:
        for s_idx in range(len(tr.pts) - 1):
            a1, a2 = tr.pts[s_idx], tr.pts[s_idx + 1]
            for p in pads:
                if p.net == tr.net:
                    continue
                clr = pad_exact_clearance_to_seg(p, a1, a2, tr.width / 2.0)
                if clr < min_clr:
                    min_clr = clr
                    worst_desc = f"Track({tr.net},{tr.layer}) <-> Pad {p.ref}.{p.pin}({p.net})"
                if clr < DRC_MIN_CLEARANCE_MM:
                    errors.append(f"TRACK-PAD CLEARANCE {clr:.3f}mm (<{DRC_MIN_CLEARANCE_MM:.3f}mm): Track({tr.net},{tr.layer}) vs {p.ref}.{p.pin}({p.net})")

    # 3. Track-to-Track clearance on same layer
    for i in range(len(tracks)):
        for j in range(i + 1, len(tracks)):
            t1, t2 = tracks[i], tracks[j]
            if t1.layer != t2.layer or t1.net == t2.net:
                continue
            for s1 in range(len(t1.pts) - 1):
                for s2 in range(len(t2.pts) - 1):
                    d = seg_seg_dist(t1.pts[s1], t1.pts[s1 + 1], t2.pts[s2], t2.pts[s2 + 1])
                    clr = d - (t1.width + t2.width) / 2.0
                    if clr < min_clr:
                        min_clr = clr
                        worst_desc = f"Track({t1.net},{t1.layer}) <-> Track({t2.net},{t2.layer})"
                    if clr < DRC_MIN_CLEARANCE_MM:
                        errors.append(f"TRACK-TRACK CLEARANCE {clr:.3f}mm (<{DRC_MIN_CLEARANCE_MM:.3f}mm): {t1.net} vs {t2.net} on {t1.layer}")

    # 4. Mounting hole clearance & Copper-to-Board-Edge clearance (including R3 rounded corners!)
    for p in pads:
        edge_clr = dist_to_rounded_board_edge(p.x, p.y) - max(p.pad_w, p.pad_h) / 2.0
        if edge_clr < min_clr:
            min_clr = edge_clr
            worst_desc = f"Pad {p.ref}.{p.pin} <-> BoardEdge"
        if edge_clr < DRC_MIN_CLEARANCE_MM:
            errors.append(f"PAD-EDGE CLEARANCE {edge_clr:.3f}mm: {p.ref}.{p.pin}")
    for tr in tracks:
        for px, py in tr.pts:
            edge_clr = dist_to_rounded_board_edge(px, py) - tr.width / 2.0
            if edge_clr < min_clr:
                min_clr = edge_clr
                worst_desc = f"Track({tr.net},{tr.layer}) <-> BoardEdge"
            if edge_clr < DRC_MIN_CLEARANCE_MM:
                errors.append(f"TRACK-EDGE CLEARANCE {edge_clr:.3f}mm: {tr.net} at ({px},{py})")
    for px, py in rounded_rect_outline(POUR_INSET_MM, POUR_INSET_MM, BOARD_W - POUR_INSET_MM, BOARD_H - POUR_INSET_MM, CORNER_R - POUR_INSET_MM):
        edge_clr = dist_to_rounded_board_edge(px, py)
        if edge_clr < DRC_MIN_CLEARANCE_MM:
            errors.append(f"POUR-EDGE CLEARANCE {edge_clr:.3f}mm at ({px},{py})")

    for hx, hy, hd in holes:
        for p in pads:
            clr = pad_exact_clearance_to_seg(p, (hx, hy), (hx, hy), 3.0)
            if clr < DRC_MIN_CLEARANCE_MM:
                errors.append(f"HOLE-PAD CLEARANCE {clr:.3f}mm at ({hx},{hy}) vs {p.ref}.{p.pin}")
        for tr in tracks:
            for s_idx in range(len(tr.pts) - 1):
                d = pt_seg_dist(hx, hy, tr.pts[s_idx][0], tr.pts[s_idx][1], tr.pts[s_idx + 1][0], tr.pts[s_idx + 1][1])
                if d - 3.0 - tr.width / 2.0 < DRC_MIN_CLEARANCE_MM:
                    errors.append(f"HOLE-TRACK CLEARANCE {d - 3.0 - tr.width / 2.0:.3f}mm at ({hx},{hy}) vs {tr.net}")

    # 5. Netlist Continuity + JP1 2.54mm Pitch Check + Zero-Dead-Copper B.Cu Flood-Fill
    jp1_pads = [p for p in pads if p.ref == "JP1"]
    if len(jp1_pads) == 2:
        jp_pitch = math.hypot(jp1_pads[0].x - jp1_pads[1].x, jp1_pads[0].y - jp1_pads[1].y)
        if abs(jp_pitch - 2.54) > 0.01:
            errors.append(f"JP1 PITCH {jp_pitch:.3f}mm != 2.540mm")

    nets = {}
    for p in pads:
        if not p.net.startswith("NC_") and p.net != "GND":
            nets.setdefault(p.net, []).append(p)
    for n, ps in sorted(nets.items()):
        coords = [(round(p.x, 2), round(p.y, 2)) for p in ps]
        adj = {c: set() for c in coords}
        for t in tracks:
            if t.net != n:
                continue
            pts = [(round(x, 2), round(y, 2)) for x, y in t.pts]
            for pt in pts:
                adj.setdefault(pt, set())
            for i in range(len(pts) - 1):
                adj[pts[i]].add(pts[i + 1])
                adj[pts[i + 1]].add(pts[i])
        seen = {coords[0]}
        q = [coords[0]]
        while q:
            cur = q.pop()
            for nxt in adj.get(cur, ()):
                if nxt not in seen:
                    seen.add(nxt)
                    q.append(nxt)
        missing = [c for c in coords if c not in seen]
        if missing:
            errors.append(f"NET DISCONNECTED {n}: {missing}")

    gnd_errs, cleanup_flashes = analyze_bcu_gnd_pour_and_islands(pads, tracks, holes)
    errors.extend(gnd_errs)

    usb_pads = {p.net for p in pads if p.ref == "U1" and p.pin == "1"}
    ext_pads = {p.net for p in pads if p.ref == "J1" and p.pin == "1"}
    if usb_pads & ext_pads or "MODEM_5V" in usb_pads:
        errors.append("FATAL: USB_5V is not isolated from EXT_5V_IN / MODEM_5V!")

    if errors:
        raise RuntimeError("DRC / NETLIST FAILED:\n  " + "\n  ".join(errors))
    gnd_count = sum(1 for p in pads if p.net == "GND")
    print(
        f"[DRC PASS v2.2] Board={BOARD_W}x{BOARD_H}mm | Gate={DRC_MIN_CLEARANCE_MM:.3f}mm | "
        f"ActualMinClearance={min_clr:.3f}mm ({worst_desc}) | EdgeInset={POUR_INSET_MM:.3f}mm | "
        f"CleanedSlivers={len(cleanup_flashes)} (0 floating islands) | Nets={len(nets)} + GND({gnd_count} pads)"
    )
    return min_clr, cleanup_flashes


# =============================================================================
# KICAD 8 (.kicad_pcb), GERBER (.ZIP), 1:1 PDF, AND SVG WRITERS
# =============================================================================
def write_kicad_pcb(out_path: Path, pads: List[Pad], tracks: List[Track], rects: List[SilkRect], texts: List[SilkText], holes: List[Tuple[float, float, float]]) -> None:
    def ky(y: float) -> float:
        return round(BOARD_H - y, 4)

    nets = sorted({p.net for p in pads} | {t.net for t in tracks})
    net_id = {n: idx + 1 for idx, n in enumerate(nets)}

    lines = [
        '(kicad_pcb (version 20240108) (generator "smshub_carrier_gen_v2_2")',
        '  (general (thickness 1.6))',
        '  (paper "A4")',
        '  (layers',
        '    (0 "F.Cu" signal)',
        '    (31 "B.Cu" signal)',
        '    (36 "B.SilkS" user "B.Silkscreen")',
        '    (37 "F.SilkS" user "F.Silkscreen")',
        '    (38 "B.Mask" user "B.Mask")',
        '    (39 "F.Mask" user "F.Mask")',
        '    (44 "Edge.Cuts" user)',
        '  )',
        '  (net 0 "")',
    ]
    for n in nets:
        lines.append(f'  (net {net_id[n]} "{n}")')

    r = CORNER_R
    w, h = BOARD_W, BOARD_H
    lines += [
        f'  (gr_line (start {r} 0) (end {w-r} 0) (layer "Edge.Cuts") (width 0.15))',
        f'  (gr_line (start {w} {r}) (end {w} {h-r}) (layer "Edge.Cuts") (width 0.15))',
        f'  (gr_line (start {w-r} {h}) (end {r} {h}) (layer "Edge.Cuts") (width 0.15))',
        f'  (gr_line (start 0 {h-r}) (end 0 {r}) (layer "Edge.Cuts") (width 0.15))',
    ]
    k_inv = 1.0 - math.sqrt(0.5)
    arcs = [
        ((0, r), (r * k_inv, r * k_inv), (r, 0)),
        ((w - r, 0), (w - r * k_inv, r * k_inv), (w, r)),
        ((w, h - r), (w - r * k_inv, h - r * k_inv), (w - r, h)),
        ((r, h), (r * k_inv, h - r * k_inv), (0, h - r)),
    ]
    for st, md, ed in arcs:
        lines.append(f'  (gr_arc (start {st[0]:.4f} {st[1]:.4f}) (mid {md[0]:.4f} {md[1]:.4f}) (end {ed[0]:.4f} {ed[1]:.4f}) (layer "Edge.Cuts") (width 0.15))')

    for rc in rects:
        lines.append(f'  (gr_rect (start {rc.x0:.3f} {ky(rc.y1):.3f}) (end {rc.x1:.3f} {ky(rc.y0):.3f}) (stroke (width 0.15) (type solid)) (fill none) (layer "F.SilkS"))')
    for tx in texts:
        lines.append(f'  (gr_text "{tx.text}" (at {tx.x:.3f} {ky(tx.y):.3f}) (layer "{tx.layer}") (effects (font (size {tx.size:.2f} {tx.size:.2f}) (thickness 0.18)) (justify left)))')

    for idx, (hx, hy, hd) in enumerate(holes, start=1):
        lines += [
            f'  (footprint "MountingHole_M3" (layer "F.Cu") (at {hx:.3f} {ky(hy):.3f})',
            f'    (fp_text reference "H{idx}" (at 0 -3.8) (layer "F.SilkS") (effects (font (size 1 1) (thickness 0.15))))',
            f'    (fp_circle (center 0 0) (end 3.0 0) (stroke (width 0.15) (type dashed)) (fill none) (layer "F.SilkS"))',
            f'    (pad "1" np_thru_hole circle (at 0 0) (size {hd:.2f} {hd:.2f}) (drill {hd:.2f}) (layers "*.Cu" "*.Mask"))',
            '  )',
        ]

    by_ref: dict[str, List[Pad]] = {}
    for p in pads:
        by_ref.setdefault(p.ref, []).append(p)

    for ref, plist in by_ref.items():
        p0 = plist[0]
        lines.append(f'  (footprint "Custom_{ref}" (layer "F.Cu") (at {p0.x:.4f} {ky(p0.y):.4f})')
        lines.append(f'    (fp_text reference "{ref}" (at 0 -2.4) (layer "F.SilkS") (effects (font (size 1.0 1.0) (thickness 0.15))))')
        for p in plist:
            dx = round(p.x - p0.x, 4)
            dy = round(ky(p.y) - ky(p0.y), 4)
            drill_str = f'(drill oval {p.slot_w:.2f} {p.drill_d:.2f})' if p.slot_w > 0 else f'(drill {p.drill_d:.2f})'
            lines.append(
                f'    (pad "{p.pin}" thru_hole {p.shape} (at {dx} {dy}) (size {p.pad_w:.2f} {p.pad_h:.2f}) {drill_str} (layers "*.Cu" "*.Mask") (net {net_id[p.net]} "{p.net}"))'
            )
        lines.append('  )')

    for tr in tracks:
        for i in range(len(tr.pts) - 1):
            x1, y1 = tr.pts[i]
            x2, y2 = tr.pts[i + 1]
            lines.append(
                f'  (segment (start {x1:.4f} {ky(y1):.4f}) (end {x2:.4f} {ky(y2):.4f}) (width {tr.width:.2f}) (layer "{tr.layer}") (net {net_id[tr.net]}))'
            )

    # Rounded B.Cu GND zone with island_removal_mode 0 (always remove islands!)
    pour_pts = rounded_rect_outline(POUR_INSET_MM, POUR_INSET_MM, BOARD_W - POUR_INSET_MM, BOARD_H - POUR_INSET_MM, CORNER_R - POUR_INSET_MM)[:-1]
    pts_s = " ".join(f"(xy {px:.3f} {ky(py):.3f})" for px, py in pour_pts)
    gnd_id = net_id["GND"]
    lines += [
        f'  (zone (net {gnd_id}) (net_name "GND") (layer "B.Cu") (hatch edge 0.5)',
        f'    (connect_pads (clearance {BCU_ANTIPAD_CLEARANCE_MM:.2f}))',
        '    (min_thickness 0.25)',
        f'    (fill yes (thermal_gap {BCU_ANTIPAD_CLEARANCE_MM:.2f}) (thermal_bridge_width 0.50) (island_removal_mode 0))',
        f'    (polygon (pts {pts_s}))',
        '  )',
        ')',
    ]
    out_path.write_text("\n".join(lines) + "\n", encoding="utf-8")


def gc(val_mm: float) -> int:
    return int(round(val_mm * 1_000_000))


def gerber_header(layer_func: str) -> List[str]:
    return [
        f"G04 SMS-Hub Dual ML307R Switchless Carrier v2.2 - {layer_func}*",
        "%FSLAX46Y46*%",
        "%MOMM*%",
        "G75*",
        "%LPD*%",
    ]


VECTOR_FONT = {
    'A': [[(0,0),(0,5),(2,7),(4,5),(4,0)], [(0,3),(4,3)]],
    'B': [[(0,0),(0,7),(3,7),(4,6),(4,4),(3,3.5),(4,3),(4,1),(3,0),(0,0)], [(0,3.5),(3,3.5)]],
    'C': [[(4,6),(3,7),(1,7),(0,6),(0,1),(1,0),(3,0),(4,1)]],
    'D': [[(0,0),(0,7),(2.5,7),(4,5.5),(4,1.5),(2.5,0),(0,0)]],
    'E': [[(4,7),(0,7),(0,0),(4,0)], [(0,3.5),(3,3.5)]],
    'F': [[(4,7),(0,7),(0,0)], [(0,3.5),(3,3.5)]],
    'G': [[(4,6),(3,7),(1,7),(0,6),(0,1),(1,0),(4,0),(4,3.5),(2,3.5)]],
    'H': [[(0,0),(0,7)], [(4,0),(4,7)], [(0,3.5),(4,3.5)]],
    'I': [[(1,7),(3,7)], [(2,7),(2,0)], [(1,0),(3,0)]],
    'J': [[(1,7),(4,7)], [(3,7),(3,1),(2,0),(1,0),(0,1)]],
    'K': [[(0,0),(0,7)], [(4,7),(0,3.5),(4,0)]],
    'L': [[(0,7),(0,0),(4,0)]],
    'M': [[(0,0),(0,7),(2,4),(4,7),(4,0)]],
    'N': [[(0,0),(0,7),(4,0),(4,7)]],
    'O': [[(1,0),(3,0),(4,1),(4,6),(3,7),(1,7),(0,6),(0,1),(1,0)]],
    'P': [[(0,0),(0,7),(3,7),(4,6),(4,4.5),(3,3.5),(0,3.5)]],
    'Q': [[(1,0),(3,0),(4,1),(4,6),(3,7),(1,7),(0,6),(0,1),(1,0)], [(2.5,2),(4,0)]],
    'R': [[(0,0),(0,7),(3,7),(4,6),(4,4.5),(3,3.5),(0,3.5)], [(2.5,3.5),(4,0)]],
    'S': [[(4,6),(3,7),(1,7),(0,6),(0,4.5),(1,3.5),(3,3.5),(4,2.5),(4,1),(3,0),(1,0),(0,1)]],
    'T': [[(0,7),(4,7)], [(2,7),(2,0)]],
    'U': [[(0,7),(0,1),(1,0),(3,0),(4,1),(4,7)]],
    'V': [[(0,7),(2,0),(4,7)]],
    'W': [[(0,7),(1,0),(2,4),(3,0),(4,7)]],
    'X': [[(0,7),(4,0)], [(0,0),(4,7)]],
    'Y': [[(0,7),(2,3.5),(4,7)], [(2.5-0.5,3.5),(2,0)]],
    'Z': [[(0,7),(4,7),(0,0),(4,0)]],
    '0': [[(1,0),(3,0),(4,1),(4,6),(3,7),(1,7),(0,6),(0,1),(1,0)]],
    '1': [[(1,5.5),(2,7),(2,0)], [(1,0),(3,0)]],
    '2': [[(0,5.5),(1,7),(3,7),(4,5.5),(4,4),(0,0),(4,0)]],
    '3': [[(0,6),(1,7),(3,7),(4,6),(4,4.5),(3,3.5),(2,3.5)], [(3,3.5),(4,2.5),(4,1),(3,0),(1,0),(0,1)]],
    '4': [[(3,0),(3,7),(0,2.5),(4,2.5)]],
    '5': [[(4,7),(0,7),(0,4),(3,4),(4,3),(4,1),(3,0),(1,0),(0,1)]],
    '6': [[(3,7),(1,7),(0,6),(0,1),(1,0),(3,0),(4,1),(4,3),(3,4),(0,4)]],
    '7': [[(0,7),(4,7),(1.5,0)]],
    '8': [[(1,3.5),(0,4.5),(0,6),(1,7),(3,7),(4,6),(4,4.5),(3,3.5),(1,3.5),(0,2.5),(0,1),(1,0),(3,0),(4,1),(4,2.5),(3,3.5)]],
    '9': [[(4,3.5),(1,3.5),(0,4.5),(0,6),(1,7),(3,7),(4,6),(4,1),(3,0),(1,0)]],
    '+': [[(2,1.5),(2,5.5)], [(0,3.5),(4,3.5)]],
    '-': [[(0.5,3.5),(3.5,3.5)]],
    '=': [[(0.5,4.8),(3.5,4.8)], [(0.5,2.2),(3.5,2.2)]],
    '/': [[(0.5,0),(3.5,7)]],
    '|': [[(2,0),(2,7)]],
    ':': [[(2,5),(2,5.4)], [(2,1.6),(2,2)]],
    '.': [[(2,0),(2,0.5)]],
    '(': [[(3,7),(1.5,5),(1.5,2),(3,0)]],
    ')': [[(1,7),(2.5,5),(2.5,2),(1,0)]],
    '<': [[(3.5,6),(0.5,3.5),(3.5,1)]],
    '>': [[(0.5,6),(3.5,3.5),(0.5,1)]],
    '^': [[(0.5,4),(2,7),(3.5,4)]],
}


def render_gerber_text(x: float, y: float, text: str, h_mm: float) -> List[str]:
    out = []
    scale = h_mm / 7.0
    cursor_x = x
    for ch in text.upper():
        if ch == ' ':
            cursor_x += 3.2 * scale
            continue
        strokes = VECTOR_FONT.get(ch, [])
        for st in strokes:
            x0 = cursor_x + st[0][0] * scale
            y0 = y + st[0][1] * scale
            out.append(f"X{gc(x0)}Y{gc(y0)}D02*")
            for px, py in st[1:]:
                out.append(f"X{gc(cursor_x + px * scale)}Y{gc(y + py * scale)}D01*")
        cursor_x += 5.4 * scale
    return out


def write_gerbers_and_zip(out_dir: Path, zip_path: Path, pads: List[Pad], tracks: List[Track], rects: List[SilkRect], texts: List[SilkText], holes: List[Tuple[float, float, float]], cleanup_flashes: List[Tuple[float, float, float]]) -> None:
    gerber_dir = out_dir / "gerber"
    gerber_dir.mkdir(parents=True, exist_ok=True)

    exp2 = BCU_ANTIPAD_CLEARANCE_MM * 2.0
    ap_defs: List[Tuple[int, str]] = []
    ap_map: dict[Tuple[str, float, float], int] = {}
    next_d = 10

    def get_ap(shape: str, w: float, h: float) -> int:
        nonlocal next_d
        key = (shape, round(w, 3), round(h, 3))
        if key in ap_map:
            return ap_map[key]
        code = next_d
        next_d += 1
        if shape == "circle":
            ap_defs.append((code, f"%ADD{code}C,{w:.3f}*%"))
        elif shape == "rect":
            ap_defs.append((code, f"%ADD{code}R,{w:.3f}X{h:.3f}*%"))
        elif shape == "oval":
            ap_defs.append((code, f"%ADD{code}O,{w:.3f}X{h:.3f}*%"))
        ap_map[key] = code
        return code

    for p in pads:
        get_ap(p.shape, p.pad_w, p.pad_h)
        get_ap(p.shape, p.pad_w + 0.12, p.pad_h + 0.12)
        get_ap(p.shape, p.pad_w + exp2, p.pad_h + exp2)
    for _, _, hd in holes:
        get_ap("circle", hd + 0.20, hd + 0.20)
        get_ap("circle", 6.20, 6.20)
    for tr in tracks:
        get_ap("circle", tr.width, tr.width)
        get_ap("circle", tr.width + exp2, tr.width + exp2)
    for _, _, cr in cleanup_flashes:
        get_ap("circle", cr, cr)
    d_edge = get_ap("circle", 0.15, 0.15)
    d_silk = get_ap("circle", 0.16, 0.16)

    ap_header = [defn for _, defn in ap_defs]

    # 1. Edge.Cuts (.GKO)
    gko = gerber_header("Board Outline") + [f"%ADD{d_edge}C,0.150*%", f"D{d_edge}*"]
    outline_pts = rounded_rect_outline(0.0, 0.0, BOARD_W, BOARD_H, CORNER_R)
    gko.append(f"X{gc(outline_pts[0][0])}Y{gc(outline_pts[0][1])}D02*")
    for ox, oy in outline_pts[1:]:
        gko.append(f"X{gc(ox)}Y{gc(oy)}D01*")
    gko.append("M02*")
    (gerber_dir / "smshub_carrier.GKO").write_text("\n".join(gko) + "\n", encoding="utf-8")

    # 2. Top Copper (.GTL)
    gtl = gerber_header("Top Copper F.Cu") + ap_header
    for tr in tracks:
        if tr.layer != "F.Cu":
            continue
        gtl.append(f"D{get_ap('circle', tr.width, tr.width)}*")
        gtl.append(f"X{gc(tr.pts[0][0])}Y{gc(tr.pts[0][1])}D02*")
        for px, py in tr.pts[1:]:
            gtl.append(f"X{gc(px)}Y{gc(py)}D01*")
    for p in pads:
        gtl.append(f"D{get_ap(p.shape, p.pad_w, p.pad_h)}*")
        gtl.append(f"X{gc(p.x)}Y{gc(p.y)}D03*")
    gtl.append("M02*")
    (gerber_dir / "smshub_carrier.GTL").write_text("\n".join(gtl) + "\n", encoding="utf-8")

    # 3. Bottom Copper (.GBL) with ROUNDED-CORNER GND pour (1.10mm inset everywhere) + zero floating islands!
    pour_pts = rounded_rect_outline(POUR_INSET_MM, POUR_INSET_MM, BOARD_W - POUR_INSET_MM, BOARD_H - POUR_INSET_MM, CORNER_R - POUR_INSET_MM)
    gbl = gerber_header("Bottom Copper B.Cu (Rounded GND Plane, 0 Islands)") + ap_header
    gbl += ["%LPD*%", "G36*"]
    gbl.append(f"X{gc(pour_pts[0][0])}Y{gc(pour_pts[0][1])}D02*")
    for px, py in pour_pts[1:]:
        gbl.append(f"X{gc(px)}Y{gc(py)}D01*")
    gbl += ["G37*", "%LPC*%"]

    for hx, hy, _ in holes:
        gbl.append(f"D{get_ap('circle', 6.20, 6.20)}*")
        gbl.append(f"X{gc(hx)}Y{gc(hy)}D03*")
    for tr in tracks:
        if tr.layer == "B.Cu" and tr.net != "GND":
            gbl.append(f"D{get_ap('circle', tr.width + exp2, tr.width + exp2)}*")
            gbl.append(f"X{gc(tr.pts[0][0])}Y{gc(tr.pts[0][1])}D02*")
            for px, py in tr.pts[1:]:
                gbl.append(f"X{gc(px)}Y{gc(py)}D01*")
    for p in pads:
        gbl.append(f"D{get_ap(p.shape, p.pad_w + exp2, p.pad_h + exp2)}*")
        gbl.append(f"X{gc(p.x)}Y{gc(p.y)}D03*")
    for cx, cy, cr in cleanup_flashes:
        gbl.append(f"D{get_ap('circle', cr, cr)}*")
        gbl.append(f"X{gc(cx)}Y{gc(cy)}D03*")

    gbl.append("%LPD*%")
    for tr in tracks:
        if tr.layer != "B.Cu":
            continue
        gbl.append(f"D{get_ap('circle', tr.width, tr.width)}*")
        gbl.append(f"X{gc(tr.pts[0][0])}Y{gc(tr.pts[0][1])}D02*")
        for px, py in tr.pts[1:]:
            gbl.append(f"X{gc(px)}Y{gc(py)}D01*")
    for p in pads:
        gbl.append(f"D{get_ap(p.shape, p.pad_w, p.pad_h)}*")
        gbl.append(f"X{gc(p.x)}Y{gc(p.y)}D03*")
    gbl.append("M02*")
    (gerber_dir / "smshub_carrier.GBL").write_text("\n".join(gbl) + "\n", encoding="utf-8")

    # 4. Top & Bottom Solder Mask (.GTS, .GBS)
    for ext, name in [("GTS", "Top Solder Mask"), ("GBS", "Bottom Solder Mask")]:
        gm = gerber_header(name) + ap_header
        for p in pads:
            gm.append(f"D{get_ap(p.shape, p.pad_w + 0.12, p.pad_h + 0.12)}*")
            gm.append(f"X{gc(p.x)}Y{gc(p.y)}D03*")
        for hx, hy, hd in holes:
            gm.append(f"D{get_ap('circle', hd + 0.20, hd + 0.20)}*")
            gm.append(f"X{gc(hx)}Y{gc(hy)}D03*")
        gm.append("M02*")
        (gerber_dir / f"smshub_carrier.{ext}").write_text("\n".join(gm) + "\n", encoding="utf-8")

    # 5. Top & Bottom Silkscreen (.GTO, .GBO)
    gto = gerber_header("Top Silkscreen") + [f"%ADD{d_silk}C,0.160*%", f"D{d_silk}*"]
    for rc in rects:
        gto += [
            f"X{gc(rc.x0)}Y{gc(rc.y0)}D02*",
            f"X{gc(rc.x1)}Y{gc(rc.y0)}D01*",
            f"X{gc(rc.x1)}Y{gc(rc.y1)}D01*",
            f"X{gc(rc.x0)}Y{gc(rc.y1)}D01*",
            f"X{gc(rc.x0)}Y{gc(rc.y0)}D01*",
        ]
    for cx, cy in [(11.75, 30.50), (80.25, 30.50)]:
        pts = [(cx + 4.1 * math.cos(math.radians(a)), cy + 4.1 * math.sin(math.radians(a))) for a in range(0, 361, 15)]
        gto.append(f"X{gc(pts[0][0])}Y{gc(pts[0][1])}D02*")
        for px, py in pts[1:]:
            gto.append(f"X{gc(px)}Y{gc(py)}D01*")
    for kx, ky in [(30.7, 5.50), (44.7, 36.20)]:
        gto.append(f"X{gc(kx)}Y{gc(ky - 1.5)}D02*")
        gto.append(f"X{gc(kx)}Y{gc(ky + 1.5)}D01*")
    for tx in texts:
        if tx.layer == "F.SilkS":
            gto += render_gerber_text(tx.x, tx.y, tx.text, tx.size)
    gto.append("M02*")
    (gerber_dir / "smshub_carrier.GTO").write_text("\n".join(gto) + "\n", encoding="utf-8")

    gbo = gerber_header("Bottom Silkscreen") + [f"%ADD{d_silk}C,0.160*%", f"D{d_silk}*"]
    gbo.append("M02*")
    (gerber_dir / "smshub_carrier.GBO").write_text("\n".join(gbo) + "\n", encoding="utf-8")

    # 6. Excellon Metric Drill + Plated Slots (.DRL)
    tools: dict[float, int] = {}
    for p in pads:
        d = round(p.drill_d, 2)
        if d not in tools:
            tools[d] = len(tools) + 1
    for _, _, hd in holes:
        d = round(hd, 2)
        if d not in tools:
            tools[d] = len(tools) + 1

    drl = ["M48", "; SMS-Hub Dual ML307R Switchless Carrier v2.2 Drill File", "METRIC,TZ"]
    for d, tnum in sorted(tools.items(), key=lambda kv: kv[1]):
        drl.append(f"T{tnum:02d}C{d:.2f}")
    drl += ["%", "G90", "G05"]

    for d, tnum in sorted(tools.items(), key=lambda kv: kv[1]):
        drl.append(f"T{tnum:02d}")
        for p in pads:
            if round(p.drill_d, 2) != d:
                continue
            if p.slot_w > 0:
                half_run = max(0.05, (p.slot_w - p.drill_d) / 2.0)
                drl.append(f"X{p.x - half_run:.3f}Y{p.y:.3f}G85X{p.x + half_run:.3f}Y{p.y:.3f}")
            else:
                drl.append(f"X{p.x:.3f}Y{p.y:.3f}")
        for hx, hy, hd in holes:
            if round(hd, 2) == d:
                drl.append(f"X{hx:.3f}Y{hy:.3f}")
    drl.append("M30")
    (gerber_dir / "smshub_carrier.DRL").write_text("\n".join(drl) + "\n", encoding="utf-8")

    with zipfile.ZipFile(zip_path, "w", zipfile.ZIP_DEFLATED) as zf:
        for f in sorted(gerber_dir.iterdir()):
            zf.write(f, arcname=f.name)


def write_1to1_pdf(pdf_path: Path, pads: List[Pad], rects: List[SilkRect], texts: List[SilkText], holes: List[Tuple[float, float, float]]) -> None:
    PT_PER_MM = 72.0 / 25.4
    PAGE_W = 210.0 * PT_PER_MM
    PAGE_H = 297.0 * PT_PER_MM
    ox = (210.0 - BOARD_W) / 2.0
    oy = 115.0

    def px(xmm: float) -> float:
        return (ox + xmm) * PT_PER_MM

    def py(ymm: float) -> float:
        return (oy + ymm) * PT_PER_MM

    def pdf_esc(s: str) -> str:
        return s.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)")

    cmd: List[str] = ["0.5 w", "0 0 0 RG", "0 0 0 rg"]

    header_lines = [
        (22.0, 270.0, 12.0, "SMS-Hub Dual ML307R Switchless Carrier v2.2 - 1:1 Footprint Check Sheet (A4)"),
        (22.0, 261.0, 9.2,  "IMPORTANT: Print at '100% / Actual Size' (DO NOT choose 'Fit to Page' or 'Shrink')!"),
        (22.0, 254.0, 9.2,  "1) Measure the 100.0 mm calibration ruler below with a steel ruler (must be exact 100.0 mm)."),
        (22.0, 247.0, 9.2,  "2) Place ShenXin ESP32-C3 SuperMini (USB-C South, sticker down) onto U1: check 5V, GND, IO1, IO3..IO10."),
        (22.0, 240.0, 9.2,  "3) Place XiaoLanJing ML307R (SIM up, Shield down, 4G Ant North) onto M1/M2: check VIN, GND, TXD, RXD, EN."),
    ]
    for tx_mm, ty_mm, fsz, txt in header_lines:
        cmd.append(f"BT /F1 {fsz:.1f} Tf {tx_mm*PT_PER_MM:.2f} {ty_mm*PT_PER_MM:.2f} Td ({pdf_esc(txt)}) Tj ET")

    ry = 221.0
    cmd.append("0.9 w")
    cmd.append(f"{55*PT_PER_MM:.2f} {ry*PT_PER_MM:.2f} m {155*PT_PER_MM:.2f} {ry*PT_PER_MM:.2f} l S")
    for mm in range(0, 101, 5):
        tick_h = 4.0 if mm % 10 == 0 else 2.2
        xpt = (55.0 + mm) * PT_PER_MM
        cmd.append(f"{xpt:.2f} {ry*PT_PER_MM:.2f} m {xpt:.2f} {(ry+tick_h)*PT_PER_MM:.2f} l S")
        if mm % 10 == 0:
            cmd.append(f"BT /F1 7.5 Tf {(54.0+mm)*PT_PER_MM:.2f} {(ry-3.8)*PT_PER_MM:.2f} Td ({mm}) Tj ET")
    cmd.append(f"BT /F1 8.8 Tf {55*PT_PER_MM:.2f} {(ry+6.0)*PT_PER_MM:.2f} Td (100.0 mm Calibration Ruler [Verify 0..100mm = 10.0cm before checking footprints]) Tj ET")

    cmd.append("1.0 w")
    bpts = rounded_rect_outline(0.0, 0.0, BOARD_W, BOARD_H, CORNER_R)
    cmd.append(f"{px(bpts[0][0]):.2f} {py(bpts[0][1]):.2f} m")
    for bx, by in bpts[1:]:
        cmd.append(f"{px(bx):.2f} {py(by):.2f} l")
    cmd.append("S")

    cmd.append("0.45 w")
    for rc in rects:
        cmd.append(f"{px(rc.x0):.2f} {py(rc.y0):.2f} {(rc.x1-rc.x0)*PT_PER_MM:.2f} {(rc.y1-rc.y0)*PT_PER_MM:.2f} re S")

    for hx, hy, hd in holes:
        r = (hd / 2.0) * PT_PER_MM
        cx, cy = px(hx), py(hy)
        cmd.append(f"{cx-r:.2f} {cy:.2f} m {cx+r:.2f} {cy:.2f} l {cx:.2f} {cy-r:.2f} m {cx:.2f} {cy+r:.2f} l S")
        cmd.append(f"{cx-r:.2f} {cy-r:.2f} {2*r:.2f} {2*r:.2f} re S")

    for p in pads:
        pw = p.pad_w * PT_PER_MM
        ph = p.pad_h * PT_PER_MM
        cx, cy = px(p.x), py(p.y)
        cmd.append(f"{cx - pw/2:.2f} {cy - ph/2:.2f} {pw:.2f} {ph:.2f} re S")
        cr = (p.drill_d / 2.0) * PT_PER_MM
        cmd.append(f"{cx - cr:.2f} {cy:.2f} m {cx + cr:.2f} {cy:.2f} l {cx:.2f} {cy - cr:.2f} m {cx:.2f} {cy + cr:.2f} l S")

    for tx in texts:
        cmd.append(f"BT /F1 {max(5.5, tx.size*2.3):.1f} Tf {px(tx.x):.2f} {py(tx.y):.2f} Td ({pdf_esc(tx.text)}) Tj ET")

    cmd.append(f"BT /F1 9.0 Tf {px(1.5):.2f} {py(-8.0):.2f} Td (Board: {BOARD_W:.1f} x {BOARD_H:.1f} mm | U1 Pitch: 15.24 mm | M1/M2 Pitch: 21.34 mm | JP1 Pitch: 2.54 mm) Tj ET")

    stream_bytes = ("\n".join(cmd) + "\n").encode("latin-1", errors="replace")

    objs: List[bytes] = []
    objs.append(b"1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")
    objs.append(b"2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n")
    objs.append(f"3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 {PAGE_W:.2f} {PAGE_H:.2f}] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >> endobj\n".encode("ascii"))
    objs.append(b"4 0 obj << /Type /Font /Subtype /Type1 /BaseFont /Courier-Bold >> endobj\n")
    objs.append(f"5 0 obj << /Length {len(stream_bytes)} >> stream\n".encode("ascii") + stream_bytes + b"endstream endobj\n")

    pdf = bytearray(b"%PDF-1.4\n")
    offsets = [0]
    for ob in objs:
        offsets.append(len(pdf))
        pdf.extend(ob)
    xref_pos = len(pdf)
    pdf.extend(f"xref\n0 {len(offsets)}\n0000000000 65535 f \n".encode("ascii"))
    for off in offsets[1:]:
        pdf.extend(f"{off:010d} 00000 n \n".encode("ascii"))
    pdf.extend(f"trailer << /Size {len(offsets)} /Root 1 0 R >>\nstartxref\n{xref_pos}\n%%EOF\n".encode("ascii"))
    pdf_path.write_bytes(bytes(pdf))


def write_svg_preview(svg_path: Path, pads: List[Pad], tracks: List[Track], rects: List[SilkRect], texts: List[SilkText], holes: List[Tuple[float, float, float]], min_clr: float) -> None:
    scale = 11.5
    pad_margin = 30.0
    W = BOARD_W * scale + 2 * pad_margin
    H = BOARD_H * scale + 2 * pad_margin

    def sx(x: float) -> float:
        return pad_margin + x * scale

    def sy(y: float) -> float:
        return pad_margin + (BOARD_H - y) * scale

    r_pour = (CORNER_R - POUR_INSET_MM) * scale
    svg = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{W:.0f}" height="{H:.0f}" viewBox="0 0 {W:.1f} {H:.1f}">',
        '<rect width="100%" height="100%" fill="#0f172a"/>',
        f'<rect x="{sx(0):.1f}" y="{sy(BOARD_H):.1f}" width="{BOARD_W*scale:.1f}" height="{BOARD_H*scale:.1f}" rx="{CORNER_R*scale:.1f}" fill="#14532d" stroke="#facc15" stroke-width="2.2"/>',
        f'<rect x="{sx(POUR_INSET_MM):.1f}" y="{sy(BOARD_H-POUR_INSET_MM):.1f}" width="{(BOARD_W-2*POUR_INSET_MM)*scale:.1f}" height="{(BOARD_H-2*POUR_INSET_MM)*scale:.1f}" rx="{r_pour:.1f}" fill="#166534" fill-opacity="0.55" stroke="#22c55e" stroke-dasharray="5,4" stroke-width="1.2"/>',
    ]

    for layer_order in ["B.Cu", "F.Cu"]:
        for tr in tracks:
            if tr.layer != layer_order:
                continue
            if tr.net == "GND":
                color, opacity = "#4ade80", "0.88"
            elif tr.layer == "B.Cu":
                color, opacity = "#38bdf8", "0.85"
            else:
                is_pwr = tr.net in ("EXT_5V_IN", "MODEM_5V", "USB_5V", "USB_5V_D")
                color, opacity = ("#f97316" if is_pwr else "#ef4444"), "0.95"
            pts_str = " ".join(f"{sx(x):.1f},{sy(y):.1f}" for x, y in tr.pts)
            svg.append(f'<polyline points="{pts_str}" fill="none" stroke="{color}" stroke-opacity="{opacity}" stroke-width="{tr.width*scale:.1f}" stroke-linecap="round" stroke-linejoin="round"/>')

    for rc in rects:
        svg.append(
            f'<rect x="{sx(rc.x0):.1f}" y="{sy(rc.y1):.1f}" width="{(rc.x1-rc.x0)*scale:.1f}" height="{(rc.y1-rc.y0)*scale:.1f}" fill="none" stroke="#f8fafc" stroke-width="1.5" stroke-opacity="0.88"/>'
        )
    for cx, cy in [(11.75, 30.50), (80.25, 30.50)]:
        svg.append(f'<circle cx="{sx(cx):.1f}" cy="{sy(cy):.1f}" r="{4.1*scale:.1f}" fill="none" stroke="#f8fafc" stroke-width="1.3" stroke-opacity="0.8"/>')

    for hx, hy, hd in holes:
        svg.append(f'<circle cx="{sx(hx):.1f}" cy="{sy(hy):.1f}" r="{3.0*scale:.1f}" fill="none" stroke="#cbd5e1" stroke-dasharray="4,3" stroke-width="1.2"/>')
        svg.append(f'<circle cx="{sx(hx):.1f}" cy="{sy(hy):.1f}" r="{(hd/2)*scale:.1f}" fill="#0f172a" stroke="#e2e8f0" stroke-width="2"/>')

    for p in pads:
        pw, ph = p.pad_w * scale, p.pad_h * scale
        is_pwr = p.net in ("EXT_5V_IN", "MODEM_5V", "USB_5V", "USB_5V_D")
        pad_fill = "#94a3b8" if p.net.startswith("NC_") else ("#4ade80" if p.net == "GND" else ("#fb923c" if is_pwr else "#fbbf24"))
        rx = 2.0 if p.shape == "rect" else ph / 2.0
        svg.append(f'<rect x="{sx(p.x)-pw/2:.1f}" y="{sy(p.y)-ph/2:.1f}" width="{pw:.1f}" height="{ph:.1f}" rx="{rx:.1f}" fill="{pad_fill}" stroke="#78350f" stroke-width="0.8"/>')
        dw = (p.slot_w if p.slot_w > 0 else p.drill_d) * scale
        dh = p.drill_d * scale
        svg.append(f'<rect x="{sx(p.x)-dw/2:.1f}" y="{sy(p.y)-dh/2:.1f}" width="{dw:.1f}" height="{dh:.1f}" rx="{dh/2:.1f}" fill="#0f172a"/>')

    for tx in texts:
        svg.append(
            f'<text x="{sx(tx.x):.1f}" y="{sy(tx.y):.1f}" fill="#ffffff" font-family="Consolas, monospace" font-weight="bold" font-size="{tx.size*scale*0.90:.1f}">{tx.text.replace("&","&amp;").replace("<","&lt;").replace(">","&gt;")}</text>'
        )

    svg.append(f'<text x="{pad_margin:.0f}" y="{H-8:.0f}" fill="#cbd5e1" font-family="Consolas, monospace" font-size="12.0">v2.2 Switchless | {BOARD_W:.0f}x{BOARD_H:.0f}mm | DRC&gt;={DRC_MIN_CLEARANCE_MM:.3f}mm (Actual={min_clr:.3f}mm, Edge={POUR_INSET_MM:.2f}mm, 0 Islands) | IO1=5V-Sense</text>')
    svg.append("</svg>")
    svg_path.write_text("\n".join(svg) + "\n", encoding="utf-8")


def main():
    out_dir = Path(__file__).resolve().parent
    pads, tracks, rects, texts, holes = build_design()
    min_clr, cleanup_flashes = run_drc_and_continuity(pads, tracks, holes)
    write_kicad_pcb(out_dir / "smshub_dual_ml307r_carrier.kicad_pcb", pads, tracks, rects, texts, holes)
    write_gerbers_and_zip(out_dir, out_dir / "gerber_jlcpcb.zip", pads, tracks, rects, texts, holes, cleanup_flashes)
    write_1to1_pdf(out_dir / "pcb_1to1_check_A4.pdf", pads, rects, texts, holes)
    write_svg_preview(out_dir / "pcb_layout_preview.svg", pads, tracks, rects, texts, holes, min_clr)
    print(f"Generated v2.2 KiCad PCB, JLCPCB Gerber ZIP, 1:1 A4 PDF, and SVG preview in {out_dir}")


if __name__ == "__main__":
    main()
