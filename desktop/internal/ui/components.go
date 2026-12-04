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

func hoverSurface(el native.Element, background, border native.Color, selected, disabled bool) {
	ink := theme.Ink
	switch {
	case selected:
		background, border = theme.SageTint, theme.Forest
		ink = theme.Trunk
	case el.Hovered() && !disabled:
		background, border = theme.SurfaceHover, theme.BorderHover
	}
	el.Background(el.AnimateColor("background", background, interaction)).
		Border(1, el.AnimateColor("border", border, interaction)).TextColor(ink)
}

func rowButton(c *native.Context, label string, disabled bool) native.Element {
	row := native.ButtonBase(c).FillWidth().Justify(native.Start).AlignItems(native.Center).
		Radius(theme.Control).Label(label).Role(native.RoleButton).Disabled(disabled)
	if !disabled {
		row.Cursor(native.CursorPointer)
	}
	return row
}

func action(c *native.Context, label string, icon *native.SVG, prominent, disabled bool) bool {
	button := native.ButtonBase(c).Role(native.RoleButton).Label(label).Disabled(disabled).
		MinHeight(34).Padding(5, theme.Space3).Gap(6).Radius(theme.Control)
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

func statusPill(c *native.Context, label string, colors tone) {
	native.Row(c).Gap(6).AlignItems(native.Center).Shrink(0).Padding(3, 8).
		Background(colors.background).Radius(theme.Badge).Children(func() {
		native.Box(c).Size(6, 6).Shrink(0).Radius(3).Background(colors.foreground)
		native.Text(c, label).FontSize(13).FontWeight(550).TextColor(colors.foreground)
	})
}

func taskPager(c *native.Context, offset, total, size int, connected bool, page func(int)) {
	if total <= size && offset == 0 {
		return
	}
	native.Row(c).Gap(theme.Space1).Wrap().Children(func() {
		if secondary(c, "上一页", offset == 0 || !connected) {
			page(offset - size)
		}
		if secondary(c, "下一页", offset+size >= total || !connected) {
			page(offset + size)
		}
	})
	muted(c, fmt.Sprintf("第 %d 页 · 共 %d 项", offset/size+1, total))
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
	icon := iconCopy
	if a.copiedRecently(c, id) {
		label, icon = "已复制", iconCheck
	}
	return action(c.Key(id), label, icon, false, disabled)
}
