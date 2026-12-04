package ui

import (
	"fmt"
	"math"
	"strings"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func text(c *native.Context, label string) native.Element {
	return native.Text(c, label).LineHeight(theme.Leading)
}

func muted(c *native.Context, label string) native.Element {
	return text(c, label).FontSize(theme.Small).TextColor(theme.Muted)
}

func heading(c *native.Context, label string) native.Element {
	return native.Text(c, label).FontSize(25).FontWeight(650)
}

func subheading(c *native.Context, label string) native.Element {
	return text(c, label).FontSize(17).FontWeight(650)
}

func card(c *native.Context) native.Element {
	return native.Column(c).Gap(theme.Space3).Padding(theme.Space4).
		Background(theme.Surface).Border(1, theme.Line).Radius(theme.Card).
		Shadow(0, 1, 2, 0, theme.Shadow)
}

func primary(c *native.Context, label string, disabled bool) bool {
	return native.PrimaryButton(c, label).MinHeight(36).PaddingX(theme.Space3).Disabled(disabled).Clicked()
}

func secondary(c *native.Context, label string, disabled bool) bool {
	button := native.Button(c, label).MinHeight(34).PaddingX(theme.Space3).Disabled(disabled)
	if button.Hovered() && !disabled {
		button.Border(1, theme.BorderHover).Cursor(native.CursorPointer)
	}
	return button.Clicked()
}

var interaction = native.Animation{Duration: 150 * time.Millisecond, Ease: native.EaseInOut}

type segmentIndicatorMatch struct{ key string }
type tabIndicatorMatch struct{ key string }

var tabContentTransition = native.ElementTransition{
	Duration: 140 * time.Millisecond,
	Ease:     native.EaseOut,
	Enter:    &native.Motion{Y: 4, Opacity: 0},
}

func smoothSegmented(c *native.Context, key string, selected *int, label string, disabled bool, labels ...string) native.Element {
	parts := native.SegmentedBase(c.Key(key), selected, len(labels))
	return parts.Track.Background(theme.Inset).Radius(theme.Control).Padding(3).
		Gap(2).AlignItems(native.Stretch).Label(label).Disabled(disabled).Children(func() {
		for i, label := range labels {
			on := i == *selected
			segment := parts.Segment(i).Label(label).Padding(5, 11).MinHeight(28).Radius(theme.Control - 2)
			styleTabLabel(segment, on)
			if on {
				// Keep the moving slider behind the other segments' labels too.
				segment.ZIndex(-1)
			}
			segment.Children(func() {
				if on {
					native.Box(c).Absolute().Left(0).Right(0).Top(0).Bottom(0).ZIndex(-1).
						Background(theme.Surface).Radius(theme.Control-2).Shadow(0, 1, 2, 0, theme.Shadow).
						Transition(native.ElementTransition{Match: segmentIndicatorMatch{key}, Animation: &native.Snappy})
				}
				native.Text(c, label).FontSize(theme.Small).SingleLine()
			})
		}
	})
}

func smoothTabs(c *native.Context, key string, selected *int, labels ...string) native.Element {
	parts := native.TabsBase(c.Key(key), selected, len(labels))
	return parts.List.Gap(theme.Space1).Draw(func(p *native.Painter, r native.Rect) {
		p.Fill(native.Rect{X: r.X, Y: r.Y + r.H - 1, W: r.W, H: 1}, theme.Line, 0)
	}).Children(func() {
		for i, label := range labels {
			on := i == *selected
			tab := parts.Tab(i).Label(label).Padding(6, theme.Space3).Radius(theme.Control).FocusRingOffset(-2)
			styleTabLabel(tab, on)
			tab.Children(func() {
				if on {
					native.Box(c).Absolute().Left(6).Right(6).Bottom(0).Height(2).
						Radius(1).Background(theme.Forest).
						Transition(native.ElementTransition{Match: tabIndicatorMatch{key}, Animation: &native.Snappy})
				}
				native.Text(c, label).FontSize(theme.Small).SingleLine()
			})
		}
	})
}

func styleTabLabel(el native.Element, selected bool) {
	color := theme.Muted
	if !el.IsDisabled() {
		el.Cursor(native.CursorPointer)
		if el.Hovered() {
			color = theme.Ink
		}
	}
	if selected {
		el.FontWeight(600)
		color = theme.Trunk
	}
	el.TextColor(el.AnimateColor("text", color, interaction))
}

func ghostHover(button native.Element) {
	background := native.Color{}
	if !button.IsDisabled() {
		button.Cursor(native.CursorPointer)
		if button.Hovered() || button.Pressed() {
			background = theme.Inset
		}
	}
	button.Background(button.AnimateColor("background", background, interaction))
}

func ghostAction(c *native.Context, label string) bool {
	button := native.ButtonBase(c).Label(label).MinHeight(32).Padding(5, theme.Space2).Radius(theme.Control)
	ghostHover(button)
	button.Children(func() {
		native.Text(c, label).SingleLine().FontSize(theme.Small).FontWeight(550).TextColor(theme.Trunk)
	})
	return button.Clicked()
}

type metaField struct{ label, value string }

func metaStrip(c *native.Context, fields ...metaField) {
	native.Grid(c).FillWidth().Columns(2).Gap(theme.Space3).Children(func() {
		for _, field := range fields {
			native.Column(c.Key(field.label)).MinWidth(0).Gap(2).Children(func() {
				muted(c, field.label).FontSize(13)
				text(c, field.value).FontSize(theme.Small).TextColor(theme.Ink).FontWeight(600).Selectable()
			})
		}
	})
	native.Divider(c).Background(theme.Line)
}

func rowTitleColor(selected bool) native.Color {
	if selected {
		return theme.Trunk
	}
	return theme.Ink
}

func hoverSurface(el native.Element, background, border native.Color, selected, disabled bool) {
	switch {
	case selected:
		background, border = theme.SageTint, theme.Forest
	case el.Hovered() && !disabled:
		background, border = theme.SurfaceHover, theme.BorderHover
	}
	el.Background(el.AnimateColor("background", background, interaction)).
		Border(1, el.AnimateColor("border", border, interaction)).TextColor(rowTitleColor(selected))
}

func rowButton(c *native.Context, label string, disabled bool) native.Element {
	row := native.ButtonBase(c).FillWidth().Justify(native.Start).AlignItems(native.Center).
		Radius(theme.Control).Label(label).Role(native.RoleButton).Disabled(disabled)
	if !disabled {
		row.Cursor(native.CursorPointer)
	}
	return row
}

func taskListEntry(c *native.Context, label string, selected bool) native.Element {
	// Checked exposes selection to accessibility without applying MyGo's accent palette.
	entry := rowButton(c, label, false).MinHeight(64).Padding(10, theme.Space3).Checked(selected)
	background := native.Color{}
	switch {
	case selected:
		background = theme.SageTint
		entry.DrawOver(func(p *native.Painter, r native.Rect) {
			p.Fill(native.Rect{X: r.X + 2, Y: r.Y + 12, W: 3, H: r.H - 24}, theme.Forest, 1.5)
		})
	case entry.Hovered():
		background = theme.Inset
	}
	return entry.Background(entry.AnimateColor("background", background, interaction)).TextColor(rowTitleColor(selected))
}

func taskListRows(c *native.Context, key any, scroll bool, build func()) {
	if scroll {
		native.Scroll(c.Key(key)).Grow(1).FillWidth().MinHeight(0).ScrollbarInsets(4, 0, 4, 0).Children(func() {
			native.Column(c).FillWidth().Gap(theme.Space1).Padding(0, 12, 0, 0).Children(build)
		})
		return
	}
	native.Column(c).FillWidth().Gap(theme.Space1).Children(build)
}

func action(c *native.Context, label string, icon *native.SVG, prominent, disabled bool) bool {
	button := native.ButtonBase(c).Role(native.RoleButton).Label(label).Disabled(disabled).
		Shrink(0).MinHeight(34).Padding(5, theme.Space3).Gap(6).Radius(theme.Control)
	bg, fg, border := theme.Inset, theme.Ink, theme.Line
	if prominent {
		bg, fg, border = theme.Forest, theme.Surface, theme.Forest
		if button.Hovered() {
			bg, border = theme.ForestHover, theme.ForestHover
		}
	} else if button.Hovered() {
		bg, border = theme.SurfaceHover, theme.BorderHover
	}
	if !disabled {
		button.Cursor(native.CursorPointer)
	} else {
		bg, fg, border = theme.Inset, theme.Muted, theme.Line
	}
	button.Background(button.AnimateColor("background", bg, interaction)).Border(1, border).
		TextColor(fg).Children(func() {
		native.Icon(c, icon).Size(16, 16)
		native.Text(c, label).FontSize(theme.Small).FontWeight(550)
	})
	return button.Clicked()
}

func busyLine(c *native.Context, label string) {
	native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		native.Spinner(c).Size(16, 16).TextColor(theme.Forest).Label(label)
		muted(c, label)
	})
}

