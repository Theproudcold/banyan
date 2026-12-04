package host

const (
	DefaultWindowWidth  = 1160
	DefaultWindowHeight = 760
	MinWindowWidth      = 900
	MinWindowHeight     = 620
)

type WindowBounds struct {
	X         int  `json:"x"`
	Y         int  `json:"y"`
	Width     int  `json:"width"`
	Height    int  `json:"height"`
	Maximized bool `json:"maximized"`
}

type WorkArea struct {
	X, Y, Width, Height int
}

// ClampWindowBounds 接收按主屏优先排列的工作区，保留单屏内可见的窗口。
func ClampWindowBounds(saved WindowBounds, areas []WorkArea) WindowBounds {
	bounds := saved
	hasPosition := saved.Width > 0 && saved.Height > 0
	if saved.Width <= 0 {
		bounds.Width = DefaultWindowWidth
	}
	if saved.Height <= 0 {
		bounds.Height = DefaultWindowHeight
	}
	bounds.Width = max(bounds.Width, MinWindowWidth)
	bounds.Height = max(bounds.Height, MinWindowHeight)
	var primary WorkArea
	for _, area := range areas {
		if area.Width <= 0 || area.Height <= 0 {
			continue
		}
		if primary.Width == 0 {
			primary = area
		}
		if hasPosition && fitsAxis(bounds.X, bounds.Width, area.X, area.Width) &&
			fitsAxis(bounds.Y, bounds.Height, area.Y, area.Height) {
			return bounds
		}
	}
	if primary.Width == 0 {
		return bounds
	}
	bounds.Width = max(MinWindowWidth, min(bounds.Width, primary.Width))
	bounds.Height = max(MinWindowHeight, min(bounds.Height, primary.Height))
	// 工作区比最小尺寸小时，保留左上角和尽可能多的标题栏与内容。
	bounds.X = primary.X + max(0, (primary.Width-bounds.Width)/2)
	bounds.Y = primary.Y + max(0, (primary.Height-bounds.Height)/2)
	return bounds
}

func fitsAxis(start, size, areaStart, areaSize int) bool {
	return size <= areaSize && start >= areaStart && uint(start)-uint(areaStart) <= uint(areaSize-size)
}
