package ui

import (
	"fmt"
	"math"
	"strings"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func text(c *native.Context, label string) native.Element {
	return native.Text(c, label).LineHeight(theme.Leading)
}

func muted(c *native.Context, label string) native.Element {
	return text(c, label).FontSize(theme.Small).TextColor(paletteOf(c).Muted)
}

func heading(c *native.Context, label string) native.Element {
	return native.Text(c, label).FontSize(25).FontWeight(650)
}

func subheading(c *native.Context, label string) native.Element {
	return text(c, label).FontSize(17).FontWeight(650)
}

func card(c *native.Context) native.Element {
	return native.Column(c).Gap(theme.Space3).Padding(theme.Space4).
		Background(paletteOf(c).Surface).Border(1, paletteOf(c).Line).Radius(theme.Card).
		Shadow(0, 1, 2, 0, paletteOf(c).Shadow)
}

func insetRow(c *native.Context) native.Element {
	p := paletteOf(c)
	bg := p.Page
	if c.Theme().Dark {
		bg = p.Inset
	}
	return native.Row(c).FillWidth().Gap(theme.Space3).AlignItems(native.Center).
		Padding(10, theme.Space3).Background(bg).Border(1, p.Line).Radius(theme.Control)
}

func emptyState(c *native.Context, icon *native.SVG, title, subtitle, actionLabel string, onAction func()) {
	p := paletteOf(c)
	native.Column(c).FillWidth().Padding(theme.Gap, theme.Space4).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		if icon != nil {
			native.Box(c).Size(40, 40).Center().Radius(theme.Card).Background(p.Inset).Children(func() {
				native.Icon(c, icon).Size(20, 20).TextColor(p.Muted)
			})
		}
		text(c, title).FontWeight(600).TextColor(p.Ink)
		if subtitle != "" {
			muted(c, subtitle).FontSize(13)
		}
		if actionLabel != "" && onAction != nil {
			if secondary(c, actionLabel, false) {
				onAction()
			}
		}
	})
}

func modalDialog(c *native.Context, key string, open *bool, content func()) {
	panel := native.Modal(c.Key(key), open, content)
	if c.Theme().Dark {
		p := paletteOf(c)
		panel.Background(p.ModalBg).Border(1, p.Line)
	}
}

func primary(c *native.Context, label string, disabled bool) bool {
	return native.PrimaryButton(c, label).MinHeight(36).PaddingX(theme.Space3).Disabled(disabled).Clicked()
}

func secondary(c *native.Context, label string, disabled bool) bool {
	button := native.Button(c, label).MinHeight(34).PaddingX(theme.Space3).Disabled(disabled)
	if button.Hovered() && !disabled {
		button.Border(1, paletteOf(c).BorderHover).Cursor(native.CursorPointer)
	}
	return button.Clicked()
}

var interaction = native.Animation{Duration: 150 * time.Millisecond, Ease: native.EaseInOut}

// Keep both edges relative to the track, even if its parent is moving.
func slidingIndicator(c *native.Context, track, item native.Element, inset float32) native.Element {
	box := item.LayoutBounds()
	if box == (native.Rect{}) {
		c.Invalidate()
		return native.Box(c).Absolute().Left(inset).Right(inset)
	}
	left := box.X - track.LayoutBounds().X
	right := left + box.W
	x := track.AnimateTo("indicator-left", left, interaction)
	end := track.AnimateTo("indicator-right", right, interaction)
	return native.Box(c).Absolute().Left(inset + x - left).Right(inset + right - end)
}

var tabContentTransition = native.ElementTransition{
	Duration: 140 * time.Millisecond,
	Ease:     native.EaseOut,
	Enter:    &native.Motion{Y: 4, Opacity: 0},
}

func smoothSegmented(c *native.Context, key string, selected *int, label string, disabled bool, labels ...string) native.Element {
	parts := native.SegmentedBase(c.Key(key), selected, len(labels))
	return parts.Track.Background(paletteOf(c).Inset).Radius(theme.Control).Padding(3).
		Gap(2).AlignItems(native.Stretch).Label(label).Disabled(disabled).Children(func() {
		for i, label := range labels {
			on := i == *selected
			segment := parts.Segment(i).Label(label).Padding(5, 11).MinHeight(28).Radius(theme.Control - 2)
			styleTabLabel(c, segment, on)
			if on {
				// Keep the moving slider behind the other segments' labels too.
				segment.ZIndex(-1)
			}
			segment.Children(func() {
				if on {
					p := paletteOf(c)
					indicator := slidingIndicator(c, parts.Track, segment, 0).Top(0).Bottom(0).ZIndex(-1).
						Radius(theme.Control - 2).Shadow(0, 1, 2, 0, p.Shadow)
					if c.Theme().Dark {
						indicator.Background(p.Raised).Border(1, p.BorderHover)
					} else {
						indicator.Background(p.Surface)
					}
				}
				native.Text(c, label).FontSize(theme.Small).SingleLine()
			})
		}
	})
}

