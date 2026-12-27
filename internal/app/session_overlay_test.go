package app

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"whos-typing/internal/shell"
)

func overlayTestWorkspace(t *testing.T) (*workspace, map[string]*inputCapture) {
	t.Helper()
	requireTerminal(t)
	connections := map[string]*inputCapture{}
	w := newWorkspace(testIDs(t), func(id string, onExit func(int)) (*pane, error) {
		conn := &inputCapture{passiveConn: passiveConn{closed: make(chan struct{})}}
		connections[id] = conn
		p := &pane{view: &controlView{owner: shell.ControlHuman}}
		p.view.control = &fakeViewControl{view: p.view}
		// 绑定生产 controller，确保 SessionDiagnostic() 覆盖真实赋值路径。
		p.target = controller{Session: &shell.Session{}, pane: p}
		term, err := terminal.New(terminal.Options{Conn: conn, OnExit: onExit, OnSearch: p.searchStatus})
		if err != nil {
			return nil, err
		}
		p.terminal = term
		p.closeFn = func() { _ = term.Close() }
		return p, nil
	})
	t.Cleanup(w.shutdown)
	return w, connections
}

func TestSettingsGearButtonLayoutFocusAndTooltip(t *testing.T) {
	w, _ := overlayTestWorkspace(t)
	a, err := w.NewTab(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.RenameTab(a.TabID, "本地开发"); err != nil {
		t.Fatal(err)
	}
	opened := 0
	view := &workspaceView{
		workspace:    w,
		update:       func(fn func()) { fn() },
		openSettings: func() { opened++ },
	}
	tester := ui.NewTester(view.view, 760, 480)
	tester.SetTitleBar(ui.TitleBar{Height: 36, Left: 78})
	tester.SetFocused(true)
	tester.Frame()

	// 1. 最右侧为 36×36 齿轮图标按钮（无障碍标签为「设置」，未悬停时不显示 tooltip）。
	gear, ok := tester.Find("设置")
	if !ok {
		t.Fatal("找不到齿轮设置按钮")
	}
	if gear.W != 36 || gear.H != 36 {
		t.Fatalf("齿轮点击区尺寸应为 36×36，实际 %+v", gear)
	}
	if gear.X+gear.W > 760 || gear.X < 760-8-36-1 {
		t.Fatalf("齿轮按钮不在标题栏最右侧: %+v", gear)
	}
	if !hasIconPixels(tester.Image(), gear) {
		t.Fatal("齿轮 SVG 图标未渲染出线框像素")
	}
	single, ok := tester.Find("本地开发")
	if !ok || single.X+single.W > gear.X {
		t.Fatalf("单标签标题与齿轮按钮重叠: single=%+v gear=%+v", single, gear)
	}

	// 2. 点击齿轮触发设置回调且保持终端焦点。
	if err := tester.Click("设置"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if opened != 1 {
		t.Fatalf("点击齿轮未打开设置: %d", opened)
	}
	if !tester.Focused("终端 " + a.SessionID) {
		t.Fatal("点击齿轮按钮抢走了终端焦点")
	}

	// 3. 先将指针移离齿轮，再悬停，确认产生视觉反馈并显示「设置」tooltip。
	tester.Move(0, 0)
	tester.Frame()
	countSettingsText := func() int {
		n := 0
		for _, s := range tester.Texts() {
			if s == "设置" {
				n++
			}
		}
		return n
	}
	beforeCount := countSettingsText()
	beforeHover := rectHash(tester.Image(), gear)
	tester.Move(gear.X+gear.W/2, gear.Y+gear.H/2)
	tester.Advance(time.Second)
	tester.Frame()
	afterHover := rectHash(tester.Image(), gear)
	if beforeHover == afterHover {
		t.Fatal("悬停齿轮按钮未产生悬停视觉反馈")
	}
	if afterCount := countSettingsText(); afterCount <= beforeCount {
		t.Fatalf("悬停齿轮按钮未显示「设置」tooltip: before=%d after=%d texts=%v", beforeCount, afterCount, tester.Texts())
	}
	tester.Move(0, 0)
	tester.Frame()

	// 4. 多标签与窄窗口均预留 36×36 齿轮空间且不重叠。
	for i := 0; i < 4; i++ {
		item, err := w.NewTab(false)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.RenameTab(item.TabID, fmt.Sprintf("很长标签%d-%s", i, strings.Repeat("长", 12))); err != nil {
			t.Fatal(err)
		}
	}
	tester.SetSize(280, 360)
	tester.SetTitleBar(ui.TitleBar{Height: 32, Left: 70})
	tester.Frame()
	gearNarrow, ok := tester.Find("设置")
	if !ok || gearNarrow.W != 36 || gearNarrow.H != 36 || gearNarrow.X+gearNarrow.W > 280 {
		t.Fatalf("窄窗口多标签齿轮位置或尺寸错误: %+v", gearNarrow)
	}
	tabRect, ok := tester.Find("本地开发")
	if !ok || tabRect.X < 70 || tabRect.X+tabRect.W > gearNarrow.X+0.5 {
		t.Fatalf("窄窗口标签侵入齿轮空间: tab=%+v gear=%+v", tabRect, gearNarrow)
	}
	// 全屏（TitleBar{}）同样保持 36×36 齿轮在最右侧。
	tester.SetTitleBar(ui.TitleBar{})
	tester.Frame()
	gearFull, ok := tester.Find("设置")
	if !ok || gearFull.W != 36 || gearFull.H != 36 || gearFull.X+gearFull.W > 280 {
		t.Fatalf("全屏齿轮位置或尺寸错误: %+v", gearFull)
	}
}

func TestSessionOverlayToggleShortcutsAndEscPriority(t *testing.T) {
	w, conns := overlayTestWorkspace(t)
	a, err := w.NewTab(true)
	if err != nil {
		t.Fatal(err)
	}
	uiUpdates := make(chan func(), 8)
	confirm := &attachConfirmation{update: func(fn func()) { uiUpdates <- fn }}
	drainUpdates := func() {
		for {
			select {
			case fn := <-uiUpdates:
				fn()
			default:
				return
			}
		}
	}
	view := &workspaceView{
		workspace:    w,
		update:       func(fn func()) { fn() },
		modalBlocked: func() bool { return confirm.open },
	}
	tester := ui.NewTester(func(c *ui.Context) {
		view.view(c)
		confirm.view(c)
	}, 760, 480)
	tester.SetFocused(true)
	tester.Frame()

	// 1. 默认关闭；Esc 直接透传给终端。
	if _, ok := tester.Find("复制 " + a.SessionID); ok || view.showSessionOverlay || tester.HasText("添加备注") {
		t.Fatalf("会话悬浮默认应关闭: open=%t texts=%v", view.showSessionOverlay, tester.Texts())
	}
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	waitConnContains(t, conns[a.SessionID], "\x1b")

	// 记录 PTY 尺寸，切换显示前后不应改变。
	w.mu.Lock()
	termA := w.panes[a.SessionID].terminal
	w.mu.Unlock()
	colsBefore, rowsBefore := termA.Size()
	termRectBefore, _ := tester.Find("终端 " + a.SessionID)

	// 2. Cmd+Shift+I 开启悬浮，不发输入、不改 PTY 尺寸、不改终端矩形。
	tester.Key(ui.Cmd|ui.Shift, ui.KeyI)
	tester.Frame()
	if _, ok := tester.Find("复制 " + a.SessionID); !ok || !view.showSessionOverlay || !tester.HasText("添加备注") {
		t.Fatalf("Cmd+Shift+I 未显示悬浮信息: open=%t texts=%v", view.showSessionOverlay, tester.Texts())
	}
	colsAfter, rowsAfter := termA.Size()
	termRectAfter, _ := tester.Find("终端 " + a.SessionID)
	if colsAfter != colsBefore || rowsAfter != rowsBefore || termRectAfter != termRectBefore {
		t.Fatalf("悬浮层改变了终端尺寸: pty=%dx%d->%dx%d rect=%+v->%+v", colsBefore, rowsBefore, colsAfter, rowsAfter, termRectBefore, termRectAfter)
	}
	if got := conns[a.SessionID].contents(); got != "\x1b" {
		t.Fatalf("Cmd+Shift+I 向终端发送了额外输入: %q", got)
	}

	// 3. 搜索打开时，Esc 优先关闭搜索，不隐藏悬浮；再按 Esc 才隐藏悬浮。
	tester.Key(ui.Cmd, ui.KeyF)
	tester.Frame()
	if !w.panes[a.SessionID].search.open {
		t.Fatal("搜索栏未打开")
	}
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	if w.panes[a.SessionID].search.open {
		t.Fatal("第一次 Esc 未关闭搜索")
	}
	if !view.showSessionOverlay {
		t.Fatal("关闭搜索的 Esc 不应同时隐藏会话悬浮")
	}

	// 4. 确认弹窗（AlertDialog）打开时，Esc 优先关闭弹窗，不隐藏悬浮。
	doneConfirm := make(chan error, 1)
	go func() {
		doneConfirm <- confirm.askTarget(context.Background(), a.SessionID, a.TabID)
	}()
	select {
	case fn := <-uiUpdates:
		fn()
	case <-time.After(time.Second):
		t.Fatal("等待确认弹窗打开超时")
	}
	tester.Frame()
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	select {
	case err := <-doneConfirm:
		if err == nil {
			t.Fatal("Esc 未取消确认弹窗")
		}
	case <-time.After(time.Second):
		t.Fatal("等待确认弹窗取消超时")
	}
	drainUpdates()
	if !view.showSessionOverlay {
		t.Fatal("关闭确认弹窗的 Esc 不应隐藏会话悬浮")
	}

	// 5. 编辑备注时，Esc 优先取消编辑，不隐藏悬浮，不保存修改。
	if err := tester.Click(a.SessionID + " 添加备注"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if !view.noteEditor.open {
		t.Fatal("点击添加备注未打开编辑弹窗")
	}
	tester.Type("草稿不保存")
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	if view.noteEditor.open {
		t.Fatal("Esc 未取消备注编辑")
	}
	if !view.showSessionOverlay {
		t.Fatal("取消备注编辑的 Esc 不应隐藏会话悬浮")
	}
	if got := w.panes[a.SessionID].getNote(); got != "" {
		t.Fatalf("取消编辑不应保存备注: %q", got)
	}
	if !tester.Focused("终端 " + a.SessionID) {
		t.Fatal("取消备注编辑后未恢复终端焦点")
	}

	// 6. 无搜索和弹窗时，Esc 隐藏悬浮且不发送给终端。
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	if view.showSessionOverlay {
		t.Fatal("Esc 未隐藏会话悬浮")
	}
	if got := conns[a.SessionID].contents(); got != "\x1b" {
		t.Fatalf("隐藏悬浮的 Esc 或编辑输入泄漏到终端: %q", got)
	}

	// 7. 隐藏后，再按 Esc 恢复正常发送给终端。
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	waitConnContains(t, conns[a.SessionID], "\x1b\x1b")
}

func TestSessionOverlayLeftOneRightTwoHighlightAndCopy(t *testing.T) {
	w, conns := overlayTestWorkspace(t)
	left, _ := w.NewTab(true)
	topRight, _ := w.SplitSession(left.SessionID, "right", true)
	bottomRight, _ := w.SplitSession(topRight.SessionID, "down", false)
	// 当前活动窗格为 topRight。
	view := &workspaceView{workspace: w, update: func(fn func()) { fn() }}
	tester := ui.NewTester(view.view, 900, 560)
	tester.SetFocused(true)
	tester.Frame()

	// 记录三个窗格开启悬浮前的 PTY 尺寸。
	sizesBefore := map[string][2]int{}
	for _, id := range []string{left.SessionID, topRight.SessionID, bottomRight.SessionID} {
		w.mu.Lock()
		cols, rows := w.panes[id].terminal.Size()
		w.mu.Unlock()
		sizesBefore[id] = [2]int{cols, rows}
	}

	view.toggleSessionOverlay()
	tester.Frame()

	// 三个可见窗格右下角均有悬浮条，且不改变 PTY 尺寸。
	for _, id := range []string{left.SessionID, topRight.SessionID, bottomRight.SessionID} {
		w.mu.Lock()
		cols, rows := w.panes[id].terminal.Size()
		w.mu.Unlock()
		if [2]int{cols, rows} != sizesBefore[id] {
			t.Fatalf("窗格 %s PTY 尺寸改变: %v -> %dx%d", id, sizesBefore[id], cols, rows)
		}
		termRect, ok := tester.Find("终端 " + id)
		if !ok {
			t.Fatalf("找不到终端 %s", id)
		}
		copyRect, ok := tester.Find("复制 " + id)
		if !ok {
			t.Fatalf("窗格 %s 未显示复制 ID 按钮", id)
		}
		if copyRect.X < termRect.X || copyRect.X+copyRect.W > termRect.X+termRect.W+1 ||
			copyRect.Y < termRect.Y+termRect.H/2 || copyRect.Y+copyRect.H > termRect.Y+termRect.H+1 {
			t.Fatalf("窗格 %s 悬浮不在右下角: term=%+v copy=%+v", id, termRect, copyRect)
		}
	}

	// 活动窗格（topRight）与非活动窗格（left）视觉高亮区分（浅色与深色模式均验证）。
	for _, dark := range []bool{false, true} {
		tester.SetDark(dark)
		tester.Frame()
		activeCopyRect, _ := tester.Find("复制 " + topRight.SessionID)
		inactiveCopyRect, _ := tester.Find("复制 " + left.SessionID)
		if !hasAccentPixel(tester.Image(), activeCopyRect, sessionHighlightColor(dark)) {
			t.Fatalf("dark=%t 活动窗格悬浮未应用高亮颜色", dark)
		}
		if hasAccentPixel(tester.Image(), inactiveCopyRect, sessionHighlightColor(dark)) {
			t.Fatalf("dark=%t 非活动窗格悬浮不应应用活动高亮颜色", dark)
		}
	}

	// 点击非活动窗格（bottomRight）的复制按钮：复制完整 ID，显示已复制，不切换活动窗格或抢焦点。
	if err := tester.Click("复制 " + bottomRight.SessionID); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if got := tester.Clipboard(); got != bottomRight.SessionID {
		t.Fatalf("剪贴板内容错误: %q，期望 %q", got, bottomRight.SessionID)
	}
	if !tester.HasText("已复制") {
		t.Fatal("复制后未显示「已复制」反馈")
	}
	cur, err := w.CurrentSession()
	if err != nil || cur.SessionID != topRight.SessionID || !tester.Focused("终端 "+topRight.SessionID) {
		t.Fatalf("复制非活动窗格 ID 改变了焦点: cur=%+v focused=%t", cur, tester.Focused("终端 "+topRight.SessionID))
	}
	tester.Advance(2100 * time.Millisecond)
	tester.Frame()
	if tester.HasText("已复制") {
		t.Fatal("「已复制」反馈超时后未消失")
	}

	// 确认全程无键盘输入泄漏到任意 Shell。
	for id, conn := range conns {
		if got := conn.contents(); got != "" {
			t.Fatalf("悬浮操作向会话 %s 发送了输入: %q", id, got)
		}
	}
}

func TestSessionNoteEditLifecycleAndJSON(t *testing.T) {
	w, conns := overlayTestWorkspace(t)
	a, _ := w.NewTab(true)
	b, _ := w.SplitSession(a.SessionID, "right", false)
	c, _ := w.NewTab(false)
	_ = w.RenameTab(a.TabID, "开发页")
	_ = w.RenameTab(c.TabID, "构建页")

	view := &workspaceView{workspace: w, update: func(fn func()) { fn() }}
	tester := ui.NewTester(view.view, 900, 540)
	tester.SetFocused(true)
	tester.Frame()

	view.toggleSessionOverlay()
	tester.Frame()

	// 1. 活动窗格为 A，编辑非活动窗格 B 的备注并用 Enter 保存。
	if err := tester.Click(b.SessionID + " 添加备注"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	tester.Type("单元测试")
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if view.noteEditor.open {
		t.Fatal("Enter 保存后未关闭备注编辑框")
	}
	cur, _ := w.CurrentSession()
	if cur.SessionID != a.SessionID || !tester.Focused("终端 "+a.SessionID) {
		t.Fatalf("编辑非活动窗格备注后焦点错误: cur=%+v", cur)
	}
	if got := w.panes[b.SessionID].getNote(); got != "单元测试" {
		t.Fatalf("B 备注未保存: %q", got)
	}

	// 2. 允许重名：给 A 也设置相同备注「单元测试」。
	if err := tester.Click(a.SessionID + " 添加备注"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	tester.Type("单元测试")
	if err := tester.Click("保存"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if w.panes[a.SessionID].getNote() != "单元测试" || w.panes[b.SessionID].getNote() != "单元测试" {
		t.Fatalf("不允许重名: A=%q B=%q", w.panes[a.SessionID].getNote(), w.panes[b.SessionID].getNote())
	}

	// 3. 切换标签保持备注。
	if err := tester.Click("构建页"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if err := tester.Click("开发页"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if w.panes[a.SessionID].getNote() != "单元测试" || w.panes[b.SessionID].getNote() != "单元测试" {
		t.Fatal("切换标签后备注丢失")
	}

	// 4. 取消不生效。
	if err := tester.Click(a.SessionID + " 编辑备注 · 单元测试"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	tester.Key(ui.Cmd, ui.KeyA)
	tester.Type("临时改动")
	if err := tester.Click("取消"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if w.panes[a.SessionID].getNote() != "单元测试" {
		t.Fatalf("取消编辑修改了备注: %q", w.panes[a.SessionID].getNote())
	}

	// 5. 清空备注生效。
	if err := tester.Click(b.SessionID + " 编辑备注 · 单元测试"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	tester.Key(ui.Cmd, ui.KeyA)
	tester.Key(0, ui.KeyBackspace)
	if err := tester.Click("保存"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if w.panes[b.SessionID].getNote() != "" {
		t.Fatalf("清空备注失败: %q", w.panes[b.SessionID].getNote())
	}

	// 6. 校验工作区查询和真实 controller / managedController 诊断路径中的 note（非空与清空）。
	list, err := w.ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	rawList, _ := json.Marshal(list)
	if !strings.Contains(string(rawList), `"note":"单元测试"`) || !strings.Contains(string(rawList), `"note":""`) {
		t.Fatalf("ListSessions JSON note 缺失: %s", rawList)
	}
	current, err := w.CurrentSession()
	if err != nil || current.Note != "单元测试" {
		t.Fatalf("CurrentSession note 错误: %+v %v", current, err)
	}
	if diag := w.panes[a.SessionID].target.(controller).SessionDiagnostic(); diag.Note != "单元测试" {
		t.Fatalf("controller.SessionDiagnostic A note 错误: %+v", diag)
	}
	if diag := w.panes[b.SessionID].target.(controller).SessionDiagnostic(); diag.Note != "" {
		t.Fatalf("controller.SessionDiagnostic B 清空后 note 错误: %+v", diag)
	}
	managed := managedController{ManagedSession: &shell.ManagedSession{}, pane: w.panes[a.SessionID]}
	if diag := managed.SessionDiagnostic(); diag.Note != "单元测试" {
		t.Fatalf("managedController.SessionDiagnostic 非空 note 错误: %+v", diag)
	}
	w.panes[a.SessionID].setNote("")
	if diag := w.panes[a.SessionID].target.(controller).SessionDiagnostic(); diag.Note != "" {
		t.Fatalf("controller.SessionDiagnostic 清空后 note 错误: %+v", diag)
	}
	if diag := managed.SessionDiagnostic(); diag.Note != "" {
		t.Fatalf("managedController.SessionDiagnostic 清空后 note 错误: %+v", diag)
	}
	w.panes[a.SessionID].setNote("单元测试")

	// 7. 标签标题未被添加编号或备注。
	if current.TabTitle != "开发页" {
		t.Fatalf("标签标题被改动: %q", current.TabTitle)
	}

	// 8. 关闭窗格销毁该会话及其备注。
	w.remove(a.SessionID, nil)
	tester.Frame()
	if _, _, err := w.ResolveSession(a.SessionID); err == nil {
		t.Fatal("已关闭会话不应再可解析")
	}

	// 9. 编辑输入未发送到任何 Shell。
	for id, conn := range conns {
		if got := conn.contents(); got != "" {
			t.Fatalf("备注编辑输入发送到 Shell %s: %q", id, got)
		}
	}
}

func TestSessionBadgeNarrowAndNormalResponsiveLayout(t *testing.T) {
	w, _ := overlayTestWorkspace(t)
	a, _ := w.NewTab(true)
	b, _ := w.SplitSession(a.SessionID, "right", false)
	// 用 session_100 验证三位数 ID 在窄窗格中也能完整显示不越界。
	w.mu.Lock()
	pa, pb := w.panes[a.SessionID], w.panes[b.SessionID]
	delete(w.panes, b.SessionID)
	pb.id = "session_100"
	w.panes[pb.id] = pb
	w.tabs[0].root.second.id = pb.id
	w.tabs[0].root.second.paneID = pb.id
	w.mu.Unlock()

	longNote := strings.Repeat("UI中文测试", 25)
	pb.setNote(longNote)
	// pa 保持空备注，验证空备注和长中文备注在窄窗格下的共同表现。

	view := &workspaceView{workspace: w, update: func(fn func()) { fn() }, showSessionOverlay: true}
	tester := ui.NewTester(view.view, 760, 480)
	tester.SetFocused(true)

	checkWidth := func(winW int, expectCompact bool) {
		t.Helper()
		tester.SetSize(winW, 480)
		tester.Frame()
		tester.Frame()
		for _, p := range []*pane{pa, pb} {
			termRect, ok := tester.Find("终端 " + p.id)
			if !ok {
				t.Fatalf("w=%d 找不到终端 %s", winW, p.id)
			}
			editLabel := p.id + " 添加备注"
			if note := p.getNote(); note != "" {
				editLabel = p.id + " 编辑备注 · " + note
			}
			editRect, ok := tester.Find(editLabel)
			if !ok {
				t.Fatalf("w=%d 找不到编辑按钮 %q", winW, editLabel)
			}
			copyRect, ok := tester.Find("复制 " + p.id)
			if !ok {
				t.Fatalf("w=%d 找不到复制按钮 %s", winW, p.id)
			}
			// 不跨出所属窗格边界，且两个点击区均有合理宽高。
			if editRect.X < termRect.X-0.5 || editRect.X+editRect.W > termRect.X+termRect.W+0.5 ||
				copyRect.X < termRect.X-0.5 || copyRect.X+copyRect.W > termRect.X+termRect.W+0.5 ||
				editRect.Y < termRect.Y || copyRect.Y+copyRect.H > termRect.Y+termRect.H+0.5 {
				t.Fatalf("w=%d 窗格 %s 浮层越界: term=%+v edit=%+v copy=%+v", winW, p.id, termRect, editRect, copyRect)
			}
			if editRect.W < 40 || editRect.H < 18 || copyRect.W < 80 || copyRect.H < 18 {
				t.Fatalf("w=%d 窗格 %s 点击区过小: edit=%+v copy=%+v", winW, p.id, editRect, copyRect)
			}
			if expectCompact {
				// 窄窗格：上下两行，编辑在上、复制在下，互不重叠。
				if editRect.Y+editRect.H > copyRect.Y+0.5 {
					t.Fatalf("w=%d 窗格 %s 未切为上下两行或纵向重叠: edit=%+v copy=%+v", winW, p.id, editRect, copyRect)
				}
			} else {
				// 普通宽度：单行左右排布，编辑在左、复制在右，互不重叠。
				if editRect.X+editRect.W > copyRect.X+0.5 || (editRect.Y-copyRect.Y > 4 || copyRect.Y-editRect.Y > 4) {
					t.Fatalf("w=%d 窗格 %s 普通宽度应保持单行: edit=%+v copy=%+v", winW, p.id, editRect, copyRect)
				}
			}
		}
	}

	// 普通宽度 -> 窄窗格（含 159.5px / 139.5px / 119.5px 窗格） -> 恢复普通宽度。
	checkWidth(760, false)
	for _, narrowW := range []int{510, 440, 400, 360, 320, 280, 240} {
		checkWidth(narrowW, true)
	}
	// 在最窄 280（每格 ~139.5px）检查开关浮层不改变 PTY 尺寸，且两个按钮均可正常点击。
	tester.SetSize(280, 480)
	tester.Frame()
	tester.Frame()
	colsB, rowsB := pb.terminal.Size()
	view.hideSessionOverlay()
	tester.Frame()
	colsOff, rowsOff := pb.terminal.Size()
	if colsB != colsOff || rowsB != rowsOff {
		t.Fatalf("窄窗格悬浮影响了 PTY 尺寸: %dx%d vs %dx%d", colsB, rowsB, colsOff, rowsOff)
	}
	view.toggleSessionOverlay()
	tester.Frame()
	tester.Frame()
	if err := tester.Click("复制 " + pb.id); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if tester.Clipboard() != pb.id {
		t.Fatalf("窄窗格复制失败: %q", tester.Clipboard())
	}
	if cur, _ := w.CurrentSession(); cur.SessionID != pa.id {
		t.Fatalf("窄窗格复制切换了活动窗格: %+v", cur)
	}
	if err := tester.Click(pb.id + " 编辑备注 · " + longNote); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if !view.noteEditor.open || view.noteEditor.sessionID != pb.id {
		t.Fatalf("窄窗格点击编辑未打开编辑框: %+v", view.noteEditor)
	}
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	// 恢复普通宽度回到单行。
	checkWidth(760, false)
}

func waitConnContains(t *testing.T, conn *inputCapture, want string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(conn.contents(), want) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待终端收到 %q 超时，实际 %q", want, conn.contents())
}

func rectHash(img *image.RGBA, r ui.Rect) uint64 {
	var h uint64 = 14695981039346656037
	b := img.Bounds()
	x0 := max(b.Min.X, int(r.X))
	y0 := max(b.Min.Y, int(r.Y))
	x1 := min(b.Max.X, int(r.X+r.W))
	y1 := min(b.Max.Y, int(r.Y+r.H))
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			off := img.PixOffset(x, y)
			for i := 0; i < 4; i++ {
				h ^= uint64(img.Pix[off+i])
				h *= 1099511628211
			}
		}
	}
	return h
}

func hasIconPixels(img *image.RGBA, r ui.Rect) bool {
	b := img.Bounds()
	x0 := max(b.Min.X, int(r.X)+4)
	y0 := max(b.Min.Y, int(r.Y)+4)
	x1 := min(b.Max.X, int(r.X+r.W)-4)
	y1 := min(b.Max.Y, int(r.Y+r.H)-4)
	if x0 >= x1 || y0 >= y1 {
		return false
	}
	base := img.RGBAAt(x0, y0)
	distinct := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if img.RGBAAt(x, y) != base {
				distinct++
			}
		}
	}
	// 18×18 线框齿轮应有适量前景像素，且不应填满整个区域。
	return distinct >= 20 && distinct < (x1-x0)*(y1-y0)/2
}

func hasAccentPixel(img *image.RGBA, r ui.Rect, want ui.Color) bool {
	b := img.Bounds()
	x0 := max(b.Min.X, int(r.X)-4)
	y0 := max(b.Min.Y, int(r.Y)-4)
	x1 := min(b.Max.X, int(r.X+r.W)+4)
	y1 := min(b.Max.Y, int(r.Y+r.H)+4)
	diff := func(a, b uint8) int {
		if a > b {
			return int(a - b)
		}
		return int(b - a)
	}
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			c := img.RGBAAt(x, y)
			if diff(c.R, want.R) <= 24 && diff(c.G, want.G) <= 24 && diff(c.B, want.B) <= 24 {
				return true
			}
		}
	}
	return false
}
