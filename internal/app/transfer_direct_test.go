package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"whos-typing/internal/control"
	"whos-typing/internal/shell"
	"whos-typing/internal/zmodem"
)

func TestDirectAndFolderDownloadGUIFlows(t *testing.T) {
	szPath, err := zmodem.FindLocalTool("sz")
	if err != nil {
		t.Skipf("本机缺少 sz: %v", err)
	}
	rzPath, err := zmodem.FindLocalTool("rz")
	if err != nil {
		t.Skipf("本机缺少 rz: %v", err)
	}
	toolDir := filepath.Dir(szPath)
	if filepath.Dir(rzPath) != toolDir {
		toolDir = toolDir + ":" + filepath.Dir(rzPath)
	}

	// 1. 构造未接入 Bash 的两标签工作区（remote: none），启用免接入回调和可控 10 秒计时器。
	t.Setenv("SHELL", "/bin/zsh")
	type fakeTimer struct {
		dur     time.Duration
		fn      func()
		stopped bool
	}
	var timerMu sync.Mutex
	var timers []*fakeTimer
	var viewRef atomic.Pointer[workspaceView]
	var remotes []*realRemotePane
	var remMu sync.Mutex

	ws := newWorkspace(testIDs(t), func(id string, onExit func(int)) (*pane, error) {
		sh, err := shell.New(t.TempDir())
		if err != nil {
			return nil, err
		}
		paneID := id
		sh.SetDirectTransferHandler(func(offer shell.DirectTransferOffer) {
			if v := viewRef.Load(); v != nil {
				v.handleDirectTransfer(paneID, offer)
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		rp := &realRemotePane{
			sh:       sh,
			sendCh:   make(chan []byte, 64),
			stopSend: make(chan struct{}),
			readDone: make(chan struct{}),
		}
		sh.SetSender(func(p []byte) {
			cp := append([]byte(nil), p...)
			select {
			case rp.sendCh <- cp:
			case <-rp.stopSend:
			}
		})
		go func() {
			for {
				select {
				case data := <-rp.sendCh:
					_, _ = sh.Write(data)
				case <-rp.stopSend:
					return
				}
			}
		}()
		go func() {
			defer close(rp.readDone)
			_, _ = io.Copy(lockedWriter{mu: &rp.mu, w: &rp.screen}, sh)
		}()
		p := &pane{id: id, ctx: ctx, cancel: cancel, view: &controlView{control: sh}, closeFn: rp.close}
		p.target = controller{Session: sh, pane: p}
		rp.pane = p
		remMu.Lock()
		remotes = append(remotes, rp)
		remMu.Unlock()
		return p, nil
	})
	t.Cleanup(ws.shutdown)
	ws.transferAfter = func(d time.Duration, fn func()) func() {
		ft := &fakeTimer{dur: d, fn: fn}
		timerMu.Lock()
		timers = append(timers, ft)
		timerMu.Unlock()
		return func() {
			timerMu.Lock()
			ft.stopped = true
			timerMu.Unlock()
		}
	}

	c1, err := ws.NewTab(true)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ws.NewTab(false)
	if err != nil {
		t.Fatal(err)
	}
	s1, s2 := c1.SessionID, c2.SessionID

	// 启动未接入的隔离交互式 Bash（不调用 Attach，保持 remote: none）。
	remoteWorkDir := t.TempDir()
	for i, rp := range remotes {
		dl := time.Now().Add(5 * time.Second)
		for time.Now().Before(dl) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			res := rp.sh.Execute(ctx, "true")
			cancel()
			if res.Output != nil {
				_ = res.Output.Close()
				_ = os.Remove(res.Output.Name())
			}
			if res.Err == nil && res.ExitCode == 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		_ = rp.sh.ReleaseControl()

		launcher := filepath.Join(t.TempDir(), fmt.Sprintf("direct-%d.sh", i+1))
		body := fmt.Sprintf("#!/bin/sh\ncd '%s'\nexport PATH='%s:/usr/bin:/bin'\nexport PS1='DIR_%d> '\nprintf 'DIR_BOOT_%d\\n'\nexec /bin/bash --noprofile --norc -i\n", remoteWorkDir, toolDir, i+1, i+1)
		if err := os.WriteFile(launcher, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := rp.sh.Write([]byte(launcher + "\r")); err != nil {
			t.Fatal(err)
		}
		rp.waitScreen(t, fmt.Sprintf("DIR_BOOT_%d", i+1), 6*time.Second)
		rp.waitScreen(t, fmt.Sprintf("DIR_%d> ", i+1), 5*time.Second)
		if rp.sh.SessionDiagnostic().Remote != "none" {
			t.Fatalf("应保持 remote: none，实际 %+v", rp.sh.SessionDiagnostic())
		}
	}

	localWork := t.TempDir()
	uploadSrc := filepath.Join(localWork, "直传样本 a .bin ")
	sample := all256BytesSample(16) // 4096 字节全字节值样本
	if err := os.WriteFile(uploadSrc, sample, 0600); err != nil {
		t.Fatal(err)
	}
	dlFolder := filepath.Join(localWork, "downloads")
	if err := os.Mkdir(dlFolder, 0700); err != nil {
		t.Fatal(err)
	}

	var respMu sync.Mutex
	var nextUpPath string
	var nextUpOK bool
	var nextDlDir string
	var nextDlOK bool
	var gateMu sync.Mutex
	dialogGate := make(chan struct{})
	close(dialogGate)
	dialogCh := make(chan string, 8)

	view := &workspaceView{
		workspace: ws,
		update:    func(fn func()) { fn() },
		dialogs: fileDialogHooks{
			pickUploadFile: func(title string) (string, bool, error) {
				dialogCh <- "upload"
				gateMu.Lock()
				g := dialogGate
				gateMu.Unlock()
				<-g
				respMu.Lock()
				p, ok := nextUpPath, nextUpOK
				respMu.Unlock()
				return p, ok, nil
			},
			pickDownloadDir: func(title string) (string, bool, error) {
				dialogCh <- "download_dir"
				gateMu.Lock()
				g := dialogGate
				gateMu.Unlock()
				<-g
				respMu.Lock()
				p, ok := nextDlDir, nextDlOK
				respMu.Unlock()
				return p, ok, nil
			},
		},
	}
	ws.onDirectTransfer = view.handleDirectTransfer
	viewRef.Store(view)

	waitDialog := func(want string) {
		t.Helper()
		select {
		case got := <-dialogCh:
			if got != want {
				t.Fatalf("弹窗类型 = %q，期望 %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("等待 %s 选择框超时", want)
		}
	}
	waitDirectDone := func(p *pane, label string) control.TransferResult {
		t.Helper()
		dl := time.Now().Add(20 * time.Second)
		for time.Now().Before(dl) {
			ws.mu.Lock()
			pr := p.transferProgress
			ws.mu.Unlock()
			if pr != nil {
				pr.mu.Lock()
				done, res := pr.done, pr.result
				pr.mu.Unlock()
				if done {
					return res
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("等待 %s 完成超时", label)
		return control.TransferResult{}
	}

	// 2. 免接入上传（期间切换标签到 s2 不改目标窗格 s1）：输入 rz -> 选文件 -> 真实发送到远端目录 -> 10s 自动关闭。
	respMu.Lock()
	nextUpPath, nextUpOK = uploadSrc, true
	respMu.Unlock()
	gateMu.Lock()
	dialogGate = make(chan struct{})
	gUp := dialogGate
	gateMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("rz\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("upload")
	if err := ws.FocusSession(s2); err != nil {
		t.Fatal(err)
	}
	close(gUp)
	upRes := waitDirectDone(remotes[0].pane, "免接入上传")
	if !upRes.Success || upRes.Channel != "zmodem_direct" || upRes.PublishStatus != control.PublishSent || upRes.TargetSHA256 != "" || !upRes.AutoDismissEligible() {
		t.Fatalf("免接入上传结果异常: %+v", upRes)
	}
	gotUploaded, err := os.ReadFile(filepath.Join(remoteWorkDir, "直传样本 a .bin "))
	if err != nil || !bytes.Equal(gotUploaded, sample) {
		t.Fatalf("免接入上传远端文件内容校验失败: err=%v len=%d", err, len(gotUploaded))
	}
	// 验证免接入上传成功已注册 10s 计时器，到期后自动关闭。
	timerMu.Lock()
	if len(timers) != 1 || timers[0].dur != 10*time.Second || timers[0].stopped {
		timerMu.Unlock()
		t.Fatalf("免接入上传成功应注册 10s 自动关闭计时器: %+v", timers)
	}
	tUp := timers[0]
	timerMu.Unlock()
	tUp.fn()
	ws.mu.Lock()
	if remotes[0].pane.transferProgress != nil {
		ws.mu.Unlock()
		t.Fatal("免接入上传 10s 到期后应自动关闭提示")
	}
	ws.mu.Unlock()
	// 验证上传后无需人工按 Ctrl+X 即可继续输入命令（匹配唯一计算结果而非回显）。
	if _, err := remotes[0].sh.Write([]byte("printf 'DIRECT_UP_RES_%d\\n' $((10+5))\r")); err != nil {
		t.Fatal(err)
	}
	remotes[0].waitScreen(t, "DIRECT_UP_RES_15", 5*time.Second)

	// 3. 免接入下载（选择文件夹，原名含中文与尾空格）+ 同名覆盖拒绝/确认 UI 卡片。
	if err := ws.FocusSession(s1); err != nil {
		t.Fatal(err)
	}
	respMu.Lock()
	nextDlDir, nextDlOK = dlFolder, true
	respMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("sz '直传样本 a .bin '\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("download_dir")
	dlRes := waitDirectDone(remotes[0].pane, "免接入首次下载")
	wantSaved := filepath.Join(dlFolder, "直传样本 a .bin ")
	if !dlRes.Success || dlRes.PublishStatus != control.PublishPublished || dlRes.Target.Path != wantSaved || dlRes.SourceSHA256 != "" || !dlRes.AutoDismissEligible() {
		t.Fatalf("免接入下载终态异常: %+v", dlRes)
	}
	if got, err := os.ReadFile(wantSaved); err != nil || !bytes.Equal(got, sample) {
		t.Fatalf("免接入下载落盘内容不符: err=%v", err)
	}
	// 关闭首次成功提示，准备测试同名冲突 UI 确认（先拒绝再允许）。
	timerMu.Lock()
	tDl := timers[len(timers)-1]
	timerMu.Unlock()
	tDl.fn()

	// 先将目标文件改写成哨兵内容，验证同名拒绝时保留哨兵内容。
	if err := os.WriteFile(wantSaved, []byte("SENTINEL_KEEP"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := remotes[0].sh.Write([]byte("sz '直传样本 a .bin '\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("download_dir")
	// 等待 paneOverwriteConfirm 挂载到窗格。
	ovDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(ovDeadline) {
		ws.mu.Lock()
		hasOv := remotes[0].pane.overwriteConfirm != nil
		ws.mu.Unlock()
		if hasOv {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	tester := ui.NewTester(func(c *ui.Context) {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		view.viewPaneTransfer(c, remotes[0].pane)
	}, 640, 360)
	tester.Frame()
	if !tester.HasText("目标文件已存在，是否覆盖？") || !tester.HasText(wantSaved) {
		t.Fatalf("同名冲突未展示完整目标路径确认卡片: %v", tester.Texts())
	}
	if err := tester.Click("取消"); err != nil {
		t.Fatalf("点击取消覆盖失败: %v", err)
	}
	tester.Frame()
	declinedRes := waitDirectDone(remotes[0].pane, "同名拒绝覆盖")
	if declinedRes.Success || declinedRes.PublishStatus != control.PublishNotPublished || declinedRes.AutoDismissEligible() {
		t.Fatalf("拒绝覆盖不应报成功也不应启动 10s 自动关闭: %+v", declinedRes)
	}
	if got, _ := os.ReadFile(wantSaved); string(got) != "SENTINEL_KEEP" {
		t.Fatalf("拒绝覆盖后原文件被篡改: %q", got)
	}

	// 清除拒绝结果后再次下载，这次点击“覆盖保存”应原子替换。
	ws.mu.Lock()
	if remotes[0].pane.transferProgress != nil {
		remotes[0].pane.transferProgress.dismiss()
		remotes[0].pane.transferProgress = nil
	}
	ws.mu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("sz '直传样本 a .bin '\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("download_dir")
	ovDeadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(ovDeadline) {
		ws.mu.Lock()
		hasOv := remotes[0].pane.overwriteConfirm != nil
		ws.mu.Unlock()
		if hasOv {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	tester.Frame()
	if err := tester.Click("覆盖保存"); err != nil {
		t.Fatalf("点击覆盖保存失败: %v", err)
	}
	tester.Frame()
	overwriteRes := waitDirectDone(remotes[0].pane, "同名确认覆盖")
	if !overwriteRes.Success || overwriteRes.PublishStatus != control.PublishPublished || !overwriteRes.AutoDismissEligible() {
		t.Fatalf("确认覆盖应原子替换并满足自动关闭: %+v", overwriteRes)
	}
	if got, _ := os.ReadFile(wantSaved); !bytes.Equal(got, sample) {
		t.Fatalf("确认覆盖后内容不符: len=%d", len(got))
	}

	// 4. 验证选择超时作废后迟到选择回调绝不启动传输，且向用户展示可见过期原因（非静默丢弃），且原终端可续输唯一输出命令。
	ws.mu.Lock()
	if remotes[1].pane.transferProgress != nil {
		remotes[1].pane.transferProgress.dismiss()
		remotes[1].pane.transferProgress = nil
	}
	ws.mu.Unlock()
	remotes[1].sh.SetDirectSelectionTimeout(120 * time.Millisecond)
	gateMu.Lock()
	dialogGate = make(chan struct{})
	gTimeout := dialogGate
	gateMu.Unlock()
	if _, err := remotes[1].sh.Write([]byte("rz\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("upload")
	time.Sleep(250 * time.Millisecond) // 等待选择超时自动取消远端 rz
	close(gTimeout)                    // 模拟迟到的选择框返回
	lateRes := waitDirectDone(remotes[1].pane, "迟到选择可见错误")
	if lateRes.Success || lateRes.Reason != "offer_expired" || lateRes.AutoDismissEligible() {
		t.Fatalf("握手超时作废后迟到的选择结果应展示可见错误且不得启动传输: %+v", lateRes)
	}
	if _, err := remotes[1].sh.Write([]byte("printf 'TO_RES_%d\\n' $((100+23))\r")); err != nil {
		t.Fatal(err)
	}
	remotes[1].waitScreen(t, "TO_RES_123", 5*time.Second)

	// 4b. 若旧选择框超时后同一窗格已启动更新的传输进度/结果，旧选择框迟到返回的 offer_expired 绝不能覆盖新进度。
	ws.mu.Lock()
	if remotes[1].pane.transferProgress != nil {
		remotes[1].pane.transferProgress.dismiss()
		remotes[1].pane.transferProgress = nil
	}
	ws.mu.Unlock()
	gateMu.Lock()
	dialogGate = make(chan struct{})
	gStale := dialogGate
	gateMu.Unlock()
	if _, err := remotes[1].sh.Write([]byte("rz\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("upload")
	time.Sleep(250 * time.Millisecond) // 旧选择框已超时作废
	// 在旧对话框返回之前，该窗格启动了更新的传输进度。
	newerProg := newPaneTransferProgress(control.TransferDownload, func() {})
	ws.attachPaneProgress([]*boundEndpoint{{id: s2, pane: remotes[1].pane}}, newerProg)
	close(gStale) // 释放旧选择框回调，触发 runDirectUpload offer_expired
	time.Sleep(150 * time.Millisecond)
	ws.mu.Lock()
	curProg := remotes[1].pane.transferProgress
	ws.mu.Unlock()
	if curProg != newerProg {
		t.Fatalf("旧选择框迟到的 offer_expired 覆盖了窗格上更新的传输进度: got=%v want=%v", curProg, newerProg)
	}
	ws.mu.Lock()
	remotes[1].pane.transferProgress = nil
	ws.mu.Unlock()

	// 5. 验证已接入/右键下载确认卡片：修改源路径同步更新目标预览、默认同名拒绝及拒绝链接/越界。
	symDir := filepath.Join(localWork, "sym-dir")
	if err := os.Symlink(dlFolder, symDir); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAttachedDownloadLocalPath(symDir, "/srv/dsh.png"); err == nil {
		t.Fatal("接收文件夹为符号链接时必须拒绝")
	}
	if got, err := resolveAttachedDownloadLocalPath(dlFolder, "/srv/sub/dsh.png"); err != nil || got != filepath.Join(dlFolder, "dsh.png") {
		t.Fatalf("正常文件夹拼接原名失败: got=%q err=%v", got, err)
	}
	// 动态修改源路径更新预览 & 同名警告展示。
	dummyConf := &paneTransferConfirm{
		pane:       remotes[0].pane,
		sessionID:  s1,
		direction:  control.TransferDownload,
		localDir:   dlFolder,
		remotePath: "/srv/直传样本 a .bin ",
	}
	ws.mu.Lock()
	remotes[0].pane.transferProgress = nil
	remotes[0].pane.transferConfirm = dummyConf
	ws.mu.Unlock()
	tester.Frame()
	if !tester.HasText("目标保存路径: "+wantSaved) || !tester.HasText("目标文件已存在") {
		t.Fatalf("下载确认卡片未展示实时目标路径预览或同名警告: %v", tester.Texts())
	}
	// 修改源路径后预览立即同步更新。
	dummyConf.remotePath = "/srv/renamed.png"
	tester.Frame()
	if !tester.HasText("目标保存路径: " + filepath.Join(dlFolder, "renamed.png")) {
		t.Fatalf("修改远端源路径后目标预览未同步更新: %v", tester.Texts())
	}
	ws.mu.Lock()
	remotes[0].pane.transferConfirm = nil
	ws.mu.Unlock()
}