func smoothTabs(c *native.Context, key string, selected *int, labels ...string) native.Element {
	parts := native.TabsBase(c.Key(key), selected, len(labels))
	return parts.List.Gap(theme.Space1).Draw(func(p *native.Painter, r native.Rect) {
		p.Fill(native.Rect{X: r.X, Y: r.Y + r.H - 1, W: r.W, H: 1}, paletteOf(c).Line, 0)
	}).Children(func() {
		for i, label := range labels {
			on := i == *selected
			tab := parts.Tab(i).Label(label).Padding(6, theme.Space3).Radius(theme.Control).FocusRingOffset(-2)
			styleTabLabel(c, tab, on)
			tab.Children(func() {
				if on {
					slidingIndicator(c, parts.List, tab, 6).Bottom(0).Height(2).
						Radius(1).Background(paletteOf(c).Forest)
				}
				native.Text(c, label).FontSize(theme.Small).SingleLine()
			})
		}
	})
}

func styleTabLabel(c *native.Context, el native.Element, selected bool) {
	// A weight change can change the label width and shift every following tab.
	el.FontWeight(500)
	color := paletteOf(c).Muted
	if !el.IsDisabled() {
		el.Cursor(native.CursorPointer)
		if el.Hovered() {
			color = paletteOf(c).Ink
		}
	}
	if selected {
		color = paletteOf(c).Trunk
	}
	el.TextColor(el.AnimateColor("text", color, interaction))
}

func ghostHover(c *native.Context, button native.Element) {
	background := native.Color{}
	if !button.IsDisabled() {
		button.Cursor(native.CursorPointer)
		if button.Hovered() || button.Pressed() {
			background = paletteOf(c).Inset
		}
	}
	button.Background(button.AnimateColor("background", background, interaction))
}

func ghostAction(c *native.Context, label string) bool {
	button := native.ButtonBase(c).Label(label).MinHeight(32).Padding(5, theme.Space2).Radius(theme.Control)
	ghostHover(c, button)
	button.Children(func() {
		native.Text(c, label).SingleLine().FontSize(theme.Small).FontWeight(550).TextColor(paletteOf(c).Trunk)
	})
	return button.Clicked()
}

type metaField struct{ label, value string }

func metaStrip(c *native.Context, fields ...metaField) {
	native.Grid(c).FillWidth().Columns(2).Gap(theme.Space3).Children(func() {
		for _, field := range fields {
			native.Column(c.Key(field.label)).MinWidth(0).Gap(2).Children(func() {
				muted(c, field.label).FontSize(13)
				text(c, field.value).FontSize(theme.Small).TextColor(paletteOf(c).Ink).FontWeight(600).Selectable()
			})
		}
	})
	native.Divider(c).Background(paletteOf(c).Line)
}

func rowTitleColor(c *native.Context, selected bool) native.Color {
	if selected {
		return paletteOf(c).Trunk
	}
	return paletteOf(c).Ink
}

func hoverSurface(c *native.Context, el native.Element, background, border native.Color, selected, disabled bool) {
	switch {
	case selected:
		background, border = paletteOf(c).SageTint, paletteOf(c).Forest
	case el.Hovered() && !disabled:
		background, border = paletteOf(c).SurfaceHover, paletteOf(c).BorderHover
	}
	el.Background(el.AnimateColor("background", background, interaction)).
		Border(1, el.AnimateColor("border", border, interaction)).TextColor(rowTitleColor(c, selected))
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
		background = paletteOf(c).SageTint
		entry.DrawOver(func(p *native.Painter, r native.Rect) {
			p.Fill(native.Rect{X: r.X + 2, Y: r.Y + 12, W: 3, H: r.H - 24}, paletteOf(c).Forest, 1.5)
		})
	case entry.Hovered():
		background = paletteOf(c).Inset
	}
	return entry.Background(entry.AnimateColor("background", background, interaction)).TextColor(rowTitleColor(c, selected))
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
	p := paletteOf(c)
	button := native.ButtonBase(c).Role(native.RoleButton).Label(label).Disabled(disabled).
		Shrink(0).MinHeight(34).Padding(5, theme.Space3).Gap(6).Radius(theme.Control)
	bg, fg, border := p.Inset, p.Ink, p.Line
	if prominent {
		bg, fg, border = p.Forest, p.ActionInk, p.Forest
		if button.Hovered() {
			bg, border = p.ForestHover, p.ForestHover
		}
	} else if button.Hovered() {
		bg, border = p.SurfaceHover, p.BorderHover
	}
	if !disabled {
		button.Cursor(native.CursorPointer)
	} else {
		bg, fg, border = p.Inset, p.Muted, p.Line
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
		native.Spinner(c).Size(16, 16).TextColor(paletteOf(c).Forest).Label(label)
		muted(c, label)
	})
}

