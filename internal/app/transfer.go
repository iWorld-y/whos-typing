// 本文件将工作区窗格与 internal/zmodem 协调器对接，实现单端及双端稳定顺序预留与传输。
package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
	"whos-typing/internal/shell"
	"whos-typing/internal/zmodem"
)

const transferSuccessAutoDismiss = 10 * time.Second

type shellRemoteAdapter struct {
	sessionID string
	res       *shell.TransferReservation
}

func (a *shellRemoteAdapter) SessionID() string                      { return a.sessionID }
func (a *shellRemoteAdapter) InitialIdentity() hostidentity.Identity { return a.res.InitialIdentity() }
func (a *shellRemoteAdapter) VerifyIdentity(ctx context.Context, expect string, requireExpectIfUnknown bool) (hostidentity.Identity, error) {
	return a.res.VerifyIdentity(ctx, expect, requireExpectIfUnknown)
}
func (a *shellRemoteAdapter) CheckBound() error         { return a.res.CheckBound() }
func (a *shellRemoteAdapter) TakenOver() bool           { return a.res.TakenOver() }
func (a *shellRemoteAdapter) IsRemoteReady() bool       { return a.res.IsRemoteReady() }
func (a *shellRemoteAdapter) MarkRemoteNotReady()       { a.res.MarkRemoteNotReady() }
func (a *shellRemoteAdapter) CancelCh() <-chan struct{} { return a.res.CancelCh() }
func (a *shellRemoteAdapter) RunRemoteCommand(ctx context.Context, cmd string, silent bool) ([]byte, int, bool, error) {
	return a.res.RunRemoteCommand(ctx, cmd, silent)
}
func (a *shellRemoteAdapter) StartDemux(nonce string, expectFrame uint8) (zmodem.DemuxReader, error) {
	return a.res.StartDemux(nonce, expectFrame)
}
func (a *shellRemoteAdapter) StopDemux() { a.res.StopDemux() }
func (a *shellRemoteAdapter) WriteTransfer(ctx context.Context, p []byte) error {
	return a.res.WriteTransfer(ctx, p)
}
func (a *shellRemoteAdapter) WriteTransferCancel(ctx context.Context) error {
	return a.res.WriteTransferCancel(ctx)
}

type transferSessionProvider interface {
	TransferShellSession() *shell.Session
}

func (c controller) TransferShellSession() *shell.Session { return c.Session }

// SupportsZmodemTransfer 声明窗口支持协议版本 2 的 ZMODEM 单文件传输能力。
func (w *workspace) SupportsZmodemTransfer() bool { return true }

// TransferFile 处理来自本地控制 socket 的单文件上传、下载或跨会话内存复制请求。
func (w *workspace) TransferFile(ctx context.Context, req control.TransferRequest, emit func(control.TransferEvent) error) control.TransferResult {
	return w.runTransferWithBinding(ctx, req, true, nil, nil, emit)
}

func (w *workspace) resolveTransferPaneLocked(id string) (*pane, *shell.Session, error) {
	if id == "" {
		return nil, nil, errors.New("必须指定完整会话 ID")
	}
	p := w.panes[id]
	if p == nil {
		return nil, nil, fmt.Errorf("目标会话 %s 不存在或已关闭", id)
	}
	provider, ok := p.target.(transferSessionProvider)
	if !ok || provider.TransferShellSession() == nil {
		return nil, nil, fmt.Errorf("会话 %s 不是已接入的远端 Bash（remote_attach），不支持 ZMODEM 文件传输", id)
	}
	return p, provider.TransferShellSession(), nil
}

type boundEndpoint struct {
	id   string
	pane *pane
	sh   *shell.Session
	res  *shell.TransferReservation
}