func danger(c *native.Context, label string, disabled bool) bool {
	return native.Button(c, label).MinHeight(34).PaddingX(theme.Space3).TextColor(theme.Red).
		Background(theme.RedSurface).Border(1, theme.RedLine).Disabled(disabled).Clicked()
}

func field(c *native.Context, label, placeholder string, value *string, password bool) {
	native.Column(c).Gap(theme.Space1).Children(func() {
		text(c, label).FontWeight(550)
		input := native.TextInput(c, value).FillWidth().MinHeight(38).Label(label).Placeholder(placeholder)
		if password {
			input.Password()
		}
	})
}

type tone struct{ foreground, background native.Color }

var (
	good    = tone{theme.Forest, theme.SageTint}
	caution = tone{theme.Amber, theme.AmberSurface}
	bad     = tone{theme.Red, theme.RedSurface}
	neutral = tone{theme.Muted, theme.Inset}
)

func badge(c *native.Context, label string, colors tone) {
	native.Text(c, label).FontSize(13).FontWeight(550).TextColor(colors.foreground).
		Background(colors.background).Padding(3, 8).Radius(theme.Badge)
}

func statusDot(c *native.Context, label string, colors tone) native.Element {
	return native.Row(c).Gap(6).AlignItems(native.Center).Shrink(0).Children(func() {
		native.Box(c).Size(6, 6).Shrink(0).Radius(3).Background(colors.foreground)
		native.Text(c, label).FontSize(13).FontWeight(550).TextColor(colors.foreground)
	})
}

