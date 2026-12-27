// Package app 创建终端窗口并管理应用生命周期。
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"whos-typing/internal/control"
	"whos-typing/internal/settings"
	"whos-typing/internal/shell"
)

type controller struct {
	*shell.Session
	*session
	confirmation *attachConfirmation
	pane         *pane
	update       func(func())
}

func (c controller) SessionDiagnostic() control.Diagnostic {
	d := c.Session.SessionDiagnostic()
	if c.pane != nil {
		d.Note = c.pane.getNote()
	}
	return d
}

type appError struct {
	mu  sync.Mutex
	err error
}

func (e *appError) set(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err == nil {
		e.err = err
	}
}
func (e *appError) get() error { e.mu.Lock(); defer e.mu.Unlock(); return e.err }

// Run 启动应用并等待退出。终端或应用启动失败时返回原因。
func Run() error {
	server, err := control.Listen()
	if err != nil {
		return err
	}
	started := false
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		if !started {
			go server.Serve(nil)
		}
		_ = server.Close()
	}()
	configDir, err := os.UserConfigDir()
	if err != nil {
		return fmt.Errorf("获取用户配置目录失败: %w", err)
	}
	ids, err := newIDAllocator(filepath.Join(configDir, "whos-typing"))
	if err != nil {
		return err
	}
	prefs, prefsErr := settings.Load(filepath.Join(configDir, "whos-typing"))
	setupApplicationMenu()
	var startup appError
	var ws *workspace
	mygo.App.WhenReady(func() {
		if err := terminal.Load(); err != nil {
			startup.set(fmt.Errorf("加载终端失败: %w", err))
			mygo.App.Quit()
			return
		}
		confirmation := &attachConfirmation{autoAttach: prefs.AutoAttach}
		settingsWindow := &settingsView{store: prefs}
		var view workspaceView
		win := mygo.NewWindow(mygo.WindowOptions{Title: "Who's Typing", Width: 760, Height: 480, Hidden: true, TitleBarStyle: mygo.TitleBarHidden,
			Content: ui.View(func(c *ui.Context) { view.view(c); confirmation.view(c) }),
		})
		ws = newWorkspace(ids, func(id string, onExit func(int)) (*pane, error) {
			return makePane(server.Dir(), win, confirmation, ws, id, onExit)
		})
		ws.managedFactory = func(id string, onExit func(int), target, config string) (*pane, error) {
			return makeManagedPane(server.Dir(), win, ws, id, onExit, target, config)
		}
		view.workspace = ws
		view.openSettings = settingsWindow.open
		view.modalBlocked = func() bool { return confirmation.open }
		ws.onPromptTransfer = view.handlePromptTransfer
		ws.onDirectTransfer = view.handleDirectTransfer
		view.dialogs = fileDialogHooks{
			pickUploadFile: func(title string) (string, bool, error) {
				paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
					Parent: win, Title: title, ButtonLabel: "选择", Multiple: false,
				})
				if err != nil || len(paths) == 0 {
					return "", false, err
				}
				return paths[0], true, nil
			},
			pickDownloadDir: func(title string) (string, bool, error) {
				paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
					Parent:            win,
					Title:             title,
					ButtonLabel:       "选择文件夹",
					Directory:         true,
					CreateDirectories: true,
					Multiple:          false,
				})
				if err != nil || len(paths) == 0 {
					return "", false, err
				}
				return paths[0], true, nil
			},
		}
		if prefsErr != nil {
			view.message = prefsErr.Error()
		}
		view.update = win.Update
		confirmation.update = win.Update
		confirmation.focus = func(id string) { _ = ws.FocusSession(id) }
		ws.notify = func(focus bool) {
			win.Update(func() {
				if focus {
					win.Focus()
				}
			})
		}
		var focused atomic.Bool
		win.OnFocus(func() { focused.Store(true) })
		win.OnBlur(func() { focused.Store(false) })
		ws.windowFocused = focused.Load
		ws.onEmpty = win.Close
		ws.onError = func(p *pane, err error) {
			if p.initial {
				startup.set(err)
			} else {
				view.report(err)
			}
		}
		cleanupSessionMenu := func() {}
		win.OnClosed(func() {
			cleanupSessionMenu()
			go func() { ws.shutdown(); mygo.App.Quit() }()
		})
		if _, err := ws.NewTab(false); err != nil {
			startup.set(err)
			win.Close()
			return
		}
		go server.Serve(ws)
		started = true
		win.Show()
		cleanupSessionMenu = installSessionMenuDelegate(func() {
			win.Update(func() { view.toggleSessionOverlay() })
		})
		go installBundledCLI(ctx, win)
	})
	err = mygo.App.Run()
	if ws != nil {
		ws.shutdown()
	}
	return errors.Join(err, startup.get())
}
