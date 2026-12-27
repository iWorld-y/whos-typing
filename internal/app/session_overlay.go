// 本文件绘制标题栏设置齿轮图标、窗格右下角会话 ID 与备注浮层，以及备注编辑弹窗。
package app

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

var (
	settingsGearIcon = ui.MustParseSVG([]byte(`<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"><circle cx="12" cy="12" r="3"/><path d="M12 2.75v2.1m0 14.3v2.1M2.75 12h2.1m14.3 0h2.1M5.46 5.46l1.49 1.49m10.1 10.1 1.49 1.49m0-13.08-1.49 1.49M6.95 17.05l-1.49 1.49"/><circle cx="12" cy="12" r="7.15"/></svg>`))
	noteEditIcon     = ui.MustParseSVG([]byte(`<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linejoin="round"><path d="m2 10.8 9.4-9.4 3.2 3.2-9.4 9.4-4 .8zM9.5 3.3l3.2 3.2"/></svg>`))
	copyIDIcon       = ui.MustParseSVG([]byte(`<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.3"><rect x="5.5" y="5.5" width="8.5" height="9" rx="1.7"/><path d="M3.5 10.5H3a1.5 1.5 0 0 1-1.5-1.5V3A1.5 1.5 0 0 1 3 1.5h6A1.5 1.5 0 0 1 10.5 3v.5"/></svg>`))
)

type noteEditorState struct {
	open         bool
	sessionID    string
	draft        string
	focusRequest bool
}

func sessionHighlightColor(dark bool) ui.Color {
	if dark {
		return ui.Hex("#86baff")
	}
	return ui.Hex("#0757ad")
}

func (v *workspaceView) toggleSessionOverlay() {
	if v.noteEditor.open || (v.modalBlocked != nil && v.modalBlocked()) {
		return
	}
	v.showSessionOverlay = !v.showSessionOverlay
	if !v.showSessionOverlay {
		v.copiedID = ""
		v.copiedUntil = time.Time{}
	}
}

func (v *workspaceView) hideSessionOverlay() {
	if !v.showSessionOverlay || v.noteEditor.open || (v.modalBlocked != nil && v.modalBlocked()) {
		return
	}
	v.showSessionOverlay = false
	v.copiedID = ""
	v.copiedUntil = time.Time{}
}

func (v *workspaceView) openNoteEditorLocked(p *pane) {
	if p == nil {
		return
	}
	v.noteEditor = noteEditorState{
		open:         true,
		sessionID:    p.id,
		draft:        p.getNote(),
		focusRequest: true,
	}
}

func (v *workspaceView) saveNoteEditor(w *workspace) {
	w.mu.Lock()
	v.saveNoteEditorLocked(w)
	w.mu.Unlock()
	if v.update != nil {
		v.update(func() {})
	}
}

func (v *workspaceView) saveNoteEditorLocked(w *workspace) {
	id := v.noteEditor.sessionID
	draft := strings.TrimSpace(v.noteEditor.draft)
	if p := w.panes[id]; p != nil {
		p.setNote(draft)
	}
	v.noteEditor = noteEditorState{}
	if current := w.currentLocked(); current != "" {
		w.focusRequest = current
	}
}

func (v *workspaceView) cancelNoteEditorLocked(w *workspace) {
	v.noteEditor = noteEditorState{}
	if current := w.currentLocked(); current != "" {
		w.focusRequest = current
	}
}

func (v *workspaceView) settingsButton(c *ui.Context) {
	t := c.Theme()
	btn := ui.ButtonBase(c.Key("settings")).
		Size(36, 36).
		Shrink(0).
		KeepFocus().
		Radius(6).
		Label("设置").
		Tooltip("设置").
		Cursor(ui.CursorPointer)
	if btn.Pressed() {
		btn.Background(t.SurfacePressed)
	} else if btn.Hovered() {
		btn.Background(t.SurfaceHover)
	}
	btn.Children(func() {
		ui.Icon(c, settingsGearIcon).Size(18, 18).TextColor(t.Text)
	})
	if btn.Clicked() {
		v.openSettings()
	}
}