func (w *workspace) runTransferWithBinding(ctx context.Context, req control.TransferRequest, fromCLI bool, expectedPane *pane, expectedBinding *shell.TransferBinding, emit func(control.TransferEvent) error) control.TransferResult {
	failPreflight := func(ep, reason, msg, action string) control.TransferResult {
		res := control.TransferResult{
			Direction:       req.Direction,
			Channel:         "zmodem",
			Phase:           "preflight",
			Success:         false,
			PublishStatus:   control.PublishNotPublished,
			CleanupStatus:   control.CleanupNotNeeded,
			FailedEndpoint:  ep,
			Reason:          reason,
			Message:         msg,
			SuggestedAction: action,
		}
		if !fromCLI && expectedPane != nil {
			w.showPaneTransferResult(expectedPane, res)
		}
		return res
	}

	if err := control.ValidateTransferRequest(req); err != nil {
		return failPreflight("", "invalid_request", err.Error(), "请检查会话 ID 与路径参数")
	}

	var ids []string
	switch req.Direction {
	case control.TransferUpload, control.TransferDownload:
		ids = []string{req.SessionID}
	case control.TransferCopy:
		ids = []string{req.FromSessionID, req.ToSessionID}
	default:
		return failPreflight("", "invalid_request", "不支持的传输方向", "")
	}

	endpoints := make(map[string]*boundEndpoint, len(ids))
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		return failPreflight("", "workspace_closed", "工作区已关闭", "")
	}
	for _, id := range ids {
		p, sh, err := w.resolveTransferPaneLocked(id)
		if err != nil {
			w.mu.Unlock()
			return failPreflight(id, "session_unavailable", err.Error(), "请使用 session list --json 核对已接入远端 Bash 的完整会话 ID")
		}
		if expectedPane != nil && p != expectedPane {
			w.mu.Unlock()
			return failPreflight(id, "binding_changed", "目标窗格已更换或关闭，拒绝启动传输", "请在目标窗格重新核对后发起")
		}
		endpoints[id] = &boundEndpoint{id: id, pane: p, sh: sh}
	}
	w.mu.Unlock()

	sortedIDs := append([]string(nil), ids...)
	sort.Strings(sortedIDs)

	var reserved []*boundEndpoint
	rollback := func() {
		for i := len(reserved) - 1; i >= 0; i-- {
			reserved[i].res.Release(false)
		}
	}
	for _, id := range sortedIDs {
		ep := endpoints[id]
		var bind *shell.TransferBinding
		if expectedBinding != nil && len(sortedIDs) == 1 {
			bind = expectedBinding
		}
		res, err := ep.sh.ReserveTransferBound("ws-transfer", fromCLI, bind)
		if err != nil {
			rollback()
			return failPreflight(id, "session_busy", fmt.Sprintf("会话 %s 无法预留: %v", id, err), "请核对目标会话状态、等待当前操作结束或重新发起")
		}
		ep.res = res
		reserved = append(reserved, ep)
	}

	completed := false
	defer func() {
		for i := len(reserved) - 1; i >= 0; i-- {
			reserved[i].res.Release(completed)
		}
	}()
	completed = true

	tCtx, tCancel := context.WithCancel(ctx)
	defer tCancel()

	var cleanups []func()
	for _, ep := range reserved {
		if ep.pane.ctx != nil {
			stop := context.AfterFunc(ep.pane.ctx, tCancel)
			cleanups = append(cleanups, func() { stop() })
		}
		ep.res.OnAbort(func(reason string, takenOver bool) {
			tCancel()
		})
	}
	defer func() {
		for _, fn := range cleanups {
			fn()
		}
	}()

	progressState := newPaneTransferProgress(req.Direction, tCancel)
	w.attachPaneProgress(reserved, progressState)

	forwardEmit := func(ev control.TransferEvent) error {
		progressState.applyEvent(ev)
		w.notifyUI()
		if emit != nil {
			return emit(ev)
		}
		return nil
	}

	coord := zmodem.Coordinator{}
	var result control.TransferResult
	switch req.Direction {
	case control.TransferUpload:
		ep := endpoints[req.SessionID]
		result = coord.Upload(tCtx, req, &shellRemoteAdapter{sessionID: ep.id, res: ep.res}, forwardEmit)
	case control.TransferDownload:
		ep := endpoints[req.SessionID]
		result = coord.Download(tCtx, req, &shellRemoteAdapter{sessionID: ep.id, res: ep.res}, forwardEmit)
	case control.TransferCopy:
		src := endpoints[req.FromSessionID]
		dst := endpoints[req.ToSessionID]
		result = coord.Copy(tCtx, req,
			&shellRemoteAdapter{sessionID: src.id, res: src.res},
			&shellRemoteAdapter{sessionID: dst.id, res: dst.res},
			forwardEmit,
		)
	}

	progressState.finish(result)
	w.scheduleAutoDismiss(progressState, result)
	w.notifyUI()
	return result
}

func (w *workspace) showPaneTransferResult(p *pane, res control.TransferResult) {
	st := newPaneTransferProgress(res.Direction, nil)
	st.finish(res)
	w.mu.Lock()
	if p != nil && w.panes[p.id] == p {
		if p.transferProgress != nil && p.transferProgress != st {
			p.transferProgress.cancelAutoDismiss()
		}
		p.transferGen++
		p.transferProgress = st
	}
	w.mu.Unlock()
	w.scheduleAutoDismiss(st, res)
	w.notifyUI()
}

// showPaneTransferResultIfGen 仅当窗格自 expectedGen 以来未启动更新的传输或确认框时展示终态，
// 防止已过期旧选择框的迟到回调覆盖较新的传输进度或结果。
func (w *workspace) showPaneTransferResultIfGen(p *pane, expectedGen uint64, res control.TransferResult) {
	st := newPaneTransferProgress(res.Direction, nil)
	st.finish(res)
	shown := false
	w.mu.Lock()
	if p != nil && w.panes[p.id] == p && p.transferGen == expectedGen && p.transferConfirm == nil && p.overwriteConfirm == nil {
		if p.transferProgress != nil && p.transferProgress != st {
			p.transferProgress.cancelAutoDismiss()
		}
		p.transferGen++
		p.transferProgress = st
		shown = true
	}
	w.mu.Unlock()
	if shown {
		w.scheduleAutoDismiss(st, res)
		w.notifyUI()
	}
}

