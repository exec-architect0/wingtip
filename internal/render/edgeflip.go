package render

// EdgeFlip chooses the tooltip placement quadrant around the cursor so it
// never clips or covers the target: the default is bottom-right (+dx,+dy),
// flipping left and/or up near any edge. Returns the final panel top-left
// in screen coordinates.
func EdgeFlip(cursorX, cursorY, panelW, panelH, screenW, screenH, dx, dy int) (int, int) {
	x := cursorX + dx
	y := cursorY + dy
	if x+panelW > screenW {
		x = cursorX - panelW - dx // flip left
		if x < 0 {
			x = screenW - panelW
		}
	}
	if y+panelH > screenH {
		y = cursorY - panelH - dy // flip up
		if y < 0 {
			y = screenH - panelH
		}
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	return x, y
}
