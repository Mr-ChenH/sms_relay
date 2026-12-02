"""Full 3D Enclosure + Populated Carrier Board Assembly (closed & exploded views)."""

import build123d as bd
from cadgen import model

from base_shell import base_shell
from carrier_board import carrier_board
from lid_shell import lid_shell


@model
def enclosure_assembly():
    base = base_shell().shape
    base.label = "base_shell"

    board = carrier_board().shape
    board.label = "populated_carrier_board"

    lid = lid_shell().shape
    lid.label = "lid_shell"

    return bd.Compound(children=[base, board, lid], label="smshub_v22_enclosure_assembly")


@model
def enclosure_exploded():
    """Exploded inspection assembly clearly revealing internal standoffs, populated board, and lid ports."""
    base = base_shell().shape
    base.label = "base_shell"

    board = bd.Pos(0, 0, 18.0) * carrier_board().shape
    board.label = "populated_carrier_board"

    lid = bd.Pos(0, 0, 42.0) * lid_shell().shape
    lid.label = "lid_shell"

    return bd.Compound(children=[base, board, lid], label="smshub_v22_enclosure_exploded")


if __name__ == "__main__":
    enclosure_assembly()
    enclosure_exploded()
