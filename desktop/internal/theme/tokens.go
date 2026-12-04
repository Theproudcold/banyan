package theme

import native "github.com/egoist/mygo/ui"

// Values mirror assets/brand/design-tokens.json.
const (
	PageHex = "#F8F7F2"
	Body    = 15
	Small   = 14
	Leading = 1.50
	Sans    = "Microsoft YaHei UI"
	Mono    = "Cascadia Mono"

	Space1     = 4
	Space2     = 8
	Space3     = 12
	Space4     = 16
	Gap        = 20
	Card       = 12
	Control    = 7
	Code       = 8
	Badge      = 20
	Meter      = 6
	ContentMax = 1460
)

var (
	Page         = native.Hex(PageHex)
	Surface      = native.Hex("#FFFFFF")
	Inset        = native.Hex("#F1EFE6")
	Raised       = native.Hex("#E9E6DA")
	Line         = native.Hex("#DDD9CB")
	BorderHover  = native.Hex("#C6C1B0")
	SurfaceHover = native.Hex("#FAF9F5")
	SidebarBg    = native.Hex("#F3F1E8")
	ControlLine  = native.Hex("#7D8373")
	Ink          = native.Hex("#1C241E")
	Muted        = native.Hex("#5C695F")
	Forest       = native.Hex("#1F6B48")
	ForestHover  = native.Hex("#175538")
	Leaf         = native.Hex("#3A9D6B")
	Sage         = native.Hex("#8FD1AE")
	SageTint     = native.Hex("#E3F2EA")
	Trunk        = native.Hex("#184E36")
	Amber        = native.Hex("#9A5B13")
	AmberSurface = native.Hex("#FDF3E3")
	Red          = native.Hex("#B83B2A")
	RedSurface   = native.Hex("#FCECE9")
	RedLine      = native.Hex("#E5B4AC")
	Shadow       = native.Color{R: 28, G: 36, B: 30, A: 10}
)

func Native() *native.Theme {
	t := native.LightTheme()
	t.Background, t.Surface, t.SurfaceHover, t.SurfacePressed = Page, Inset, SurfaceHover, Raised
	t.Border, t.Text, t.TextMuted = Line, Ink, Muted
	t.Accent, t.AccentHover, t.AccentPressed, t.AccentText = Forest, ForestHover, Trunk, Surface
	t.InactiveAccent, t.Focus, t.Selection = Forest, Forest, Sage
	t.Danger, t.Warning, t.Success = Red, Amber, Forest
	t.Inverse, t.InverseText = Trunk, Surface
	t.Font, t.FontSize, t.Radius, t.Spacing = Sans, Body, Control, Space1
	t.ScrollbarStyle = native.ScrollbarStyle{
		TrackWidth: 8, ThumbWidth: 4, MinLength: 28,
		Thumb:  native.Color{R: 92, G: 105, B: 95, A: 72},
		Hover:  native.Color{R: 92, G: 105, B: 95, A: 128},
		Active: native.Color{R: 31, G: 107, B: 72, A: 165},
	}
	return t
}