func (w *workspace) scheduleAutoDismiss(st *paneTransferProgress, res control.TransferResult) {
	if st == nil || !res.AutoDismissEligible() {
		return
	}
	after := w.transferAfter
	if after == nil {
		after = func(d time.Duration, fn func()) func() {
			timer := time.AfterFunc(d, fn)
			return func() { timer.Stop() }
		}
	}
	stop := after(transferSuccessAutoDismiss, func() {
		w.autoDismissPaneProgress(st)
	})
	st.setAutoDismissStop(stop)
}

func (w *workspace) autoDismissPaneProgress(target *paneTransferProgress) {
	if target == nil {
		return
	}
	changed := false
	w.mu.Lock()
	for _, p := range w.panes {
		if p.transferProgress == target {
			target.dismiss()
			p.transferProgress = nil
			changed = true
		}
	}
	w.mu.Unlock()
	if changed {
		w.notifyUI()
	}
}

func (w *workspace) notifyUI() {
	if w.notify != nil {
		w.notify(false)
	}
}

func (w *workspace) attachPaneProgress(endpoints []*boundEndpoint, st *paneTransferProgress) {
	w.mu.Lock()
	for _, ep := range endpoints {
		if w.panes[ep.id] == ep.pane {
			if ep.pane.transferProgress != nil && ep.pane.transferProgress != st {
				ep.pane.transferProgress.cancelAutoDismiss()
			}
			ep.pane.transferGen++
			ep.pane.transferProgress = st
		}
	}
	w.mu.Unlock()
	w.notifyUI()
}

// runDirectUpload 在未接入远端 Bash 的窗格中执行免接入上传（对接已在等待 ZRINIT 的远端 rz）。
func (w *workspace) runDirectUpload(p *pane, sh *shell.Session, token, localPath string, offerGen uint64) control.TransferResult {
	resv, err := sh.BeginDirectTransfer(token)
	if err != nil {
		// 迟到、已过期或对端已退出：绝不向终端写字节；仅在窗格尚未启动更新传输时展示可见错误原因。
		res := control.TransferResult{
			Direction:       control.TransferUpload,
			Channel:         "zmodem_direct",
			Phase:           "preflight",
			Success:         false,
			PublishStatus:   control.PublishNotPublished,
			CleanupStatus:   control.CleanupNotNeeded,
			Reason:          "offer_expired",
			Message:         err.Error(),
			SuggestedAction: "如仍需上传，请在终端重新执行 rz",
		}
		w.showPaneTransferResultIfGen(p, offerGen, res)
		return res
	}
	tCtx, tCancel := context.WithCancel(context.Background())
	defer tCancel()
	if p != nil && p.ctx != nil {
		stop := context.AfterFunc(p.ctx, tCancel)
		defer stop()
	}
	progressState := newPaneTransferProgress(control.TransferUpload, tCancel)
	w.attachPaneProgress([]*boundEndpoint{{id: p.id, pane: p}}, progressState)

	forwardEmit := func(ev control.TransferEvent) error {
		progressState.applyEvent(ev)
		w.notifyUI()
		return nil
	}
	result := (zmodem.Coordinator{}).UploadDirect(tCtx, p.id, localPath, resv, forwardEmit)
	progressState.finish(result)
	w.scheduleAutoDismiss(progressState, result)
	w.notifyUI()
	return result
}

// runDirectDownload 在未接入远端 Bash 的窗格中执行免接入下载（对接已发出 ZRQINIT 的远端 sz），
// 将文件写入所选目录的私有临时目录并独立校验，遇同名文件时通过回调明确确认覆盖。
func (w *workspace) runDirectDownload(p *pane, sh *shell.Session, token, destDir string, confirmOverwrite zmodem.OverwriteConfirmFunc, offerGen uint64) control.TransferResult {
	resv, err := sh.BeginDirectTransfer(token)
	if err != nil {
		res := control.TransferResult{
			Direction:       control.TransferDownload,
			Channel:         "zmodem_direct",
			Phase:           "preflight",
			Success:         false,
			PublishStatus:   control.PublishNotPublished,
			CleanupStatus:   control.CleanupNotNeeded,
			Reason:          "offer_expired",
			Message:         err.Error(),
			SuggestedAction: "如仍需下载，请在终端重新执行 sz 文件",
		}
		w.showPaneTransferResultIfGen(p, offerGen, res)
		return res
	}
	tCtx, tCancel := context.WithCancel(context.Background())
	defer tCancel()
	if p != nil && p.ctx != nil {
		stop := context.AfterFunc(p.ctx, tCancel)
		defer stop()
	}
	progressState := newPaneTransferProgress(control.TransferDownload, tCancel)
	w.attachPaneProgress([]*boundEndpoint{{id: p.id, pane: p}}, progressState)

	forwardEmit := func(ev control.TransferEvent) error {
		progressState.applyEvent(ev)
		w.notifyUI()
		return nil
	}
	result := (zmodem.Coordinator{}).DownloadDirect(tCtx, p.id, destDir, resv, confirmOverwrite, forwardEmit)
	progressState.finish(result)
	w.scheduleAutoDismiss(progressState, result)
	w.notifyUI()
	return result
}
