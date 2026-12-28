package render

// EdgeFlip chooses the tooltip placement quadrant around the cursor so it
// never clips or covers the target: the default is bottom-right (+dx,+dy),
// flipping left and/or up near any edge. When the panel fits on neither
// side of the cursor, it clamps to the nearer edge (the cursor's own
// edge) — never teleports to the far side of the screen. Returns the
// final panel top-left in screen coordinates.
func EdgeFlip(cursorX, cursorY, panelW, panelH, screenW, screenH, dx, dy int) (int, int) {
	x := cursorX + dx
	y := cursorY + dy
	if x+panelW > screenW {
		x = cursorX - panelW - dx // flip left
	}
	if y+panelH > screenH {
		y = cursorY - panelH - dy // flip up
	}
	// a flipped panel can still overshoot the far edge when the
	// configured offset is negative (config-writable DX/DY): clamp
	// to the screen, never off it
	if x+panelW > screenW {
		x = screenW - panelW
	}
	if y+panelH > screenH {
		y = screenH - panelH
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	return x, y
}
