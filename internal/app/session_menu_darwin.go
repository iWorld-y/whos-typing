//go:build darwin

// 本文件在 macOS 顶部应用菜单的「窗口」左侧添加「会话」单击入口，
// 通过纯 Go purego/objc + AppKit NSMenuDelegate 在打开前取消下拉并仅响应鼠标左键按下。
package app

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

const (
	sessionMenuTitle         = "会话"
	nsEventTypeLeftMouseDown = 1
)

func applicationMenuItems() []*mygo.MenuItem {
	return []*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{Role: mygo.RoleFileMenu},
		{Role: mygo.RoleEditMenu},
		{Role: mygo.RoleViewMenu},
		{Label: sessionMenuTitle, Submenu: []*mygo.MenuItem{}},
		{Role: mygo.RoleWindowMenu},
	}
}

func setupApplicationMenu() {
	mygo.App.SetMenu(mygo.NewMenu(applicationMenuItems()))
}

func shouldToggleSessionMenu(eventType uintptr) bool {
	return eventType == nsEventTypeLeftMouseDown
}

// installSessionMenuDelegate 仅在主线程（mygo.App.WhenReady）调用一次，
// 返回的 cleanup 须在主线程（如 win.OnClosed）调用以解绑并释放 delegate。
func installSessionMenuDelegate(onToggle func()) func() {
	sel := objc.RegisterName
	app := objc.ID(objc.GetClass("NSApplication")).Send(sel("sharedApplication"))
	label := objc.ID(objc.GetClass("NSString")).Send(sel("stringWithUTF8String:"), sessionMenuTitle)
	submenu := app.Send(sel("mainMenu")).Send(sel("itemWithTitle:"), label).Send(sel("submenu"))
	if submenu == 0 {
		return func() {}
	}
	toggle := onToggle
	cls, err := objc.RegisterClass(
		"WTSessionMenuDelegate",
		objc.GetClass("NSObject"),
		nil,
		nil,
		[]objc.MethodDef{{
			Cmd: sel("menuWillOpen:"),
			Fn: func(_ objc.ID, _ objc.SEL, menu objc.ID) {
				eventType := uintptr(app.Send(sel("currentEvent")).Send(sel("type")))
				menu.Send(sel("cancelTrackingWithoutAnimation"))
				if shouldToggleSessionMenu(eventType) && toggle != nil {
					toggle()
				}
			},
		}},
	)
	if err != nil {
		return func() {}
	}
	delegate := objc.ID(cls).Send(sel("new"))
	if delegate == 0 {
		return func() {}
	}
	submenu.Send(sel("setDelegate:"), delegate)
	return func() {
		if delegate == 0 {
			return
		}
		toggle = nil
		submenu.Send(sel("setDelegate:"), objc.ID(0))
		delegate.Send(sel("release"))
		delegate = 0
	}
}