// viewSessionBadge 在可见窗格右下角以脱离布局流的浮层展示备注与完整 session_id。
// 普通宽度保持单行；窄窗格自动切换为紧凑上下两行，保证完整 session_id 与编辑区均可用且不越界。
func (v *workspaceView) viewSessionBadge(c *ui.Context, p *pane, active bool, paneWidth float32) {
	t := c.Theme()
	accent := sessionHighlightColor(t.Dark)
	borderColor := t.Border
	copyColor := t.Text
	if active {
		borderColor = accent
		copyColor = accent
	}
	note := p.getNote()
	noteText := note
	noteColor := t.Text
	editTooltip := "编辑备注 · " + note
	if note == "" {
		noteText = "添加备注"
		noteColor = t.TextMuted
		editTooltip = "添加备注"
	}
	copied := v.copiedID == p.id && !v.copiedUntil.IsZero() && c.Now().Before(v.copiedUntil)
	if v.copiedID == p.id && !copied {
		v.copiedID = ""
		v.copiedUntil = time.Time{}
	}

	compact := paneWidth > 0 && paneWidth < 260
	inset := float32(12)
	padV, padH, gap := float32(7), float32(10), float32(6)
	if compact {
		inset = 6
		padV, padH, gap = 5, 7, 5
		if paneWidth < 130 {
			inset = 4
			padH, gap = 5, 4
		}
	}
	maxW := float32(0)
	if paneWidth > inset*2+16 {
		maxW = paneWidth - inset*2
	}

	outer := ui.Column(c.Key("session-badge-wrap-"+p.id)).
		Attach(ui.AnchorBottomRight, ui.AnchorBottomRight).
		Right(inset).
		Bottom(inset).
		AlignItems(ui.End).
		Gap(5)
	if maxW > 0 {
		outer.MaxWidth(maxW)
	}
	outer.Children(func() {
		if copied {
			ui.Box(c.Key("session-copied-"+p.id)).
				Padding(4, 8).
				Radius(5).
				Background(t.Surface).
				BorderWidth(1).
				BorderColor(t.Border).
				IgnoreInput(true).
				Children(func() {
					ui.Text(c, "已复制").FontSize(12).TextColor(t.Text).SingleLine()
				})
		}

		renderEdit := func() {
			editBtn := ui.ButtonBase(c.Key("session-note-edit-"+p.id)).
				Padding(padV, padH).
				Gap(gap).
				Radius(7).
				Shrink(1).
				MinWidth(0).
				Clip().
				KeepFocus().
				Label(p.id + " " + editTooltip).
				Tooltip(editTooltip).
				Cursor(ui.CursorPointer)
			if compact {
				editBtn.FillWidth().Justify(ui.SpaceBetween)
			}
			if editBtn.Pressed() {
				editBtn.Background(t.SurfacePressed)
			} else if editBtn.Hovered() {
				editBtn.Background(t.SurfaceHover)
			}
			editBtn.Children(func() {
				txt := ui.Text(c, noteText).FontSize(12).TextColor(noteColor).SingleLine().Ellipsis("…").Shrink(1).MinWidth(0).Clip()
				if compact {
					txt.Grow(1)
				}
				ui.Icon(c, noteEditIcon).Size(13, 13).TextColor(t.TextMuted).Shrink(0)
			})
			if editBtn.Clicked() {
				v.openNoteEditorLocked(p)
				c.Invalidate()
			}
		}

		renderCopy := func() {
			copyLabel := "复制 " + p.id
			copyBtn := ui.ButtonBase(c.Key("session-id-copy-"+p.id)).
				Padding(padV, padH).
				Gap(gap).
				Radius(7).
				Shrink(0).
				MinWidth(0).
				Clip().
				KeepFocus().
				Label(copyLabel).
				Tooltip(copyLabel).
				Cursor(ui.CursorPointer)
			if compact {
				copyBtn.FillWidth().Justify(ui.Center)
			}
			if copyBtn.Pressed() {
				copyBtn.Background(t.SurfacePressed)
			} else if copyBtn.Hovered() {
				copyBtn.Background(t.SurfaceHover)
			}
			copyBtn.Children(func() {
				ui.Text(c, p.id).Font("Menlo").FontSize(12).FontWeight(500).TextColor(copyColor).SingleLine().Shrink(0)
				ui.Icon(c, copyIDIcon).Size(13, 13).TextColor(copyColor).Shrink(0)
			})
			if copyBtn.Clicked() {
				c.WriteClipboard(p.id)
				v.copiedID = p.id
				v.copiedUntil = c.Now().Add(2 * time.Second)
				c.After(2 * time.Second)
			}
		}

		var badge ui.Element
		if compact {
			badge = ui.Column(c.Key("session-badge-" + p.id)).AlignItems(ui.Stretch)
		} else {
			badge = ui.Row(c.Key("session-badge-" + p.id)).AlignItems(ui.Center)
		}
		badge.Background(t.Surface).
			BorderWidth(1).
			BorderColor(borderColor).
			Radius(8).
			Clip().
			Shadow(0, 2, 8, 0, ui.RGBA(0, 0, 0, 0.16)).
			KeepFocus()
		if maxW > 0 {
			badge.MaxWidth(maxW)
		}
		badge.Children(func() {
			renderEdit()
			if !compact {
				ui.Box(c.Key("session-badge-sep-" + p.id)).Width(1).Height(14).Background(t.Border).Shrink(0)
			}
			renderCopy()
		})
	})
}