func statusPill(c *native.Context, label string, colors tone) {
	statusDot(c, label, colors).Padding(3, 8).Background(colors.background).Radius(theme.Badge)
}

func taskPager(c *native.Context, offset, total, size int, connected bool, page func(int)) {
	if total <= size && offset == 0 {
		return
	}
	native.Column(c).Shrink(0).Gap(theme.Space2).Children(func() {
		native.Row(c).Gap(theme.Space1).Wrap().Children(func() {
			if secondary(c, "上一页", offset == 0 || !connected) {
				page(offset - size)
			}
			if secondary(c, "下一页", offset+size >= total || !connected) {
				page(offset + size)
			}
		})
		muted(c, fmt.Sprintf("第 %d 页 · 共 %d 项", offset/size+1, total))
	})
}

func banner(c *native.Context, message string, colors tone) {
	if message == "" {
		return
	}
	native.Row(c).Gap(theme.Space2).AlignItems(native.Center).FillWidth().Padding(theme.Space2, theme.Space3).
		Background(colors.background).Radius(theme.Control).Children(func() {
		if colors == bad || colors == caution {
			native.Icon(c, iconWarning).Size(16, 16).Shrink(0).TextColor(colors.foreground)
		}
		text(c, message).Grow(1).MinWidth(0).TextColor(colors.foreground)
	})
}

func progress(c *native.Context, label, value string, percent float64, available bool) {
	if math.IsNaN(percent) || math.IsInf(percent, 0) {
		available = false
	}
	percent = math.Max(0, math.Min(100, percent))
	if !available {
		percent, value = 0, "—"
	}
	color := theme.Leaf
	if percent > 85 {
		color = theme.Red
	} else if percent >= 65 {
		color = theme.Amber
	}
	native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		muted(c, label).Width(34).Shrink(0)
		native.Progress(c, percent/100).Grow(1).MinWidth(20).Height(6).TextColor(color).
			Background(theme.Raised).Radius(theme.Meter).Label(label + " " + value)
		native.Text(c, value).Font(theme.Mono).FontSize(12).TextColor(theme.Muted).Shrink(0)
	})
}

func modeLabel(mode host.Mode) string {
	switch mode {
	case host.Host:
		return "作为主机"
	case host.Worker:
		return "作为副机"
	case host.Control:
		return "仅连接控制"
	default:
		return "尚未配置"
	}
}

func desktopState(ok bool, warning string) (string, tone) {
	if ok {
		return "桌面可用", good
	}
	switch {
	case strings.Contains(warning, "locked"):
		return "桌面不可用 · 已锁屏或无法访问", caution
	case strings.Contains(warning, "Session 0"):
		return "桌面不可用 · 会话 0", caution
	case strings.Contains(warning, "disconnected"):
		return "桌面不可用 · 会话已断开", caution
	default:
		return "桌面不可用", caution
	}
}

func schedulerRole(role string) string {
	switch role {
	case protocol.Workstation:
		return "工作站"
	case protocol.Runner:
		return "专用执行"
	case protocol.Server:
		return "服务器"
	default:
		return role
	}
}

func bytesLabel(n uint64) string {
	for i, unit := range []string{"B", "KiB", "MiB", "GiB", "TiB"} {
		scale := uint64(1) << (10 * i)
		if n < scale*1024 || i == 4 {
			if i == 0 {
				return fmt.Sprintf("%d %s", n, unit)
			}
			return fmt.Sprintf("%.1f %s", float64(n)/float64(scale), unit)
		}
	}
	return ""
}

func (a *App) copyText(c *native.Context, id, value, message string) {
	copiedUntil := c.Now().Add(1500 * time.Millisecond)
	c.WriteClipboardThen(value, func(err error) {
		if err != nil {
			a.toast = "复制失败，请手动选择并复制"
		} else {
			a.toast = message
			if a.copied == nil {
				a.copied = make(map[string]time.Time)
			}
			a.copied[id] = copiedUntil
		}
	})
}

func (a *App) copiedRecently(c *native.Context, id string) bool {
	if remaining := a.copied[id].Sub(c.Now()); remaining > 0 {
		c.After(remaining)
		return true
	}
	delete(a.copied, id)
	return false
}

func (a *App) copyAction(c *native.Context, id, label string, disabled bool) bool {
	label, icon := a.copyFeedback(c, id, label)
	return action(c.Key(id), label, icon, false, disabled)
}

func (a *App) copyFeedback(c *native.Context, id, label string) (string, *native.SVG) {
	if a.copiedRecently(c, id) {
		return "已复制", iconCheck
	}
	return label, iconCopy
}
