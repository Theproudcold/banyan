package ui

import native "github.com/egoist/mygo/ui"

func lineIcon(shapes string) *native.SVG {
	return native.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="#000" stroke-width="1.35" stroke-linecap="round" stroke-linejoin="round">` + shapes + `</svg>`))
}

var (
	iconNetwork  = lineIcon(`<rect x="5.5" y="1.5" width="5" height="4" rx="1"/><rect x="1" y="10.5" width="5" height="4" rx="1"/><rect x="10" y="10.5" width="5" height="4" rx="1"/><path d="M8 5.5V8m-4.5 2.5V8h9v2.5"/>`)
	iconDevice   = lineIcon(`<rect x="2" y="2" width="12" height="5" rx="1.5"/><rect x="2" y="9" width="12" height="5" rx="1.5"/><path d="M4.5 4.5h.1m-.1 7h.1"/>`)
	iconTask     = lineIcon(`<rect x="3" y="2.5" width="10" height="12" rx="1.5"/><path d="M5.5 6h5m-5 3h5m-5 3h3"/>`)
	iconPlugin   = lineIcon(`<path d="M6 1.5v3m4-3v3M4 5h8v2a4 4 0 0 1-8 0V5zm4 6v3.5"/>`)
	iconSettings = lineIcon(`<path d="M2 4h12M2 8h12M2 12h12"/><path d="M5 2v4m5 0v4m-4 0v4" stroke-width="2.2"/>`)
	iconPlus     = lineIcon(`<path d="M8 3v10M3 8h10"/>`)
	iconCopy     = lineIcon(`<rect x="5" y="5" width="9" height="9" rx="1.5"/><path d="M11 2H3.5A1.5 1.5 0 0 0 2 3.5V11"/>`)
	iconCheck    = lineIcon(`<path d="m3 8 3.2 3.2L13 4.5"/>`)
	iconRefresh  = lineIcon(`<path d="M13 6a5.3 5.3 0 1 0 .2 3.6M13 2.5V6H9.5"/>`)
	iconPause    = lineIcon(`<path d="M6 3.5v9m4-9v9" stroke-width="2"/>`)
	iconPlay     = lineIcon(`<path d="m5 3 8 5-8 5z"/>`)
	iconMore     = lineIcon(`<path d="M3.5 8h.1m4.4 0h.1m4.4 0h.1" stroke-width="2"/>`)
	iconTerminal = lineIcon(`<rect x="1.5" y="3" width="13" height="10" rx="1.5"/><path d="m4 6 2 2-2 2m4 0h3"/>`)
	iconPipeline = lineIcon(`<rect x="2" y="2" width="4" height="4" rx=".7"/><rect x="10" y="10" width="4" height="4" rx=".7"/><path d="M4 6v6h6"/>`)
	iconCodex    = lineIcon(`<path d="m5 4-3 4 3 4m6-8 3 4-3 4m-2-9-2 10"/>`)
	iconOrbit    = lineIcon(`<circle cx="8" cy="8" r="2"/><ellipse cx="8" cy="8" rx="7" ry="3.8" transform="rotate(-35 8 8)"/>`)
	iconSparkle  = lineIcon(`<path d="M8 1.5c.8 3.7 2.8 5.7 6.5 6.5-3.7.8-5.7 2.8-6.5 6.5C7.2 10.8 5.2 8.8 1.5 8 5.2 7.2 7.2 5.2 8 1.5Z"/>`)
	iconCursor   = lineIcon(`<path d="m3 2 10 7-4.5.7L6.5 14Z"/>`)
	iconDesktop  = lineIcon(`<rect x="1.5" y="2.5" width="13" height="9" rx="1.5"/><path d="M8 11.5v2m-3 0h6"/>`)
	iconWarning  = lineIcon(`<path d="m7 2.7-5.3 9.4a1 1 0 0 0 .9 1.4h10.8a1 1 0 0 0 .9-1.4L9 2.7a1.15 1.15 0 0 0-2 0zM8 6v3m0 2h.1"/>`)
	iconSearch   = lineIcon(`<circle cx="7" cy="7" r="4"/><path d="m10 10 3.5 3.5"/>`)
	iconFolder   = lineIcon(`<path d="M2 12.5v-9h4l1.5 2H14v7z"/>`)
	iconHost     = lineIcon(`<rect x="5.5" y="2" width="5" height="4" rx="1"/><path d="M8 6v3m-4 2V9h8v2"/><rect x="2" y="11" width="4" height="3" rx="1"/><rect x="10" y="11" width="4" height="3" rx="1"/>`)
	iconWorker   = lineIcon(`<rect x="4" y="4" width="8" height="8" rx="1.5"/><path d="M6 2v2m4-2v2m-4 8v2m4-2v2M2 6h2m-2 4h2m8-4h2m-2 4h2"/>`)
	iconControl  = lineIcon(`<path d="M3 4h1.5m3 0H13M3 8h5.5m3 0H13M3 12h1.5m3 0H13"/><circle cx="6" cy="4" r="1.5"/><circle cx="10" cy="8" r="1.5"/><circle cx="6" cy="12" r="1.5"/>`)
	iconArrow    = lineIcon(`<path d="M2.5 8h10m-4-4 4 4-4 4"/>`)
	iconSun      = lineIcon(`<circle cx="8" cy="8" r="3"/><path d="M8 1.5V3m0 10v1.5M1.5 8H3m10 0h1.5M3.4 3.4l1 1m7.2 7.2 1 1m0-9.2-1 1m-7.2 7.2-1 1"/>`)
	iconMoon     = lineIcon(`<path d="M13.6 10.3A6 6 0 0 1 5.7 2.4a6 6 0 1 0 7.9 7.9Z"/>`)
)
