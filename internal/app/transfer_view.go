// 本文件绘制窗格内文件传输确认表单、进度条、取消按钮与结果提示。
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"
	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
	"whos-typing/internal/shell"
)

type fileDialogHooks struct {
	pickUploadFile  func(title string) (string, bool, error)
	pickDownloadDir func(title string) (string, bool, error)
}

// paneTransferConfirm 表示用户在窗格主动发起传输后的路径与覆盖确认状态。
type paneTransferConfirm struct {
	pane            *pane
	sessionID       string
	direction       string
	localPath       string // 上传时为所选本地单文件
	localDir        string // 下载时为所选本地接收文件夹
	remotePath      string
	overwrite       bool
	binding         shell.TransferBinding
	initialIdentity hostidentity.Identity
	errMessage      string
	closed          bool
}

// paneOverwriteConfirm 表示免接入下载校验完成后遇到同名目标文件时的明确覆盖确认。
type paneOverwriteConfirm struct {
	targetPath string
	done       chan bool
	once       sync.Once
}

func (c *paneOverwriteConfirm) resolve(allow bool) {
	if c == nil {
		return
	}
	c.once.Do(func() {
		c.done <- allow
		close(c.done)
	})
}

// paneTransferProgress 追踪窗格正在进行或刚结束的传输进度（由传输协程更新、UI 线程读取）。
type paneTransferProgress struct {
	mu               sync.Mutex
	direction        string
	phase            string
	sourcePath       string
	targetPath       string
	sourcePerms      string
	targetPerms      string
	totalBytes       int64
	transferredBytes int64
	retransmits      int
	message          string
	done             bool
	dismissed        bool
	result           control.TransferResult
	cancel           context.CancelFunc
	stopAutoDismiss  func()
}

func newPaneTransferProgress(direction string, cancel context.CancelFunc) *paneTransferProgress {
	return &paneTransferProgress{
		direction: direction,
		phase:     "preflight",
		message:   "正在预检两端环境…",
		cancel:    cancel,
	}
}

func (p *paneTransferProgress) applyEvent(ev control.TransferEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ev.Phase != "" {
		p.phase = ev.Phase
	}
	if ev.Source != nil {
		if ev.Source.Path != "" {
			p.sourcePath = ev.Source.Path
		}
		if ev.Source.Permissions != "" {
			p.sourcePerms = ev.Source.Permissions
		}
	}
	if ev.Target != nil {
		if ev.Target.Path != "" {
			p.targetPath = ev.Target.Path
		}
		if ev.Target.Permissions != "" {
			p.targetPerms = ev.Target.Permissions
		}
	}
	if ev.TotalBytes > 0 {
		p.totalBytes = ev.TotalBytes
	}
	// 仅在 transferring/verifying 阶段更新有效已传字节数，避免 publishing/cleaning 缺省 0 重置进度。
	if ev.Phase == "transferring" || (ev.Phase == "verifying" && ev.TransferredBytes > 0) {
		p.transferredBytes = ev.TransferredBytes
		p.retransmits = ev.Retransmits
	}
	if ev.Message != "" {
		p.message = ev.Message
	}
}

func (p *paneTransferProgress) finish(res control.TransferResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = true
	p.phase = res.Phase
	p.result = res
	if res.Source.Path != "" {
		p.sourcePath = res.Source.Path
	}
	if res.Source.Permissions != "" {
		p.sourcePerms = res.Source.Permissions
	}
	if res.Target.Path != "" {
		p.targetPath = res.Target.Path
	}
	if res.Target.Permissions != "" {
		p.targetPerms = res.Target.Permissions
	}
	if res.FileBytes > 0 || p.totalBytes == 0 {
		p.totalBytes = res.FileBytes
	}
	if res.Success {
		p.transferredBytes = res.FileBytes
	}
	p.message = res.Message
}

