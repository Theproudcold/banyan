package main

import (
	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"github.com/egoist/mygo"
)

func windowWorkAreas() []host.WorkArea {
	displays := mygo.Screen.Displays() // 主屏排在首位。
	areas := make([]host.WorkArea, 0, len(displays))
	for _, display := range displays {
		area := display.WorkArea
		if area.Width > 0 && area.Height > 0 {
			areas = append(areas, host.WorkArea{X: area.X, Y: area.Y, Width: area.Width, Height: area.Height})
		}
	}
	return areas
}

// trackWindow 在主线程记录普通窗口的边界，最大化或最小化时保留这些边界。
func trackWindow(window *mygo.Window, store *state.AppStore, bounds host.WindowBounds) func() {
	remember := func() {
		if !window.IsVisible() || window.IsMinimized() || window.IsFullScreen() {
			return
		}
		bounds.Maximized = window.IsMaximized()
		if !bounds.Maximized {
			r := window.Bounds()
			if r.Width > 0 && r.Height > 0 {
				bounds = host.WindowBounds{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
			}
		}
	}
	fitVisible := func() {
		if !window.IsVisible() || window.IsMinimized() || window.IsFullScreen() || window.IsMaximized() {
			return
		}
		remember()
		if fitted := host.ClampWindowBounds(bounds, windowWorkAreas()); fitted != bounds {
			bounds = fitted
			window.SetBounds(mygo.Rectangle{X: fitted.X, Y: fitted.Y, Width: fitted.Width, Height: fitted.Height})
		}
	}
	save := func() {
		remember()
		store.SetWindowBounds(host.ClampWindowBounds(bounds, windowWorkAreas()))
	}
	window.OnMove(remember)
	window.OnResize(remember)
	window.OnMaximize(remember)
	window.OnUnmaximize(fitVisible)
	window.OnMinimize(func() {
		save()
		store.SetWindowVisible(false)
	})
	window.OnRestore(func() {
		fitVisible()
		store.SetWindowVisible(window.IsVisible())
	})
	window.OnShow(func() {
		fitVisible()
		store.SetWindowVisible(!window.IsMinimized())
	})
	window.OnHide(func() {
		save()
		store.SetWindowVisible(false)
	})
	off := mygo.Screen.OnDisplaysChanged(fitVisible)
	window.OnClosed(off)
	return save
}
