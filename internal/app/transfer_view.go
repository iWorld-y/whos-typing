// 本文件绘制窗格内文件传输确认表单、进度条、取消按钮与结果提示。
package app

import (
	"context"
	"fmt"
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
	pickUploadFile   func(title string) (string, bool, error)
	pickDownloadFile func(title, defaultName string) (string, bool, error)
}

// paneTransferConfirm 表示用户在窗格主动发起传输后的路径与覆盖确认状态。
type paneTransferConfirm struct {
	pane            *pane
	sessionID       string
	direction       string
	localPath       string
	remotePath      string
	overwrite       bool
	binding         shell.TransferBinding
	initialIdentity hostidentity.Identity
	errMessage      string
	closed          bool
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

func (v *workspaceView) startPaneTransferWithPromptLocked(paneID, direction, expectToken, promptCWD, promptArg string) {
	w := v.workspace
	if w == nil || paneID == "" {
		return
	}
	p, sh, err := w.resolveTransferPaneLocked(paneID)
	var binding shell.TransferBinding
	var idSnap hostidentity.Identity
	if err == nil {
		if p.transferConfirm != nil || (p.transferProgress != nil && !p.transferProgress.isDoneOrDismissed()) {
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

	defaultSaveName := ""
	presetDownloadRemote := ""
	presetErr := ""
	if direction == control.TransferDownload && promptArg != "" {
		presetDownloadRemote = resolvePromptDownloadRemotePath(remoteCWD, promptArg)
		defaultSaveName = promptDownloadDefaultName(promptArg)
		if presetDownloadRemote != "" {
			if vErr := control.ValidateRemotePath(presetDownloadRemote); vErr != nil {
				presetErr = vErr.Error()
			}
		}
	}

	fromPrompt := expectToken != ""
	pickUpload := v.dialogs.pickUploadFile
	pickDownload := v.dialogs.pickDownloadFile
	go func() {
		var localPath string
		var ok bool
		var pickErr error
		if direction == control.TransferUpload {
			if pickUpload == nil {
				v.report(fmt.Errorf("当前环境未配置文件选择对话框"))
				return
			}
			localPath, ok, pickErr = pickUpload("选择要上传的单个本地文件")
		} else {
			if pickDownload == nil {
				v.report(fmt.Errorf("当前环境未配置文件保存对话框"))
				return
			}
			localPath, ok, pickErr = pickDownload("选择下载文件的本地保存位置", defaultSaveName)
		}
		if pickErr != nil {
			v.report(pickErr)
			return
		}
		if !ok || localPath == "" {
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

		var defaultRemote string
		if direction == control.TransferDownload && fromPrompt {
			defaultRemote = presetDownloadRemote
		} else {
			defaultRemote = suggestRemotePath(remoteCWD, localPath)
		}
		confirm := &paneTransferConfirm{
			pane:            p,
			sessionID:       paneID,
			direction:       direction,
			localPath:       localPath,
			remotePath:      defaultRemote,
			overwrite:       false,
			binding:         binding,
			initialIdentity: idSnap,
			errMessage:      presetErr,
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

func promptDownloadDefaultName(arg string) string {
	if arg == "" || strings.HasSuffix(arg, "/") {
		return ""
	}
	rel := arg
	for strings.HasPrefix(rel, "./") {
		rel = rel[2:]
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "." || seg == ".." {
			return ""
		}
	}
	base := path.Base(rel)
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	return base
}

func suggestRemotePath(remoteCWD, localPath string) string {
	base := filepath.Base(localPath)
	if !strings.HasPrefix(remoteCWD, "/") || base == "" || base == "." || base == "/" {
		return ""
	}
	return strings.TrimRight(remoteCWD, "/") + "/" + base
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
	if err := control.ValidateLocalPath(confirm.localPath); err != nil {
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
		LocalPath:  confirm.localPath,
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
	if p.transferConfirm != nil && !p.transferConfirm.closed {
		v.viewTransferConfirm(c, p, p.transferConfirm)
		return
	}
	if p.transferProgress != nil {
		v.viewTransferProgress(c, p, p.transferProgress)
	}
}

func (v *workspaceView) viewTransferConfirm(c *ui.Context, p *pane, confirm *paneTransferConfirm) {
	bg := ui.Hex("#f2f4f7")
	errColor := ui.Hex("#cc3333")
	if c.Theme().Dark {
		bg = ui.Hex("#242931")
		errColor = ui.Hex("#ff8080")
	}
	title := "确认上传文件到远端"
	permDesc := "权限: 读取本地源文件 -> 远端目标目录可进入可写、创建 0700 临时目录并原子发布"
	if confirm.direction == control.TransferDownload {
		title = "确认从远端下载文件"
		permDesc = "权限: 读取远端源文件并执行 sz/校验工具 -> 本地目标父目录可写、创建 0700 临时目录并原子发布"
	}
	hostDesc := "待实时核验"
	if confirm.initialIdentity.Hostname != "" {
		hostDesc = confirm.initialIdentity.Hostname
		if confirm.initialIdentity.User != "" {
			hostDesc = confirm.initialIdentity.User + "@" + hostDesc
		}
	}
	ui.Column(c.Key("transfer-confirm-"+p.id)).Attach(ui.AnchorTop, ui.AnchorTop).Top(8).
		WidthPercent(95).MaxWidth(540).Padding(10).Gap(6).Radius(10).Background(bg).
		Children(func() {
			ui.Text(c, fmt.Sprintf("%s（会话 %s）", title, confirm.sessionID)).Bold()
			ui.Text(c, fmt.Sprintf("远端身份: %s（通道: ZMODEM）", hostDesc)).FontSize(12)
			ui.Text(c, permDesc).FontSize(11)
			ui.Text(c, fmt.Sprintf("本地路径: %s", confirm.localPath)).FontSize(12)
			ui.Text(c, "远端绝对文件路径:").FontSize(12)
			ui.TextInput(c.Key("transfer-remote-path-"+p.id), &confirm.remotePath).Label("远端文件路径").FillWidth()
			ui.Checkbox(c.Key("transfer-overwrite-"+p.id), &confirm.overwrite, "允许覆盖已存在的目标文件")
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
				ui.Text(c, fmt.Sprintf("发布状态: %s · 清理状态: %s · 字节数: %d", res.PublishStatus, res.CleanupStatus, res.FileBytes)).FontSize(12)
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