func (p *paneTransferProgress) requestCancel() {
	p.mu.Lock()
	cancel := p.cancel
	p.message = "正在取消传输…"
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (p *paneTransferProgress) setAutoDismissStop(stop func()) {
	p.mu.Lock()
	if p.dismissed {
		p.mu.Unlock()
		if stop != nil {
			stop()
		}
		return
	}
	old := p.stopAutoDismiss
	p.stopAutoDismiss = stop
	p.mu.Unlock()
	if old != nil {
		old()
	}
}

func (p *paneTransferProgress) cancelAutoDismiss() {
	p.mu.Lock()
	stop := p.stopAutoDismiss
	p.stopAutoDismiss = nil
	p.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (p *paneTransferProgress) dismiss() {
	p.mu.Lock()
	p.dismissed = true
	stop := p.stopAutoDismiss
	p.stopAutoDismiss = nil
	p.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// startPaneTransfer 供锁外调用方发起 GUI 文件传输。
func (v *workspaceView) startPaneTransfer(paneID, direction string) {
	w := v.workspace
	if w == nil || paneID == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	v.startPaneTransferLocked(paneID, direction)
}

// startPaneTransferLocked 由已持有 w.mu 的视图回调（如窗格右键菜单）同步调用，
// 避免同锁重入死锁，并在弹出选择器前原子捕获目标窗格、Shell 实例及远端接入代次。
func (v *workspaceView) startPaneTransferLocked(paneID, direction string) {
	v.startPaneTransferWithPromptLocked(paneID, direction, "", "", "")
}

// handlePromptTransfer 响应用户在已接入远端交互式 Bash 提示符主动输入的 rz / sz 命令，
// 经 v.update 切回 UI 线程持锁核验接入代次、同步更新提示消息并打开系统文件选择/保存框。
func (v *workspaceView) handlePromptTransfer(paneID string, req shell.PromptTransferRequest) {
	w := v.workspace
	if w == nil || paneID == "" || req.RemoteToken == "" {
		return
	}
	run := func() {
		w.mu.Lock()
		v.startPaneTransferWithPromptLocked(paneID, req.Direction, req.RemoteToken, req.RemoteCWD, req.RemoteArg)
		w.mu.Unlock()
	}
	if v.update != nil {
		v.update(run)
	} else {
		run()
	}
}

// handleDirectTransfer 响应未接入 Bash 的窗格中由人工 rz / sz 触发的有效 ZMODEM 握手，
// 经 v.update 在 UI 线程检查窗格互斥后直接打开本地单文件或文件夹选择器。
func (v *workspaceView) handleDirectTransfer(paneID string, offer shell.DirectTransferOffer) {
	w := v.workspace
	if w == nil || paneID == "" || offer.Token == "" {
		return
	}
	run := func() {
		w.mu.Lock()
		p, sh, err := w.resolveTransferPaneLocked(paneID)
		if err != nil {
			w.mu.Unlock()
			return
		}
		if p.transferConfirm != nil || p.overwriteConfirm != nil || (p.transferProgress != nil && !p.transferProgress.isDoneOrDismissed()) {
			v.message = fmt.Sprintf("会话 %s 已有进行中的文件传输或确认框", paneID)
			w.mu.Unlock()
			go sh.CancelDirectOffer(offer.Token)
			return
		}
		offerGen := p.transferGen
		pickUpload := v.dialogs.pickUploadFile
		pickDir := v.dialogs.pickDownloadDir
		w.mu.Unlock()

		go func() {
			if offer.Direction == control.TransferUpload {
				if pickUpload == nil {
					v.report(errors.New("当前环境未配置文件选择对话框"))
					sh.CancelDirectOffer(offer.Token)
					return
				}
				localPath, ok, pickErr := pickUpload("选择要上传的单个本地文件")
				if pickErr != nil {
					v.report(pickErr)
					sh.CancelDirectOffer(offer.Token)
					return
				}
				if !ok || localPath == "" {
					sh.CancelDirectOffer(offer.Token)
					return
				}
				w.runDirectUpload(p, sh, offer.Token, localPath, offerGen)
				return
			}
			if pickDir == nil {
				v.report(errors.New("当前环境未配置文件夹选择对话框"))
				sh.CancelDirectOffer(offer.Token)
				return
			}
			destDir, ok, pickErr := pickDir("选择下载文件的接收文件夹")
			if pickErr != nil {
				v.report(pickErr)
				sh.CancelDirectOffer(offer.Token)
				return
			}
			if !ok || destDir == "" {
				sh.CancelDirectOffer(offer.Token)
				return
			}
			confirmOverwrite := func(cCtx context.Context, fullPath string) (bool, error) {
				ov := &paneOverwriteConfirm{targetPath: fullPath, done: make(chan bool, 1)}
				attach := func() {
					w.mu.Lock()
					if w.panes[paneID] == p && !w.stopping {
						p.overwriteConfirm = ov
					} else {
						ov.resolve(false)
					}
					w.mu.Unlock()
				}
				if v.update != nil {
					v.update(attach)
				} else {
					attach()
				}
				cleanup := func() {
					w.mu.Lock()
					if p.overwriteConfirm == ov {
						p.overwriteConfirm = nil
					}
					w.mu.Unlock()
				}
				defer func() {
					if v.update != nil {
						v.update(cleanup)
					} else {
						cleanup()
					}
				}()
				var paneDone <-chan struct{}
				if p.ctx != nil {
					paneDone = p.ctx.Done()
				}
				select {
				case allow := <-ov.done:
					return allow, nil
				case <-cCtx.Done():
					ov.resolve(false)
					return false, cCtx.Err()
				case <-paneDone:
					ov.resolve(false)
					return false, errors.New("目标窗格已关闭")
				}
			}
			w.runDirectDownload(p, sh, offer.Token, destDir, confirmOverwrite, offerGen)
		}()
	}
	if v.update != nil {
		v.update(run)
	} else {
		run()
	}
}

func (v *workspaceView) startPaneTransferWithPromptLocked(paneID, direction, expectToken, promptCWD, promptArg string) {
	w := v.workspace
	if w == nil || paneID == "" {
		return
	}
	p, sh, err := w.resolveTransferPaneLocked(paneID)
	var binding shell.TransferBinding
	var idSnap hostidentity.Identity
	if err == nil {
		if p.transferConfirm != nil || p.overwriteConfirm != nil || (p.transferProgress != nil && !p.transferProgress.isDoneOrDismissed()) {
			err = fmt.Errorf("会话 %s 已有进行中的文件传输或确认框", paneID)
		} else {
			binding, idSnap, err = sh.CaptureTransferBinding()
		}
	}
	if err == nil && expectToken != "" && binding.RemoteToken != expectToken {
		err = fmt.Errorf("会话 %s 的远端接入代次已变化，已拒绝打开文件选择框", paneID)
	}
	if err != nil {
		v.message = err.Error()
		return
	}

	remoteCWD := ""
	if strings.HasPrefix(promptCWD, "/") {
		remoteCWD = promptCWD
	} else if strings.HasPrefix(idSnap.CWD, "/") {
		remoteCWD = idSnap.CWD
	}

	presetDownloadRemote := ""
	presetErr := ""
	if direction == control.TransferDownload && promptArg != "" {
		presetDownloadRemote = resolvePromptDownloadRemotePath(remoteCWD, promptArg)
		if presetDownloadRemote != "" {
			if vErr := control.ValidateRemotePath(presetDownloadRemote); vErr != nil {
				presetErr = vErr.Error()
			}
		}
	}

	pickUpload := v.dialogs.pickUploadFile
	pickDir := v.dialogs.pickDownloadDir
	go func() {
		var pickedPath string
		var ok bool
		var pickErr error
		if direction == control.TransferUpload {
			if pickUpload == nil {
				v.report(fmt.Errorf("当前环境未配置文件选择对话框"))
				return
			}
			pickedPath, ok, pickErr = pickUpload("选择要上传的单个本地文件")
		} else {
			if pickDir == nil {
				v.report(fmt.Errorf("当前环境未配置文件夹选择对话框"))
				return
			}
			pickedPath, ok, pickErr = pickDir("选择下载文件的接收文件夹")
		}
		if pickErr != nil {
			v.report(pickErr)
			return
		}
		if !ok || pickedPath == "" {
			return
		}
		// 选择框返回后先核对原绑定代次与身份，若选择期间已重连或失活则直接中止且不挂载到新会话。
		curBinding, curID, bindErr := binding.Session.CaptureTransferBinding()
		if bindErr != nil || curBinding.RemoteToken != binding.RemoteToken ||
			(binding.Hostname != "" && curID.Hostname != "" && !strings.EqualFold(binding.Hostname, curID.Hostname)) ||
			(binding.User != "" && curID.User != "" && binding.User != curID.User) {
			v.report(fmt.Errorf("目标会话 %s 的远端绑定已失效或变化，已取消本次传输", paneID))
			return
		}

		confirm := &paneTransferConfirm{
			pane:            p,
			sessionID:       paneID,
			direction:       direction,
			overwrite:       false,
			binding:         binding,
			initialIdentity: idSnap,
			errMessage:      presetErr,
		}
		if direction == control.TransferUpload {
			confirm.localPath = pickedPath
			confirm.remotePath = suggestRemotePath(remoteCWD, pickedPath)
		} else {
			confirm.localDir = pickedPath
			confirm.remotePath = presetDownloadRemote
		}
		apply := func() {
			w.mu.Lock()
			if w.panes[paneID] == p && !w.stopping {
				p.transferConfirm = confirm
			}
			w.mu.Unlock()
		}
		if v.update != nil {
			v.update(apply)
		} else {
			apply()
		}
	}()
}

// resolvePromptDownloadRemotePath 按远端工作目录拼接 sz 路径，支持常见 ./file，
// 保留合法文件名（含结尾空格），不经 path.Join 静默折叠 .. 或剥离尾斜杠。
func resolvePromptDownloadRemotePath(remoteCWD, arg string) string {
	if arg == "" {
		return ""
	}
	if strings.HasPrefix(arg, "/") {
		return arg
	}
	rel := arg
	for strings.HasPrefix(rel, "./") {
		rel = rel[2:]
	}
	if rel == "" || rel == "." {
		return ""
	}
	if !strings.HasPrefix(remoteCWD, "/") {
		return ""
	}
	return strings.TrimRight(remoteCWD, "/") + "/" + rel
}

func suggestRemotePath(remoteCWD, localPath string) string {
	base := filepath.Base(localPath)
	if !strings.HasPrefix(remoteCWD, "/") || base == "" || base == "." || base == "/" {
		return ""
	}
	return strings.TrimRight(remoteCWD, "/") + "/" + base
}

// resolveAttachedDownloadLocalPath 按所选接收文件夹和已校验的远端源路径动态计算本地保存路径，
// 自动保留原文件名（含中文与结尾空格），拒绝符号链接、非目录及越界路径。
func resolveAttachedDownloadLocalPath(localDir, remotePath string) (string, error) {
	if err := control.ValidateRemotePath(remotePath); err != nil {
		return "", err
	}
	if localDir == "" {
		return "", errors.New("本地接收文件夹不能为空")
	}
	for i := 0; i < len(localDir); i++ {
		if localDir[i] == 0 || localDir[i] < 0x20 || localDir[i] == 0x7f {
			return "", errors.New("本地接收文件夹路径包含非法控制字符")
		}
	}
	dinfo, err := os.Lstat(localDir)
	if err != nil {
		return "", fmt.Errorf("本地接收文件夹不可访问: %w", err)
	}
	if dinfo.Mode()&os.ModeSymlink != 0 || !dinfo.IsDir() {
		return "", fmt.Errorf("本地接收路径不是有效文件夹或为符号链接: %s", localDir)
	}
	base := path.Base(remotePath)
	if base == "" || base == "." || base == ".." || base == "/" || strings.ContainsAny(base, `/\`) {
		return "", fmt.Errorf("远端源文件名非法: %q", base)
	}
	finalPath := filepath.Join(localDir, base)
	if filepath.Dir(finalPath) != filepath.Clean(localDir) {
		return "", fmt.Errorf("目标保存路径越出所选文件夹: %s", finalPath)
	}
	if err := control.ValidateLocalPath(finalPath); err != nil {
		return "", err
	}
	return finalPath, nil
}

func (p *paneTransferProgress) isDoneOrDismissed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done || p.dismissed
}

func (v *workspaceView) submitPaneTransfer(confirm *paneTransferConfirm) {
	if confirm == nil || confirm.closed {
		return
	}
	remotePath := confirm.remotePath
	if err := control.ValidateRemotePath(remotePath); err != nil {
		confirm.errMessage = err.Error()
		return
	}
	localPath := confirm.localPath
	if confirm.direction == control.TransferDownload {
		resolved, err := resolveAttachedDownloadLocalPath(confirm.localDir, remotePath)
		if err != nil {
			confirm.errMessage = err.Error()
			return
		}
		if info, statErr := os.Lstat(resolved); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				confirm.errMessage = fmt.Sprintf("目标位置已存在符号链接或非普通文件，拒绝覆盖: %s", resolved)
				return
			}
			if !confirm.overwrite {
				confirm.errMessage = fmt.Sprintf("目标文件已存在（未勾选允许覆盖）: %s", resolved)
				return
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			confirm.errMessage = fmt.Sprintf("检查目标文件失败: %v", statErr)
			return
		}
		localPath = resolved
	} else if err := control.ValidateLocalPath(localPath); err != nil {
		confirm.errMessage = err.Error()
		return
	}
	w := v.workspace
	p := w.panes[confirm.sessionID]
	if p == nil || p != confirm.pane {
		confirm.errMessage = "目标窗格已关闭或绑定已失效，未启动传输"
		return
	}
	curBinding, curID, err := confirm.binding.Session.CaptureTransferBinding()
	if err != nil || curBinding.RemoteToken != confirm.binding.RemoteToken {
		confirm.errMessage = "目标远端绑定已失效、重连或未就绪，未启动传输"
		return
	}
	if confirm.binding.Hostname != "" && curID.Hostname != "" && !strings.EqualFold(confirm.binding.Hostname, curID.Hostname) {
		confirm.errMessage = fmt.Sprintf("远端主机身份已变化（%s -> %s），已拒绝启动", confirm.binding.Hostname, curID.Hostname)
		return
	}
	if confirm.binding.User != "" && curID.User != "" && confirm.binding.User != curID.User {
		confirm.errMessage = fmt.Sprintf("远端用户身份已变化（%s -> %s），已拒绝启动", confirm.binding.User, curID.User)
		return
	}

	expectHost := ""
	if confirm.initialIdentity.Hostname != "" {
		expectHost = confirm.initialIdentity.Hostname
	} else if len(confirm.initialIdentity.IPs) > 0 {
		expectHost = confirm.initialIdentity.IPs[0]
	}

	req := control.TransferRequest{
		Direction:  confirm.direction,
		SessionID:  confirm.sessionID,
		LocalPath:  localPath,
		RemotePath: remotePath,
		ExpectHost: expectHost,
		Overwrite:  confirm.overwrite,
	}
	bindingCopy := confirm.binding
	targetPane := confirm.pane
	confirm.closed = true
	if p.transferConfirm == confirm {
		p.transferConfirm = nil
	}
	go func() {
		_ = w.runTransferWithBinding(context.Background(), req, false, targetPane, &bindingCopy, nil)
	}()
}

func (v *workspaceView) viewPaneTransfer(c *ui.Context, p *pane) {
	if p.overwriteConfirm != nil {
		v.viewOverwriteConfirm(c, p, p.overwriteConfirm)
		return
	}
	if p.transferConfirm != nil && !p.transferConfirm.closed {
		v.viewTransferConfirm(c, p, p.transferConfirm)
		return
	}
	if p.transferProgress != nil {
		v.viewTransferProgress(c, p, p.transferProgress)
	}
}

func (v *workspaceView) viewOverwriteConfirm(c *ui.Context, p *pane, ov *paneOverwriteConfirm) {
	bg := ui.Hex("#f2f4f7")
	warnColor := ui.Hex("#b85c00")
	if c.Theme().Dark {
		bg = ui.Hex("#242931")
		warnColor = ui.Hex("#ffb366")
	}
	ui.Column(c.Key("transfer-overwrite-confirm-"+p.id)).Attach(ui.AnchorTop, ui.AnchorTop).Top(8).
		WidthPercent(95).MaxWidth(540).Padding(10).Gap(6).Radius(10).Background(bg).
		Children(func() {
			ui.Text(c, "目标文件已存在，是否覆盖？").Bold().TextColor(warnColor)
			ui.Text(c, fmt.Sprintf("目标保存路径: %s", ov.targetPath)).FontSize(12)
			ui.Text(c, "默认不覆盖；取消将保留原文件并删除本次临时文件。").FontSize(11)
			ui.Row(c).Gap(8).Children(func() {
				if ui.Button(c.Key("transfer-overwrite-yes-"+p.id), "覆盖保存").KeepFocus().Clicked() {
					ov.resolve(true)
					if p.overwriteConfirm == ov {
						p.overwriteConfirm = nil
					}
				}
				if ui.Button(c.Key("transfer-overwrite-no-"+p.id), "取消").KeepFocus().Clicked() {
					ov.resolve(false)
					if p.overwriteConfirm == ov {
						p.overwriteConfirm = nil
					}
				}
			})
		})
}

func (v *workspaceView) viewTransferConfirm(c *ui.Context, p *pane, confirm *paneTransferConfirm) {
	bg := ui.Hex("#f2f4f7")
	errColor := ui.Hex("#cc3333")
	warnColor := ui.Hex("#b85c00")
	if c.Theme().Dark {
		bg = ui.Hex("#242931")
		errColor = ui.Hex("#ff8080")
		warnColor = ui.Hex("#ffb366")
	}
	title := "确认上传文件到远端"
	permDesc := "权限: 读取本地源文件 -> 远端目标目录可进入可写、创建 0700 临时目录并原子发布"
	if confirm.direction == control.TransferDownload {
		title = "确认从远端下载文件"
		permDesc = "权限: 读取远端源文件并执行 sz/校验工具 -> 本地接收文件夹可写、创建 0700 临时目录并原子发布"
	}
	hostDesc := "待实时核验"
	if confirm.initialIdentity.Hostname != "" {
		hostDesc = confirm.initialIdentity.Hostname
		if confirm.initialIdentity.User != "" {
			hostDesc = confirm.initialIdentity.User + "@" + hostDesc
		}
	}
	var targetPreview, collisionWarn string
	if confirm.direction == control.TransferDownload {
		if resolved, err := resolveAttachedDownloadLocalPath(confirm.localDir, confirm.remotePath); err == nil {
			targetPreview = resolved
			if info, statErr := os.Lstat(resolved); statErr == nil {
				if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
					collisionWarn = fmt.Sprintf("目标位置不是普通文件或为符号链接，拒绝覆盖: %s", resolved)
				} else {
					collisionWarn = fmt.Sprintf("目标文件已存在：%s（默认不覆盖，须勾选下方允许覆盖）", resolved)
				}
			}
		}
	}
	ui.Column(c.Key("transfer-confirm-"+p.id)).Attach(ui.AnchorTop, ui.AnchorTop).Top(8).
		WidthPercent(95).MaxWidth(540).Padding(10).Gap(6).Radius(10).Background(bg).
		Children(func() {
			ui.Text(c, fmt.Sprintf("%s（会话 %s）", title, confirm.sessionID)).Bold()
			ui.Text(c, fmt.Sprintf("远端身份: %s（通道: ZMODEM）", hostDesc)).FontSize(12)
			ui.Text(c, permDesc).FontSize(11)
			if confirm.direction == control.TransferDownload {
				ui.Text(c, fmt.Sprintf("接收文件夹: %s", confirm.localDir)).FontSize(12)
				if targetPreview != "" {
					ui.Text(c, fmt.Sprintf("目标保存路径: %s", targetPreview)).FontSize(12)
				} else {
					ui.Text(c, "目标保存路径: 请补全有效的远端绝对文件路径").FontSize(12)
				}
			} else {
				ui.Text(c, fmt.Sprintf("本地路径: %s", confirm.localPath)).FontSize(12)
			}
			ui.Text(c, "远端绝对文件路径:").FontSize(12)
			ui.TextInput(c.Key("transfer-remote-path-"+p.id), &confirm.remotePath).Label("远端文件路径").FillWidth()
			ui.Checkbox(c.Key("transfer-overwrite-"+p.id), &confirm.overwrite, "允许覆盖已存在的目标文件")
			if collisionWarn != "" {
				ui.Text(c, collisionWarn).FontSize(12).TextColor(warnColor)
			}
			if confirm.errMessage != "" {
				ui.Text(c, confirm.errMessage).FontSize(12).TextColor(errColor)
			}
			ui.Row(c).Gap(8).Children(func() {
				if ui.Button(c.Key("transfer-start-"+p.id), "开始传输").KeepFocus().Clicked() {
					v.submitPaneTransfer(confirm)
				}
				if ui.Button(c.Key("transfer-cancel-confirm-"+p.id), "取消").KeepFocus().Clicked() {
					confirm.closed = true
					p.transferConfirm = nil
				}
			})
		})
}

func (v *workspaceView) viewTransferProgress(c *ui.Context, p *pane, st *paneTransferProgress) {
	st.mu.Lock()
	if st.dismissed {
		st.mu.Unlock()
		return
	}
	dir := st.direction
	phase := st.phase
	src := st.sourcePath
	dst := st.targetPath
	srcPerms := st.sourcePerms
	dstPerms := st.targetPerms
	total := st.totalBytes
	transferred := st.transferredBytes
	retrans := st.retransmits
	msg := st.message
	done := st.done
	res := st.result
	st.mu.Unlock()

	bg := ui.Hex("#f2f4f7")
	errColor := ui.Hex("#cc3333")
	if c.Theme().Dark {
		bg = ui.Hex("#242931")
		errColor = ui.Hex("#ff8080")
	}
	phaseLabel := map[string]string{
		"plan":         "准备中",
		"preflight":    "预检中",
		"transferring": "传输中",
		"verifying":    "校验中",
		"publishing":   "发布中",
		"cleaning":     "清理中",
		"done":         "已完成",
	}[phase]
	if phaseLabel == "" {
		phaseLabel = phase
	}

	ui.Column(c.Key("transfer-progress-"+p.id)).Attach(ui.AnchorTop, ui.AnchorTop).Top(8).
		WidthPercent(95).MaxWidth(540).Padding(10).Gap(6).Radius(10).Background(bg).
		Children(func() {
			ui.Text(c, fmt.Sprintf("文件传输（%s · %s）", dir, phaseLabel)).Bold()
			if src != "" || dst != "" {
				ui.Text(c, fmt.Sprintf("%s -> %s", src, dst)).FontSize(12)
			}
			if srcPerms != "" || dstPerms != "" {
				ui.Text(c, fmt.Sprintf("权限: %s | %s", srcPerms, dstPerms)).FontSize(11)
			}
			if !done {
				ratio := -1.0
				if total > 0 {
					ratio = float64(transferred) / float64(total)
					if ratio > 1 {
						ratio = 1
					}
				} else if phase == "transferring" {
					ratio = 1
				}
				ui.Progress(c.Key("transfer-bar-"+p.id), ratio).FillWidth()
				statusText := fmt.Sprintf("已传输 %d / %d 字节", transferred, total)
				if retrans > 0 {
					statusText += fmt.Sprintf("（重传 %d）", retrans)
				}
				ui.Text(c, statusText).FontSize(12)
				if msg != "" {
					ui.Text(c, msg).FontSize(12)
				}
				if ui.Button(c.Key("transfer-abort-"+p.id), "取消传输").KeepFocus().Clicked() {
					st.requestCancel()
				}
			} else {
				if res.Channel == "zmodem_direct" && res.Direction == control.TransferUpload && res.PublishStatus == control.PublishSent {
					ui.Text(c, fmt.Sprintf("状态: 协议发送完成（未核验远端落盘） · 清理状态: %s · 字节数: %d", res.CleanupStatus, res.FileBytes)).FontSize(12)
				} else {
					ui.Text(c, fmt.Sprintf("发布状态: %s · 清理状态: %s · 字节数: %d", res.PublishStatus, res.CleanupStatus, res.FileBytes)).FontSize(12)
				}
				if res.SourceSHA256 != "" {
					ui.Text(c, fmt.Sprintf("源端 SHA-256: %s", res.SourceSHA256)).FontSize(11)
				}
				if res.TargetSHA256 != "" {
					ui.Text(c, fmt.Sprintf("目标 SHA-256: %s", res.TargetSHA256)).FontSize(11)
				}
				if !res.Success && (res.Reason != "" || res.FailedEndpoint != "") {
					ui.Text(c, fmt.Sprintf("失败原因: %s（端点: %s）", res.Reason, res.FailedEndpoint)).FontSize(12).TextColor(errColor)
				}
				if msg != "" {
					ui.Text(c, msg).FontSize(12)
				}
				if res.SuggestedAction != "" {
					ui.Text(c, fmt.Sprintf("核查建议: %s", res.SuggestedAction)).FontSize(11)
				}
				if res.Cleanup != nil && (res.CleanupStatus == control.CleanupFailed || res.CleanupStatus == control.CleanupUnknown) {
					ui.Text(c, fmt.Sprintf("残留路径: %s（请求 %s）", res.Cleanup.TempPath, res.Cleanup.RequestID)).FontSize(11)
					if res.Cleanup.SuggestedAction != "" {
						ui.Text(c, fmt.Sprintf("清理建议: %s", res.Cleanup.SuggestedAction)).FontSize(11)
					}
				}
				if ui.Button(c.Key("transfer-close-"+p.id), "关闭").KeepFocus().Clicked() {
					st.dismiss()
					p.transferProgress = nil
				}
			}
		})
}
