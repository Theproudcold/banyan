package theme

import (
	"runtime"

	native "github.com/egoist/mygo/ui"
)

// Values mirror assets/brand/design-tokens.json.
const (
	PageHex          = "#F8F7F2"
	DarkPageHex      = "#181A1C"
	WindowBackground = "light-dark(" + PageHex + ", " + DarkPageHex + ")"
	Body             = 15
	Small            = 14
	Leading          = 1.50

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
	Sans = defaultSansFont()
	Mono = defaultMonoFont()
)

func defaultSansFont() string {
	switch runtime.GOOS {
	case "windows":
		return "Microsoft YaHei UI"
	case "darwin":
		return "PingFang SC"
	default:
		return "Noto Sans CJK SC"
	}
}

func defaultMonoFont() string {
	switch runtime.GOOS {
	case "windows":
		return "Cascadia Mono"
	case "darwin":
		return "SF Mono"
	default:
		return "DejaVu Sans Mono"
	}
}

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

type Palette struct {
	Page, Surface, Inset, Raised, Line, BorderHover, SurfaceHover, SidebarBg, ControlLine native.Color
	Ink, Muted, Forest, ForestHover, ActionInk, Leaf, Sage, SageTint, Trunk               native.Color
	Amber, AmberSurface, Red, RedSurface, RedLine, Shadow                                 native.Color
	ModalBg, LocalBorder, GoodInk                                                         native.Color

	CodeBg, CodeHeader, CodeBorder, CodeDivider, CodeText, CodeMuted, CodeBadgeBg, CodeBadgeInk native.Color
	CodeLineNumber, CodeActiveLineNumber, CodeSelection, CodeInactiveSelection, CodeCopyHover   native.Color
	CodeKeyword, CodeOperator, CodeString, CodeProperty, CodeFunction, CodeDiffMeta             native.Color
	CodeComment, CodeInserted, CodeDeleted, CodeScrollThumb, CodeScrollHover, CodeScrollActive  native.Color
}

var Light = Palette{
	Page: Page, Surface: Surface, Inset: Inset, Raised: Raised, Line: Line,
	BorderHover: BorderHover, SurfaceHover: SurfaceHover, SidebarBg: SidebarBg, ControlLine: ControlLine,
	Ink: Ink, Muted: Muted, Forest: Forest, ForestHover: ForestHover, ActionInk: native.Hex("#FFFFFF"),
	Leaf: Leaf, Sage: Sage, SageTint: SageTint, Trunk: Trunk, Amber: Amber, AmberSurface: AmberSurface,
	Red: Red, RedSurface: RedSurface, RedLine: RedLine, Shadow: Shadow,
	ModalBg: Page, LocalBorder: Sage, GoodInk: Forest,

	CodeBg: native.Hex("#F5F3EC"), CodeHeader: native.Hex("#EBE8DD"), CodeBorder: native.Hex("#D8D3C4"), CodeDivider: native.Hex("#DFDACB"),
	CodeText: Ink, CodeMuted: native.Hex("#5A675D"), CodeBadgeBg: native.Hex("#E1ECE5"), CodeBadgeInk: Trunk,
	CodeLineNumber: native.Hex("#859187"), CodeActiveLineNumber: native.Hex("#3B493F"), CodeCopyHover: ForestHover,
	CodeSelection: native.RGBA(31, 107, 72, 0.16), CodeInactiveSelection: native.RGBA(31, 107, 72, 0.09),
	CodeKeyword: native.Hex("#1B6644"), CodeOperator: native.Hex("#1B6644"), CodeString: native.Hex("#9A560F"),
	CodeProperty: native.Hex("#1D5A8A"), CodeFunction: native.Hex("#276B53"), CodeDiffMeta: native.Hex("#9A560F"),
	CodeComment: native.Hex("#6E7B71"), CodeInserted: native.Hex("#1B6E43"), CodeDeleted: Red,
	CodeScrollThumb: native.RGBA(92, 105, 95, 0.28), CodeScrollHover: native.RGBA(31, 107, 72, 0.52), CodeScrollActive: native.RGBA(31, 107, 72, 0.72),
}

