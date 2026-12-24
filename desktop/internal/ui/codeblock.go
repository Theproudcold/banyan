package ui

import (
	"cmp"
	"strings"
	"sync"

	"banyan/desktop/internal/theme"
	native "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

const (
	codeTrackWidth = 7
	codeFontSize   = 12.5
	codeLineHeight = 1.55
)

type codeBlockOptions struct {
	Key          any
	Title        string
	Badge        string
	Icon         *native.SVG
	Label        string
	Language     *editor.Language
	LineNumbers  bool
	FollowEnd    bool
	Height       float32
	MaxHeight    float32
	CopyID       string
	CopyLabel    string
	CopyText     string
	CopyToast    string
	CopyDisabled bool
	OnCopy       func()
}

type codePane struct {
	text                    string
	language                *editor.Language
	lineNumbers, fitContent bool
	dark                    bool
	editor                  *editor.State
}

func (pane *codePane) prepare(c *native.Context, content string, opts codeBlockOptions) float32 {
	height := opts.Height
	if height <= 0 && opts.MaxHeight > 0 {
		lines := strings.Count(content, "\n") + 1
		if float32(lines)*codeFontSize*codeLineHeight+codeTrackWidth > opts.MaxHeight {
			height = opts.MaxHeight
		}
	}
	fitContent := height <= 0
	dark := c.Theme().Dark
	if pane.editor == nil || pane.language != opts.Language ||
		pane.lineNumbers != opts.LineNumbers || pane.fitContent != fitContent || pane.dark != dark {
		pane.text, pane.language = content, opts.Language
		pane.lineNumbers, pane.fitContent, pane.dark = opts.LineNumbers, fitContent, dark
		pane.editor = newCodeEditor(c, pane)
		if opts.FollowEnd {
			pane.editor.ScrollTo(pane.editor.Buffer.LineCount())
		}
	} else if pane.text != content {
		vp := pane.editor.ViewportHeight()
		totalH := pane.editor.LineTop(pane.editor.Buffer.LineCount())
		if !pane.fitContent {
			totalH += codeTrackWidth
		}
		atBottom := vp <= 0 || pane.editor.ScrollY()+vp >= totalH-24
		hasSelection := pane.editor.SelectedText() != ""
		if strings.HasPrefix(content, pane.text) && !strings.HasSuffix(pane.text, "\r") {
			end := pane.editor.Buffer.Len()
			pane.editor.Buffer.Edit(editor.Edit{Start: end, End: end, Text: content[len(pane.text):]})
		} else {
			pane.editor.Buffer.Reset(content)
		}
		pane.text = content
		if !pane.fitContent {
			setCodeBottomSpacer(pane.editor)
		}
		if opts.FollowEnd && atBottom && !hasSelection {
			pane.editor.ScrollTo(pane.editor.Buffer.LineCount())
		}
	}
	pane.editor.Label = cmp.Or(opts.Label, opts.Title)
	return height
}

func (a *App) codeBlock(c *native.Context, pane *codePane, content string, opts codeBlockOptions) {
	p := paletteOf(c)
	height := pane.prepare(c, content, opts)
	const innerRadius = theme.Card - 1
	native.Column(c).FillWidth().MinWidth(0).Background(p.CodeBg).Border(1, p.CodeBorder).Radius(theme.Card).
		Shadow(0, 2, 8, 0, p.Shadow).Children(func() {
		native.Row(c).FillWidth().MinHeight(46).Padding(theme.Space2, theme.Space3).AlignItems(native.Center).
			Justify(native.SpaceBetween).Gap(theme.Space2).Background(p.CodeHeader).
			Radius(innerRadius, innerRadius, 0, 0).Children(func() {
			native.Row(c).Grow(1).MinWidth(0).AlignItems(native.Center).Gap(theme.Space2).Children(func() {
				native.Icon(c, cmp.Or(opts.Icon, iconTerminal)).Size(15, 15).Shrink(0).TextColor(p.CodeBadgeInk)
				native.Text(c, opts.Title).FontSize(13).FontWeight(600).TextColor(p.CodeText).MinWidth(0).SingleLine()
				if opts.Badge != "" {
					native.Text(c, opts.Badge).Font(theme.Mono).FontSize(11).TextColor(p.CodeBadgeInk).Shrink(0).
						Background(p.CodeBadgeBg).Padding(2, 6).Radius(theme.Space1)
				}
			})
			if opts.CopyID != "" && a.codeBlockCopy(c, opts) {
				if opts.OnCopy != nil {
					opts.OnCopy()
				} else {
					a.copyText(c, opts.CopyID, cmp.Or(opts.CopyText, content), cmp.Or(opts.CopyToast, "已复制"))
				}
			}
		})
		native.Box(c).FillWidth().Height(1).Background(p.CodeDivider)
		native.Box(c).FillWidth().Padding(theme.Space3, theme.Space3, theme.Space2, theme.Space3).
			Background(p.CodeBg).Radius(0, 0, innerRadius, innerRadius).Children(func() {
			preview := editor.View(c.Key(cmp.Or(opts.Key, "code-preview")), pane.editor).FillWidth()
			if pane.fitContent {
				// MyGo draws the horizontal scrollbar over the editor's bottom edge.
				height = float32(pane.editor.LineTop(pane.editor.Buffer.LineCount())) + codeTrackWidth
			}
			preview.Height(height)
		})
	})
}

func (a *App) codeBlockCopy(c *native.Context, opts codeBlockOptions) bool {
	label, icon := a.copyFeedback(c, opts.CopyID, cmp.Or(opts.CopyLabel, "复制"))
	button := native.ButtonBase(c.Key(opts.CopyID)).Role(native.RoleButton).Label(label).Disabled(opts.CopyDisabled).
		Shrink(0).MinHeight(30).Padding(4, 11).AlignItems(native.Center).Gap(6).Radius(theme.Control)
	p := paletteOf(c)
	bg, fg := p.Forest, p.ActionInk
	switch {
	case opts.CopyDisabled:
		bg, fg = p.CodeBadgeBg, p.CodeMuted
	case button.Hovered():
		bg = p.CodeCopyHover
	}
	if !opts.CopyDisabled {
		button.Cursor(native.CursorPointer)
	}
	button.Background(button.AnimateColor("background", bg, interaction)).TextColor(fg).Children(func() {
		native.Icon(c, icon).Size(14, 14)
		native.Text(c, label).FontSize(13).FontWeight(550).SingleLine()
	})
	return button.Clicked()
}

func newCodeEditor(c *native.Context, pane *codePane) *editor.State {
	p := paletteOf(c)
	buffer := editor.NewBuffer(pane.text)
	buffer.SetLanguage(pane.language)
	numbers := editor.LineNumbersOff
	if pane.lineNumbers {
		numbers = editor.LineNumbersOn
	}
	preview := &editor.State{
		Buffer: buffer, Theme: codeTheme(p, pane.dark, pane.language == &patchLanguage), ReadOnly: true, LineNumbers: numbers,
		NoFolding: true, NoIndentGuides: true, NoActiveLine: true, NoScrollPastEnd: true,
		CursorShape: editor.CursorNone, FitContent: pane.fitContent,
		Font: native.Font{Family: theme.Mono, Size: codeFontSize}, LineHeight: codeLineHeight,
		Scrollbar: native.ScrollbarStyle{
			TrackWidth: codeTrackWidth, ThumbWidth: 3, MinLength: 28,
			Thumb: p.CodeScrollThumb, Hover: p.CodeScrollHover, Active: p.CodeScrollActive,
		},
	}
	if !pane.fitContent {
		setCodeBottomSpacer(preview)
	}
	return preview
}

func setCodeBottomSpacer(preview *editor.State) {
	// Keep the final row above the horizontal track when scrolled to the bottom.
	preview.SetBlocks([]editor.Block{{Line: max(0, preview.Buffer.LineCount()-1), Height: codeTrackWidth,
		Content: func(_ *native.Context, el native.Element, _ editor.Block) { el.Height(codeTrackWidth) },
	}})
}

var (
	codeThemeMu      sync.Mutex
	cachedCodeThemes [2][2]*editor.Theme
)

func codeTheme(p theme.Palette, dark, isDiff bool) *editor.Theme {
	d, f := 0, 0
	if dark {
		d = 1
	}
	if isDiff {
		f = 1
	}
	codeThemeMu.Lock()
	defer codeThemeMu.Unlock()
	if cached := cachedCodeThemes[d][f]; cached != nil {
		return cached
	}
	colors := editor.DefaultTheme(theme.NativeFor(dark))
	colors.Background, colors.Text = p.CodeBg, p.CodeText
	colors.LineNumber, colors.ActiveLineNumber = p.CodeLineNumber, p.CodeActiveLineNumber
	colors.Selection, colors.InactiveSelection = p.CodeSelection, p.CodeInactiveSelection
	colors.MatchingBracket = p.CodeBorder
	colors.Tokens[editor.TokenKeyword].Color = p.CodeKeyword
	colors.Tokens[editor.TokenOperator].Color = p.CodeOperator
	colors.Tokens[editor.TokenString].Color = p.CodeString
	for _, kind := range []editor.TokenKind{editor.TokenProperty, editor.TokenConstant, editor.TokenNumber, editor.TokenAttribute, editor.TokenEscape} {
		colors.Tokens[kind].Color = p.CodeProperty
	}
	colors.Tokens[editor.TokenFunction].Color = p.CodeFunction
	colors.Tokens[editor.TokenMeta].Color = p.CodeFunction
	if isDiff {
		colors.Tokens[editor.TokenMeta].Color = p.CodeDiffMeta
	}
	colors.Tokens[editor.TokenInserted].Color = p.CodeInserted
	colors.Tokens[editor.TokenDeleted].Color = p.CodeDeleted
	colors.Tokens[editor.TokenComment].Color = p.CodeComment
	cachedCodeThemes[d][f] = colors
	return colors
}

var patchLanguage = editor.Language{Name: "Diff", Tokenizer: editor.TokenizerFunc(func(line string, _ uint64, tokens []editor.Token) ([]editor.Token, uint64) {
	var kind editor.TokenKind
	switch {
	case strings.HasPrefix(line, "@@"):
		kind = editor.TokenMeta
	case strings.HasPrefix(line, "+"):
		kind = editor.TokenInserted
	case strings.HasPrefix(line, "-"):
		kind = editor.TokenDeleted
	default:
		return tokens, 0
	}
	return append(tokens, editor.Token{End: len(line), Kind: kind}), 0
})}