func (v *workspaceView) viewNoteEditor(c *ui.Context, w *workspace) {
	if !v.noteEditor.open {
		return
	}
	if w.panes[v.noteEditor.sessionID] == nil {
		v.cancelNoteEditorLocked(w)
		c.Invalidate()
		return
	}
	t := c.Theme()
	winW, _ := c.Size()
	panelW := float32(360)
	if winW > 0 && winW-24 < panelW {
		panelW = max(180, winW-24)
	}
	panel := ui.DialogBase(c.Key("note-editor-dialog"), &v.noteEditor.open, func(backdrop, dlg ui.Element) {
		backdrop.Background(ui.RGBA(0, 0, 0, 0.4))
		dlg.Width(panelW).
			Padding(18).
			Radius(10).
			Background(t.Background).
			BorderWidth(1).
			BorderColor(t.Border).
			Shadow(0, 8, 24, 0, ui.RGBA(0, 0, 0, 0.28)).
			Label("编辑会话备注")
		ui.Column(c.Key("note-editor-body")).FillWidth().Gap(14).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, "会话备注").Bold().TextColor(t.Text)
				ui.Spacer(c)
				ui.Text(c, v.noteEditor.sessionID).Font("Menlo").FontSize(12).TextColor(t.TextMuted).SingleLine()
			})
			input := ui.TextInput(c.Key("note-editor-input-"+v.noteEditor.sessionID), &v.noteEditor.draft).
				Label("会话备注输入").
				Placeholder("留空保存可清除备注").
				FillWidth()
			if v.noteEditor.focusRequest {
				input.Focus()
				v.noteEditor.focusRequest = false
			}
			input.OnTextKey(func(k ui.TextKey) bool {
				if k.Key == ui.KeyEnter && k.Mods == 0 {
					v.noteEditor.draft = k.Text()
					v.saveNoteEditor(w)
					return true
				}
				return false
			})
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				if ui.Button(c.Key("note-editor-cancel"), "取消").Clicked() {
					v.cancelNoteEditorLocked(w)
					c.Invalidate()
				}
				if ui.PrimaryButton(c.Key("note-editor-save"), "保存").Clicked() {
					v.saveNoteEditorLocked(w)
					c.Invalidate()
				}
			})
		})
	})
	if panel.Dismissed() {
		v.cancelNoteEditorLocked(w)
		c.Invalidate()
	}
}