func danger(c *native.Context, label string, disabled bool) bool {
	p := paletteOf(c)
	button := native.Button(c, label).MinHeight(34).PaddingX(theme.Space3).TextColor(p.Red).
		Background(p.RedSurface).Border(1, p.RedLine).Disabled(disabled)
	if !disabled {
		button.Cursor(native.CursorPointer)
		if button.Hovered() {
			button.Border(1, p.Red)
		}
	}
	return button.Clicked()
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

type tone uint8

const (
	neutral tone = iota
	good
	caution
	bad
)

func (t tone) colors(c *native.Context) (foreground, background native.Color) {
	p := paletteOf(c)
	switch t {
	case good:
		return p.GoodInk, p.SageTint
	case caution:
		return p.Amber, p.AmberSurface
	case bad:
		return p.Red, p.RedSurface
	default:
		return p.Muted, p.Inset
	}
}

func badge(c *native.Context, label string, colors tone) {
	ink, background := colors.colors(c)
	native.Text(c, label).FontSize(13).FontWeight(550).TextColor(ink).
		Background(background).Padding(3, 8).Radius(theme.Badge)
}

func statusDot(c *native.Context, label string, colors tone) native.Element {
	ink, _ := colors.colors(c)
	return native.Row(c).Gap(6).AlignItems(native.Center).Shrink(0).Children(func() {
		native.Box(c).Size(6, 6).Shrink(0).Radius(3).Background(ink)
		native.Text(c, label).FontSize(13).FontWeight(550).TextColor(ink)
	})
}

func statusPill(c *native.Context, label string, colors tone) {
	_, background := colors.colors(c)
	statusDot(c, label, colors).Padding(3, 8).Background(background).Radius(theme.Badge)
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
	ink, background := colors.colors(c)
	native.Row(c).Gap(theme.Space2).AlignItems(native.Center).FillWidth().Padding(theme.Space2, theme.Space3).
		Background(background).Radius(theme.Control).Children(func() {
		if colors == bad || colors == caution {
			native.Icon(c, iconWarning).Size(16, 16).Shrink(0).TextColor(ink)
		}
		text(c, message).Grow(1).MinWidth(0).TextColor(ink)
	})
}

func metricColor(p theme.Palette, percent float64) native.Color {
	switch {
	case percent >= 85:
		return p.Red
	case percent >= 65:
		return p.Amber
	default:
		return p.Leaf
	}
}

func progress(c *native.Context, label, value string, percent float64, available bool) {
	if math.IsNaN(percent) || math.IsInf(percent, 0) {
		available = false
	}
	percent = math.Max(0, math.Min(100, percent))
	if !available {
		percent, value = 0, "—"
	}
	color := metricColor(paletteOf(c), percent)
	native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		muted(c, label).Width(34).Shrink(0)
		native.Progress(c, percent/100).Grow(1).MinWidth(20).Height(6).TextColor(color).
			Background(paletteOf(c).Raised).Radius(theme.Meter).Label(label + " " + value)
		native.Text(c, value).Font(theme.Mono).FontSize(12).TextColor(paletteOf(c).Muted).Shrink(0)
	})
}

func networkPathLabel(path string) string {
	switch path {
	case "lan":
		return "局域网直连"
	case "direct":
		return "直连"
	case "bridge":
		return "加密中继"
	case "ssh":
		return "SSH 穿透"
	default:
		return path
	}
}

func modeLabel(mode host.Mode) string {
	switch mode {
	case host.Host:
		return "主机模式"
	case host.Worker:
		return "副机模式"
	case host.Control:
		return "远程控制"
	default:
		return "尚未配置"
	}
}

func activeModeLabel(snap state.AppSnapshot) string {
	return modeLabel(snap.Prefs.Mode)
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
