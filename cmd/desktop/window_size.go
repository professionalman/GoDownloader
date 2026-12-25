package main

const (
	defaultWindowWidth  = 1200
	defaultWindowHeight = 800
)

// windowSize returns the size of a new main window: the usual one, or less on a screen that has less room, so that the
// title bar with its buttons is always reachable. workWidth and workHeight are the room on the screen without the
// taskbar in the units of the window size; zero means that they are not known.
func windowSize(workWidth, workHeight int) (int, int) {
	width, height := defaultWindowWidth, defaultWindowHeight
	if workWidth > 0 {
		width = min(width, workWidth)
	}
	if workHeight > 0 {
		height = min(height, workHeight)
	}
	return width, height
}