var Dark = Palette{
	Page: native.Hex(DarkPageHex), Surface: native.Hex("#202326"), Inset: native.Hex("#272B2F"), Raised: native.Hex("#32373C"),
	Line: native.Hex("#343A40"), BorderHover: native.Hex("#4C555E"), SurfaceHover: native.Hex("#282D32"),
	SidebarBg: native.Hex("#141517"), ControlLine: native.Hex("#6E767E"), Ink: native.Hex("#ECEFF2"), Muted: native.Hex("#A3ADB5"),
	Forest: native.Hex("#278559"), ForestHover: native.Hex("#2F9B68"), ActionInk: native.Hex("#FFFFFF"),
	Leaf: native.Hex("#3FB67B"), Sage: native.Hex("#6CC698"), SageTint: native.Hex("#1A3128"), Trunk: native.Hex("#8CD7B0"),
	Amber: native.Hex("#F0B962"), AmberSurface: native.Hex("#2D2417"), Red: native.Hex("#F28075"), RedSurface: native.Hex("#311E1E"),
	RedLine: native.Hex("#633535"), Shadow: native.Color{A: 90},
	ModalBg: native.Hex("#1C1F22"), LocalBorder: native.Hex("#2D5E46"), GoodInk: native.Hex("#7AD4A6"),

	CodeBg: native.Hex("#141719"), CodeHeader: native.Hex("#1B1F22"), CodeBorder: native.Hex("#2D3238"), CodeDivider: native.Hex("#272C31"),
	CodeText: native.Hex("#E6EBEF"), CodeMuted: native.Hex("#8E98A1"), CodeBadgeBg: native.Hex("#1E3028"), CodeBadgeInk: native.Hex("#7AD4A6"),
	CodeLineNumber: native.Hex("#636D75"), CodeActiveLineNumber: native.Hex("#AEB8C0"), CodeCopyHover: native.Hex("#2F9B68"),
	CodeSelection: native.RGBA(143, 209, 174, 0.25), CodeInactiveSelection: native.RGBA(143, 209, 174, 0.14),
	CodeKeyword: native.Hex("#7AD4A6"), CodeOperator: native.Hex("#7AD4A6"), CodeString: native.Hex("#F0CE8E"), CodeProperty: native.Hex("#8EC8FF"),
	CodeFunction: native.Hex("#B8E3CC"), CodeDiffMeta: native.Hex("#F0CE8E"), CodeComment: native.Hex("#74808A"),
	CodeInserted: native.Hex("#6FE08A"), CodeDeleted: native.Hex("#FF938B"),
	CodeScrollThumb: native.RGBA(152, 161, 168, 0.28), CodeScrollHover: native.RGBA(122, 212, 166, 0.52), CodeScrollActive: native.RGBA(122, 212, 166, 0.72),
}

func For(dark bool) Palette {
	if dark {
		return Dark
	}
	return Light
}

func Native() *native.Theme { return NativeFor(false) }

func NativeFor(dark bool) *native.Theme {
	p := For(dark)
	t := native.LightTheme()
	pressed, inverseText := p.Trunk, p.ActionInk
	if dark {
		t = native.DarkTheme()
		pressed, inverseText = Forest, p.Page
	}
	t.Background, t.Surface, t.SurfaceHover, t.SurfacePressed = p.Page, p.Inset, p.SurfaceHover, p.Raised
	t.Border, t.Text, t.TextMuted = p.Line, p.Ink, p.Muted
	t.Accent, t.AccentHover, t.AccentPressed, t.AccentText = p.Forest, p.ForestHover, pressed, p.ActionInk
	t.InactiveAccent, t.Focus, t.Selection = p.Forest, p.Forest, p.Sage
	t.Danger, t.Warning, t.Success = p.Red, p.Amber, p.Forest
	t.Inverse, t.InverseText = p.Trunk, inverseText
	t.Font, t.FontSize, t.Radius, t.Spacing = Sans, Body, Control, Space1
	t.ScrollbarStyle = native.ScrollbarStyle{
		TrackWidth: 8, ThumbWidth: 4, MinLength: 28,
		Thumb: p.CodeScrollThumb, Hover: p.CodeScrollHover, Active: p.CodeScrollActive,
	}
	return t
}
