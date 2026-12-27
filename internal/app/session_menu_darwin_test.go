//go:build darwin

package app

import (
	"testing"

	"github.com/egoist/mygo"
)

func TestSessionMenuTemplatePreservesDefaultMenusAndOrder(t *testing.T) {
	items := applicationMenuItems()
	if len(items) != 6 {
		t.Fatalf("菜单项数量错误: %d", len(items))
	}
	wantRoles := []mygo.MenuRole{
		mygo.RoleAppMenu,
		mygo.RoleFileMenu,
		mygo.RoleEditMenu,
		mygo.RoleViewMenu,
	}
	for i, role := range wantRoles {
		if items[i].Role != role {
			t.Fatalf("第 %d 项应为 %q，实际 %+v", i, role, items[i])
		}
	}
	if items[4].Label != sessionMenuTitle || len(items[4].Submenu) != 0 || items[4].Submenu == nil {
		t.Fatalf("「窗口」左侧应为空子菜单「会话」，实际 %+v", items[4])
	}
	if items[5].Role != mygo.RoleWindowMenu {
		t.Fatalf("「会话」右侧应为窗口菜单，实际 %+v", items[5])
	}
}

func TestSessionMenuEventFilterOnlyLeftMouseDown(t *testing.T) {
	if !shouldToggleSessionMenu(nsEventTypeLeftMouseDown) {
		t.Fatal("鼠标左键按下应触发切换")
	}
	for _, evType := range []uintptr{0, 2, 3, 5, 6, 10, 22} {
		if shouldToggleSessionMenu(evType) {
			t.Fatalf("非左键按下事件 %d 不应触发切换", evType)
		}
	}
}
