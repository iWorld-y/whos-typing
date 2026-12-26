// 本文件编排 upload / download / copy 三种方向的单文件 ZMODEM 传输全流程。
package zmodem

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

// TransferHooks 允许在测试中注入可控故障点（生产调用均为 nil）。
type TransferHooks struct {
	BeforeLocalPublish  func(tempFile, targetPath string) error
	BeforeRemotePublish func(tempFile, targetPath string) error
	AfterTransferModify func() error
}

// Coordinator 协调单文件上传、下载与跨会话内存复制。
type Coordinator struct {
	HandshakeWait  time.Duration
	IdleStallLimit time.Duration
	Hooks          TransferHooks
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func formatToolExit(code int, exited bool) string {
	if !exited {
		return "未知(未收到结束标记)"
	}
	return fmt.Sprintf("%d", code)
}

func sameIdentity(a, b hostidentity.Identity) bool {
	if a.Hostname != "" && b.Hostname != "" && !strings.EqualFold(a.Hostname, b.Hostname) {
		return false
	}
	if a.User != "" && b.User != "" && a.User != b.User {
		return false
	}
	return true
}

// Upload 将本地单个普通文件通过已预留的 remote_attach 会话上传到远端。
func (c Coordinator) Upload(ctx context.Context, req control.TransferRequest, target RemoteSession, emit func(control.TransferEvent) error) control.TransferResult {
	reqID := "tr-" + randomHex(8)
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	emitChecked := func(ev control.TransferEvent) error {
		if emit == nil {
			return nil
		}
		if err := emit(ev); err != nil {
			runCancel()
			return err
		}
		return nil
	}

	res := control.TransferResult{
		RequestID:     reqID,
		Direction:     control.TransferUpload,
		Channel:       "zmodem",
		Relay:         "local_sz -> remote_rz",
		Phase:         "preflight",
		Source:        control.TransferEndpoint{Role: "local", Path: req.LocalPath, Permissions: "读取本地源文件"},
		Target:        control.TransferEndpoint{Role: "remote_attach", SessionID: target.SessionID(), Path: req.RemotePath, Permissions: "目标目录可进入可写、创建 0700 临时目录并原子发布"},
		PublishStatus: control.PublishNotPublished,
		CleanupStatus: control.CleanupNotNeeded,
	}

	fail := func(phase, failedEp, reason, msg, action string) control.TransferResult {
		res.Phase = phase
		res.Success = false
		res.FailedEndpoint = failedEp
		res.Reason = reason
		res.Message = msg
		res.SuggestedAction = action
		return res
	}

	// 1. 实时核验远端身份。
	if err := emitChecked(control.TransferEvent{
		Phase: "preflight", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
		Source: &res.Source, Target: &res.Target, Message: "正在核验远端主机身份与两端前置条件",
	}); err != nil {
		return fail("preflight", "client", "client_disconnected", "控制连接已断开，传输已取消", "")
	}
	id, err := target.VerifyIdentity(runCtx, req.ExpectHost, true)
	if err != nil {
		return fail("preflight", "target", "identity_check_failed", err.Error(), "请核对目标会话与 --expect-host 后重试")
	}
	res.Target.Hostname, res.Target.IPs, res.Target.User = id.Hostname, id.IPs, id.User

	// 2. 本机预检：sz 工具 + 源文件普通文件可读与 SHA-256 快照。
	localTool, err := ProbeLocalTool(runCtx, "sz")
	if err != nil {
		return fail("preflight", "local", "tool_missing", err.Error(), "请在本机安装 lrzsz（提供 sz/rz）")
	}
	res.Source.Tool = fmt.Sprintf("%s (%s)", filepath.Base(localTool.Path), localTool.Version)
	srcSnap, err := PreflightLocalSource(req.LocalPath)
	if err != nil {
		return fail("preflight", "local", "source_preflight_failed", err.Error(), "请确认本地路径为可读普通文件且非符号链接")
	}
	res.FileBytes = srcSnap.Size
	res.SourceSHA256 = srcSnap.SHA256

	// 3. 远端预检：rz 工具 + 校验/原子原语 + 目录权限 + 独占带请求 ID 前缀的 0700 临时目录。
	targetPrep, err := RemotePreflightTarget(runCtx, target, req.RemotePath, req.Overwrite, "WTUP"+randomHex(4), reqID)
	if err != nil {
		if targetPrep.TempDirUncertain {
			cl := control.TransferCleanup{
				Status:          control.CleanupUnknown,
				Endpoint:        target.SessionID(),
				TempPath:        targetPrep.TempDirPattern,
				RequestID:       reqID,
				Message:         "远端目标预检命令已发出但回执丢失，无法确认临时目录是否已创建",
				SuggestedAction: fmt.Sprintf("请人工登录目标终端核查是否存在匹配 %s 的本次请求 (%s) 临时目录，切勿自动重试或批量清理", targetPrep.TempDirPattern, reqID),
			}
			res.CleanupStatus = cl.Status
			res.Cleanup = &cl
			return fail("preflight", "target", "target_preflight_failed", err.Error(), cl.SuggestedAction)
		}
		return fail("preflight", "target", "target_preflight_failed", err.Error(), "请检查远端工具、目标目录权限或 --overwrite 选项")
	}
	res.Target.Tool = fmt.Sprintf("%s (%s)", path.Base(targetPrep.Tool.Path), targetPrep.Tool.Version)

	var targetSnap *FileSnapshot
	cleanupTarget := func() {
		if targetPrep.TempDir == "" {
			return
		}
		_ = emitChecked(control.TransferEvent{Phase: "cleaning", RequestID: reqID, Message: "正在清理远端临时文件"})
		cl := RemoteCleanupTemp(context.Background(), target, reqID, targetPrep, targetSnap, srcSnap.Name, "WTCL"+randomHex(4))
		res.CleanupStatus = cl.Status
		res.Cleanup = &cl
	}

	if sameFileConflict(srcSnap, srcSnap.MachineID, req.RemotePath, targetPrep.TargetExists, targetPrep.TargetDev, targetPrep.TargetIno, targetPrep.MachineID, id.Hostname) {
		cleanupTarget()
		return fail("preflight", "target", "same_file", "源文件和目标文件指向同一主机上的同一文件，已拒绝传输", "请指定不同的目标路径")
	}
	maxSize := MaxSupportedFileSize(localTool, targetPrep.Tool)
	if srcSnap.Size > maxSize {
		cleanupTarget()
		return fail("preflight", "local", "file_too_large", fmt.Sprintf("源文件大小 %d 字节超出当前收发工具组合上限 %d 字节", srcSnap.Size, maxSize), "请升级两端 lrzsz 或拆分文件后再传输")
	}

	if err := emitChecked(control.TransferEvent{
		Phase: "plan", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
		Source: &res.Source, Target: &res.Target, TotalBytes: srcSnap.Size,
		Message: fmt.Sprintf("通道=%s 中转=%s 源=%s (%d 字节) -> 目标=%s:%s", res.Channel, res.Relay, res.Source.Path, srcSnap.Size, target.SessionID(), res.Target.Path),
	}); err != nil {
		cleanupTarget()
		return fail("plan", "client", "client_disconnected", "控制连接已断开，传输已取消", "")
	}

	// 4. 启动前复核上下文与绑定，启动远端 rz -> 等合法 ZRINIT -> 启动本机 sz -> 双向转发。
	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("preflight", "client", "cancelled", "传输已取消", "")
	}
	if err := target.CheckBound(); err != nil {
		cleanupTarget()
		return fail("preflight", "target", "binding_lost", err.Error(), "请确认目标会话状态后重新发起")
	}

	nonce := randomHex(12)
	demux, err := target.StartDemux(nonce, ZRINIT)
	if err != nil {
		cleanupTarget()
		return fail("transferring", "target", "demux_failed", err.Error(), "请检查远端会话状态")
	}
	defer target.StopDemux()

	tCtx, tCancel := context.WithCancel(runCtx)
	defer tCancel()
	go func() {
		select {
		case <-target.CancelCh():
			tCancel()
		case <-tCtx.Done():
		}
	}()

	type cmdDone struct {
		code int
		err  error
	}
	rzCmdDone := make(chan cmdDone, 1)
	go func() {
		_, code, _, rErr := target.RunRemoteCommand(tCtx, BuildRemoteToolCommand(nonce, "rz", targetPrep.Tool.Path, targetPrep.TempDir), true)
		rzCmdDone <- cmdDone{code: code, err: rErr}
	}()

	var szProc *LocalToolProcess
	receiver := PeerEndpoint{
		Name:   "remote-rz",
		Reader: demux,
		Writer: func(wCtx context.Context, p []byte) error {
			return target.WriteTransfer(wCtx, p)
		},
		OnCancel: func() {
			// 仅当远端 rz 已完成握手且仍在协议阶段时，WriteTransferCancel 才会发送一次取消序列。
			_ = target.WriteTransferCancel(context.Background())
			demux.Close()
		},
	}

	_, bridgeErr := Bridge(tCtx, receiver, BridgeOptions{
		Filter: FilterConfig{
			ExpectedFilename: srcSnap.Name,
			ExpectedSize:     srcSnap.Size,
			MaxFileSize:      maxSize,
		},
		HandshakeWait:  c.HandshakeWait,
		IdleStallLimit: c.IdleStallLimit,
		StartSender: func(sCtx context.Context) (PeerEndpoint, error) {
			if err := sCtx.Err(); err != nil {
				return PeerEndpoint{}, err
			}
			if err := target.CheckBound(); err != nil {
				return PeerEndpoint{}, err
			}
			var sErr error
			szProc, sErr = StartLocalSZ(localTool.Path, req.LocalPath)
			if sErr != nil {
				return PeerEndpoint{}, sErr
			}
			return PeerEndpoint{
				Name:   "local-sz",
				Reader: szProc,
				Writer: func(wCtx context.Context, p []byte) error {
					_, wErr := szProc.Write(p)
					return wErr
				},
				CloseWrite: func() { _ = szProc.CloseWrite() },
				OnCancel:   szProc.Terminate,
			}, nil
		},
		OnProgress: func(transferred, total int64, retransmits int) {
			_ = emitChecked(control.TransferEvent{
				Phase: "transferring", RequestID: reqID, Direction: res.Direction,
				TotalBytes: total, TransferredBytes: transferred, Retransmits: retransmits,
			})
		},
	})

	var szCode int
	var szErr error
	if szProc != nil {
		if bridgeErr != nil {
			szProc.Terminate()
		} else {
			szCode, szErr = szProc.Wait(5 * time.Second)
		}
	}

	var rzExit cmdDone
	waitTimer := time.NewTimer(12 * time.Second)
	select {
	case rzExit = <-rzCmdDone:
		waitTimer.Stop()
	case <-waitTimer.C:
		tCancel()
		target.MarkRemoteNotReady()
		rzExit = cmdDone{code: -1, err: errors.New("等待远端 rz 退出和提示符就绪超时")}
	}
	target.StopDemux()
	toolCode, toolExited := demux.ToolExit()

	if target.TakenOver() {
		cleanupTarget()
		return fail("transferring", "target", "human_takeover", "用户已人工接管目标终端，传输已中止", "请在终端核对远端前台程序，必要时使用恢复远端接入")
	}
	if bridgeErr != nil {
		if !target.IsRemoteReady() {
			target.MarkRemoteNotReady()
		}
		cleanupTarget()
		return fail("transferring", "target", "transfer_failed", bridgeErr.Error(), "目标文件未发布；如远端未恢复提示符，请先接管并使用恢复远端接入")
	}
	if szErr != nil || szCode != 0 {
		cleanupTarget()
		return fail("transferring", "local", "sender_exit_nonzero", fmt.Sprintf("本机 sz 异常退出（退出码 %d）: %v", szCode, szErr), "目标文件未发布，请检查本机工具状态")
	}
	if rzExit.err != nil || rzExit.code != 0 || (toolExited && toolCode != 0) || !target.IsRemoteReady() {
		target.MarkRemoteNotReady()
		cleanupTarget()
		return fail("transferring", "target", "receiver_exit_nonzero", fmt.Sprintf("远端 rz 异常退出或提示符未确认就绪（工具退出码 %s, 命令退出码 %d, err=%v）", formatToolExit(toolCode, toolExited), rzExit.code, rzExit.err), "目标文件未发布，请先核对远端终端状态")
	}

	// 5. 独立校验阶段：复核本地源文件未变化 + 远端复核临时目录身份并独立回读校验长度和 SHA-256。
	if err := emitChecked(control.TransferEvent{Phase: "verifying", RequestID: reqID, TotalBytes: srcSnap.Size, TransferredBytes: srcSnap.Size, Message: "正在独立回读并比对两端 SHA-256"}); err != nil {
		cleanupTarget()
		return fail("verifying", "client", "client_disconnected", "控制连接已断开，未执行发布", "")
	}
	if c.Hooks.AfterTransferModify != nil {
		_ = c.Hooks.AfterTransferModify()
	}
	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("verifying", "client", "cancelled", "传输已取消，未执行发布", "")
	}
	if err := RecheckLocalSource(srcSnap); err != nil {
		cleanupTarget()
		return fail("verifying", "local", "source_changed", err.Error(), "目标文件未发布且原文件未修改，请确认源文件稳定后再试")
	}
	verified, err := RemoteVerifyTempFile(runCtx, target, targetPrep, srcSnap.Name, srcSnap.Size, srcSnap.SHA256, "WTVR"+randomHex(4))
	if err != nil {
		if verified.Path != "" {
			targetSnap = &verified
			res.TargetSHA256 = verified.SHA256
		}
		cleanupTarget()
		return fail("verifying", "target", "verify_failed", err.Error(), "校验未通过，目标文件未发布且原文件未修改")
	}
	targetSnap = &verified
	res.TargetSHA256 = verified.SHA256

	// 6. 发布前复核 ctx、目标绑定、主机和用户身份。
	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("verifying", "client", "cancelled", "发布前传输已取消，未执行发布", "")
	}
	recheckID, err := target.VerifyIdentity(runCtx, req.ExpectHost, true)
	if err != nil || !sameIdentity(id, recheckID) {
		cleanupTarget()
		msg := "发布前远端身份复核失败，未执行发布"
		if err != nil {
			msg = fmt.Sprintf("发布前远端身份复核失败: %v", err)
		}
		return fail("publishing", "target", "identity_changed", msg, "目标文件未发布，请核对目标主机后再试")
	}

	if err := emitChecked(control.TransferEvent{Phase: "publishing", RequestID: reqID, Message: "校验通过，正在原子发布目标文件"}); err != nil {
		cleanupTarget()
		return fail("publishing", "client", "client_disconnected", "控制连接在发布前断开，未执行发布", "")
	}
	if c.Hooks.BeforeRemotePublish != nil {
		if err := c.Hooks.BeforeRemotePublish(verified.Path, req.RemotePath); err != nil {
			cleanupTarget()
			return fail("publishing", "target", "publish_hook_failed", err.Error(), "目标文件未发布")
		}
	}
	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("publishing", "client", "cancelled", "发布前传输已取消，未执行发布", "")
	}

	pubStatus, pubErr := RemoteAtomicPublish(runCtx, target, targetPrep, verified, req.RemotePath, req.Overwrite, randomHex(12))
	res.PublishStatus = pubStatus

	// 7. 定向清理阶段（保留已有发布结果，单独汇报清理状态）。
	cleanupTarget()

	if pubErr != nil {
		reason := "publish_failed"
		action := "目标文件未发布，原文件保持不变"
		if pubStatus == control.PublishUnknown {
			reason = "publish_unknown"
			action = "请人工登录目标终端核对文件长度和 SHA-256，切勿自动重试或删除目标文件"
		}
		return fail("publishing", "target", reason, pubErr.Error(), action)
	}

	res.Success = true
	res.Phase = "done"
	if res.CleanupStatus != control.CleanupCleaned && res.CleanupStatus != control.CleanupNotNeeded {
		res.Message = "文件已原子发布且 SHA-256 匹配，但远端临时目录清理异常"
		res.SuggestedAction = "文件发布已确认成功，请仅核查并清理残留临时路径"
		return res
	}
	res.Message = "文件上传、SHA-256 校验、原子发布与清理均已完成"
	return res
}

// Download 将远端已接入 Bash 的单个普通文件下载到本机。
func (c Coordinator) Download(ctx context.Context, req control.TransferRequest, source RemoteSession, emit func(control.TransferEvent) error) control.TransferResult {
	reqID := "tr-" + randomHex(8)
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	emitChecked := func(ev control.TransferEvent) error {
		if emit == nil {
			return nil
		}
		if err := emit(ev); err != nil {
			runCancel()
			return err
		}
		return nil
	}

	res := control.TransferResult{
		RequestID:     reqID,
		Direction:     control.TransferDownload,
		Channel:       "zmodem",
		Relay:         "remote_sz -> local_rz",
		Phase:         "preflight",
		Source:        control.TransferEndpoint{Role: "remote_attach", SessionID: source.SessionID(), Path: req.RemotePath, Permissions: "读取远端源文件并执行 sz/校验工具"},
		Target:        control.TransferEndpoint{Role: "local", Path: req.LocalPath, Permissions: "本地目标父目录可写、创建 0700 临时目录并原子发布"},
		PublishStatus: control.PublishNotPublished,
		CleanupStatus: control.CleanupNotNeeded,
	}

	fail := func(phase, failedEp, reason, msg, action string) control.TransferResult {
		res.Phase = phase
		res.Success = false
		res.FailedEndpoint = failedEp
		res.Reason = reason
		res.Message = msg
		res.SuggestedAction = action
		return res
	}

	if err := emitChecked(control.TransferEvent{
		Phase: "preflight", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
		Source: &res.Source, Target: &res.Target, Message: "正在核验远端主机身份与两端前置条件",
	}); err != nil {
		return fail("preflight", "client", "client_disconnected", "控制连接已断开，传输已取消", "")
	}
	id, err := source.VerifyIdentity(runCtx, req.ExpectHost, true)
	if err != nil {
		return fail("preflight", "source", "identity_check_failed", err.Error(), "请核对源会话与 --expect-host 后重试")
	}
	res.Source.Hostname, res.Source.IPs, res.Source.User = id.Hostname, id.IPs, id.User

	localTool, err := ProbeLocalTool(runCtx, "rz")
	if err != nil {
		return fail("preflight", "local", "tool_missing", err.Error(), "请在本机安装 lrzsz（提供 sz/rz）")
	}
	res.Target.Tool = fmt.Sprintf("%s (%s)", filepath.Base(localTool.Path), localTool.Version)

	srcPrep, err := RemotePreflightSource(runCtx, source, req.RemotePath, "WTDL"+randomHex(4))
	if err != nil {
		return fail("preflight", "source", "source_preflight_failed", err.Error(), "请检查远端工具及源文件路径与读权限")
	}
	res.Source.Tool = fmt.Sprintf("%s (%s)", path.Base(srcPrep.Tool.Path), srcPrep.Tool.Version)
	res.FileBytes = srcPrep.Snapshot.Size
	res.SourceSHA256 = srcPrep.Snapshot.SHA256

	maxSize := MaxSupportedFileSize(srcPrep.Tool, localTool)
	if srcPrep.Snapshot.Size > maxSize {
		return fail("preflight", "source", "file_too_large", fmt.Sprintf("远端源文件大小 %d 字节超出当前收发工具组合上限 %d 字节", srcPrep.Snapshot.Size, maxSize), "请升级两端 lrzsz 或拆分文件后再传输")
	}

	localPrep, err := PreflightLocalTarget(req.LocalPath, req.Overwrite, localTool)
	if err != nil {
		return fail("preflight", "local", "target_preflight_failed", err.Error(), "请检查本地目标目录权限或 --overwrite 选项")
	}

	var localTempSnap *FileSnapshot
	cleanupLocal := func() {
		if localPrep.TempDir == "" {
			return
		}
		_ = emitChecked(control.TransferEvent{Phase: "cleaning", RequestID: reqID, Message: "正在清理本地临时文件"})
		cl := CleanupLocalTemp(reqID, localPrep, localTempSnap, srcPrep.Snapshot.Name)
		res.CleanupStatus = cl.Status
		res.Cleanup = &cl
	}

	if sameFileConflict(srcPrep.Snapshot, id.Hostname, req.LocalPath, localPrep.TargetExists, localPrep.TargetDev, localPrep.TargetIno, localPrep.MachineID, localPrep.MachineID) {
		cleanupLocal()
		return fail("preflight", "local", "same_file", "源文件和目标文件指向同一主机上的同一文件，已拒绝传输", "请指定不同的本地保存路径")
	}

	if err := emitChecked(control.TransferEvent{
		Phase: "plan", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
		Source: &res.Source, Target: &res.Target, TotalBytes: srcPrep.Snapshot.Size,
		Message: fmt.Sprintf("通道=%s 中转=%s 源=%s:%s (%d 字节) -> 目标=%s", res.Channel, res.Relay, source.SessionID(), res.Source.Path, srcPrep.Snapshot.Size, res.Target.Path),
	}); err != nil {
		cleanupLocal()
		return fail("plan", "client", "client_disconnected", "控制连接已断开，传输已取消", "")
	}

	if err := runCtx.Err(); err != nil {
		cleanupLocal()
		return fail("preflight", "client", "cancelled", "传输已取消", "")
	}
	if err := source.CheckBound(); err != nil {
		cleanupLocal()
		return fail("preflight", "source", "binding_lost", err.Error(), "请确认源会话状态后重新发起")
	}

	// 启动本机 rz（接收端优先）-> 等合法 ZRINIT -> 启动远端 sz 并等待其握手进入协议 -> 双向转发。
	rzProc, err := StartLocalRZ(localTool.Path, localPrep.TempDir)
	if err != nil {
		cleanupLocal()
		return fail("transferring", "local", "receiver_start_failed", err.Error(), "请检查本机 rz 工具")
	}
	defer rzProc.Terminate()

	nonce := randomHex(12)
	demux, err := source.StartDemux(nonce, ZRQINIT)
	if err != nil {
		cleanupLocal()
		return fail("transferring", "source", "demux_failed", err.Error(), "请检查远端会话状态")
	}
	defer source.StopDemux()

	tCtx, tCancel := context.WithCancel(runCtx)
	defer tCancel()
	go func() {
		select {
		case <-source.CancelCh():
			tCancel()
		case <-tCtx.Done():
		}
	}()

	type cmdDone struct {
		code int
		err  error
	}
	szCmdDone := make(chan cmdDone, 1)
	var senderLaunched bool

	receiver := PeerEndpoint{
		Name:   "local-rz",
		Reader: rzProc,
		Writer: func(wCtx context.Context, p []byte) error {
			_, wErr := rzProc.Write(p)
			return wErr
		},
		CloseWrite: func() { _ = rzProc.CloseWrite() },
		OnCancel:   rzProc.Terminate,
	}

	hsWait := c.HandshakeWait
	if hsWait <= 0 {
		hsWait = defaultHandshakeWait
	}

	_, bridgeErr := Bridge(tCtx, receiver, BridgeOptions{
		Filter: FilterConfig{
			ExpectedFilename: srcPrep.Snapshot.Name,
			ExpectedSize:     srcPrep.Snapshot.Size,
			MaxFileSize:      maxSize,
		},
		HandshakeWait:  hsWait,
		IdleStallLimit: c.IdleStallLimit,
		StartSender: func(sCtx context.Context) (PeerEndpoint, error) {
			if err := sCtx.Err(); err != nil {
				return PeerEndpoint{}, err
			}
			if err := source.CheckBound(); err != nil {
				return PeerEndpoint{}, err
			}
			senderLaunched = true
			go func() {
				_, code, _, rErr := source.RunRemoteCommand(tCtx, BuildRemoteToolCommand(nonce, "sz", srcPrep.Tool.Path, req.RemotePath), true)
				szCmdDone <- cmdDone{code: code, err: rErr}
			}()
			// 必须等待远端 sz 输出合法 ZRQINIT 进入协议阶段后再返回，绝不能把初始 ZRINIT 写入空提示符。
			waitCtx, waitCancel := context.WithTimeout(sCtx, hsWait)
			defer waitCancel()
			if err := demux.WaitHandshake(waitCtx); err != nil {
				return PeerEndpoint{}, fmt.Errorf("等待远端 sz 握手失败: %w", err)
			}
			return PeerEndpoint{
				Name:   "remote-sz",
				Reader: demux,
				Writer: func(wCtx context.Context, p []byte) error {
					return source.WriteTransfer(wCtx, p)
				},
				OnCancel: func() {
					_ = source.WriteTransferCancel(context.Background())
					demux.Close()
				},
			}, nil
		},
		OnProgress: func(transferred, total int64, retransmits int) {
			_ = emitChecked(control.TransferEvent{
				Phase: "transferring", RequestID: reqID, Direction: res.Direction,
				TotalBytes: total, TransferredBytes: transferred, Retransmits: retransmits,
			})
		},
	})

	var rzCode int
	var rzErr error
	if bridgeErr != nil {
		rzProc.Terminate()
	} else {
		rzCode, rzErr = rzProc.Wait(5 * time.Second)
	}

	var szExit cmdDone
	if senderLaunched {
		waitTimer := time.NewTimer(12 * time.Second)
		select {
		case szExit = <-szCmdDone:
			waitTimer.Stop()
		case <-waitTimer.C:
			tCancel()
			source.MarkRemoteNotReady()
			szExit = cmdDone{code: -1, err: errors.New("等待远端 sz 退出和提示符就绪超时")}
		}
	}
	source.StopDemux()
	toolCode, toolExited := demux.ToolExit()

	if source.TakenOver() {
		cleanupLocal()
		return fail("transferring", "source", "human_takeover", "用户已人工接管源终端，下载已中止", "请在终端核对远端前台程序，必要时使用恢复远端接入")
	}
	if bridgeErr != nil {
		if !source.IsRemoteReady() {
			source.MarkRemoteNotReady()
		}
		cleanupLocal()
		return fail("transferring", "source", "transfer_failed", bridgeErr.Error(), "本地目标文件未发布")
	}
	if rzErr != nil || rzCode != 0 {
		cleanupLocal()
		return fail("transferring", "local", "receiver_exit_nonzero", fmt.Sprintf("本机 rz 异常退出（退出码 %d）: %v", rzCode, rzErr), "本地目标文件未发布")
	}
	if szExit.err != nil || szExit.code != 0 || (toolExited && toolCode != 0) || !source.IsRemoteReady() {
		source.MarkRemoteNotReady()
		cleanupLocal()
		return fail("transferring", "source", "sender_exit_nonzero", fmt.Sprintf("远端 sz 异常退出或提示符未确认就绪（工具退出码 %s, 命令退出码 %d, err=%v）", formatToolExit(toolCode, toolExited), szExit.code, szExit.err), "本地目标文件未发布")
	}

	// 5. 独立校验阶段：先复核远端源文件与远端身份，再单次独立回读本地临时文件计算 SHA-256（避免发布前二次全文件回读）。
	if err := emitChecked(control.TransferEvent{Phase: "verifying", RequestID: reqID, TotalBytes: srcPrep.Snapshot.Size, TransferredBytes: srcPrep.Snapshot.Size, Message: "正在独立回读并比对两端 SHA-256"}); err != nil {
		cleanupLocal()
		return fail("verifying", "client", "client_disconnected", "控制连接已断开，未执行发布", "")
	}
	if c.Hooks.AfterTransferModify != nil {
		_ = c.Hooks.AfterTransferModify()
	}
	if err := runCtx.Err(); err != nil {
		cleanupLocal()
		return fail("verifying", "client", "cancelled", "传输已取消，未执行发布", "")
	}
	if err := RemoteRecheckSource(runCtx, source, srcPrep.Snapshot, "WTRC"+randomHex(4)); err != nil {
		cleanupLocal()
		return fail("verifying", "source", "source_changed", err.Error(), "本地目标文件未发布且原文件未修改")
	}
	recheckID, err := source.VerifyIdentity(runCtx, req.ExpectHost, true)
	if err != nil || !sameIdentity(id, recheckID) {
		cleanupLocal()
		msg := "发布前远端身份复核失败，未发布本地文件"
		if err != nil {
			msg = fmt.Sprintf("发布前远端身份复核失败: %v", err)
		}
		return fail("publishing", "source", "identity_changed", msg, "本地目标文件未发布，原文件保持不变")
	}
	verified, err := verifyLocalTempFileCtx(runCtx, localPrep, srcPrep.Snapshot.Name, srcPrep.Snapshot.Size, srcPrep.Snapshot.SHA256)
	if err != nil {
		if verified.Path != "" {
			localTempSnap = &verified
			res.TargetSHA256 = verified.SHA256
		}
		cleanupLocal()
		if runCtx.Err() != nil {
			return fail("verifying", "client", "cancelled", "校验回读期间传输已取消，未发布本地文件", "")
		}
		return fail("verifying", "local", "verify_failed", err.Error(), "校验未通过，本地目标文件未发布且原文件未修改")
	}
	localTempSnap = &verified
	res.TargetSHA256 = verified.SHA256

	// 6. 发布阶段：全文件校验已先于最终 ctx/绑定门禁完成；如测试钩子介入，则在最终门禁前单独复核一次摘要。
	if err := emitChecked(control.TransferEvent{Phase: "publishing", RequestID: reqID, Message: "校验通过，正在原子发布本地目标文件"}); err != nil {
		cleanupLocal()
		return fail("publishing", "client", "client_disconnected", "控制连接在发布前断开，未发布本地文件", "")
	}
	needRehash := false
	if c.Hooks.BeforeLocalPublish != nil {
		if err := c.Hooks.BeforeLocalPublish(verified.Path, req.LocalPath); err != nil {
			cleanupLocal()
			return fail("publishing", "local", "publish_hook_failed", err.Error(), "本地目标文件未发布")
		}
		needRehash = true
	}

	pubStatus, pubErr := PublishLocalAtomicWithCheck(runCtx, localPrep, verified, req.LocalPath, req.Overwrite, needRehash, func() error {
		if err := runCtx.Err(); err != nil {
			return err
		}
		return source.CheckBound()
	})
	res.PublishStatus = pubStatus

	// 7. 定向清理本地临时目录与临时条目。
	cleanupLocal()

	if pubErr != nil {
		if runCtx.Err() != nil {
			return fail("publishing", "client", "cancelled", "发布前传输已取消，未发布本地文件", "")
		}
		if err := source.CheckBound(); err != nil {
			return fail("publishing", "source", "binding_lost", fmt.Sprintf("发布前源会话绑定已失效: %v", err), "本地目标文件未发布，原文件保持不变")
		}
		return fail("publishing", "local", "publish_failed", pubErr.Error(), "本地目标文件未发布，原文件保持不变")
	}

	res.Success = true
	res.Phase = "done"
	if res.CleanupStatus != control.CleanupCleaned && res.CleanupStatus != control.CleanupNotNeeded {
		res.Message = "文件已原子发布且 SHA-256 匹配，但本地临时目录清理异常"
		res.SuggestedAction = "文件发布已确认成功，请仅核查并清理残留临时路径"
		return res
	}
	res.Message = "文件下载、SHA-256 校验、原子发布与清理均已完成"
	return res
}

// Copy 在两个已预留的 remote_attach 会话之间经本机内存直接转发单文件，不在本机落盘。
func (c Coordinator) Copy(ctx context.Context, req control.TransferRequest, source, target RemoteSession, emit func(control.TransferEvent) error) control.TransferResult {
	reqID := "tr-" + randomHex(8)
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	emitChecked := func(ev control.TransferEvent) error {
		if emit == nil {
			return nil
		}
		if err := emit(ev); err != nil {
			runCancel()
			return err
		}
		return nil
	}

	res := control.TransferResult{
		RequestID:     reqID,
		Direction:     control.TransferCopy,
		Channel:       "zmodem_memory_relay",
		Relay:         fmt.Sprintf("%s(sz) -> local_memory -> %s(rz)", source.SessionID(), target.SessionID()),
		Phase:         "preflight",
		Source:        control.TransferEndpoint{Role: "remote_attach", SessionID: source.SessionID(), Path: req.SourcePath, Permissions: "读取源端文件并运行 sz/校验工具"},
		Target:        control.TransferEndpoint{Role: "remote_attach", SessionID: target.SessionID(), Path: req.DestPath, Permissions: "目标目录可进入可写、创建 0700 临时目录并原子发布"},
		PublishStatus: control.PublishNotPublished,
		CleanupStatus: control.CleanupNotNeeded,
	}

	fail := func(phase, failedEp, reason, msg, action string) control.TransferResult {
		res.Phase = phase
		res.Success = false
		res.FailedEndpoint = failedEp
		res.Reason = reason
		res.Message = msg
		res.SuggestedAction = action
		return res
	}

	if err := emitChecked(control.TransferEvent{
		Phase: "preflight", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
		Source: &res.Source, Target: &res.Target, Message: "正在核验源端与目标端主机身份及前置条件",
	}); err != nil {
		return fail("preflight", "client", "client_disconnected", "控制连接已断开，传输已取消", "")
	}
	srcID, err := source.VerifyIdentity(runCtx, req.ExpectFromHost, true)
	if err != nil {
		return fail("preflight", "source", "identity_check_failed", err.Error(), "请核对源会话与 --expect-from-host 后重试")
	}
	res.Source.Hostname, res.Source.IPs, res.Source.User = srcID.Hostname, srcID.IPs, srcID.User

	dstID, err := target.VerifyIdentity(runCtx, req.ExpectToHost, true)
	if err != nil {
		return fail("preflight", "target", "identity_check_failed", err.Error(), "请核对目标会话与 --expect-to-host 后重试")
	}
	res.Target.Hostname, res.Target.IPs, res.Target.User = dstID.Hostname, dstID.IPs, dstID.User

	srcPrep, err := RemotePreflightSource(runCtx, source, req.SourcePath, "WTCS"+randomHex(4))
	if err != nil {
		return fail("preflight", "source", "source_preflight_failed", err.Error(), "请检查源端工具及文件读权限")
	}
	res.Source.Tool = fmt.Sprintf("%s (%s)", path.Base(srcPrep.Tool.Path), srcPrep.Tool.Version)
	res.FileBytes = srcPrep.Snapshot.Size
	res.SourceSHA256 = srcPrep.Snapshot.SHA256

	targetPrep, err := RemotePreflightTarget(runCtx, target, req.DestPath, req.Overwrite, "WTCT"+randomHex(4), reqID)
	if err != nil {
		if targetPrep.TempDirUncertain {
			cl := control.TransferCleanup{
				Status:          control.CleanupUnknown,
				Endpoint:        target.SessionID(),
				TempPath:        targetPrep.TempDirPattern,
				RequestID:       reqID,
				Message:         "目标端预检命令已发出但回执丢失，无法确认临时目录是否已创建",
				SuggestedAction: fmt.Sprintf("请人工登录目标终端核查是否存在匹配 %s 的本次请求 (%s) 临时目录，切勿自动重试或批量清理", targetPrep.TempDirPattern, reqID),
			}
			res.CleanupStatus = cl.Status
			res.Cleanup = &cl
			return fail("preflight", "target", "target_preflight_failed", err.Error(), cl.SuggestedAction)
		}
		return fail("preflight", "target", "target_preflight_failed", err.Error(), "请检查目标端工具、目录权限或 --overwrite 选项")
	}
	res.Target.Tool = fmt.Sprintf("%s (%s)", path.Base(targetPrep.Tool.Path), targetPrep.Tool.Version)

	var targetSnap *FileSnapshot
	cleanupTarget := func() {
		if targetPrep.TempDir == "" {
			return
		}
		_ = emitChecked(control.TransferEvent{Phase: "cleaning", RequestID: reqID, Message: "正在清理目标端临时文件"})
		cl := RemoteCleanupTemp(context.Background(), target, reqID, targetPrep, targetSnap, srcPrep.Snapshot.Name, "WTCC"+randomHex(4))
		res.CleanupStatus = cl.Status
		res.Cleanup = &cl
	}

	if sameFileConflict(srcPrep.Snapshot, srcID.Hostname, req.DestPath, targetPrep.TargetExists, targetPrep.TargetDev, targetPrep.TargetIno, targetPrep.MachineID, dstID.Hostname) {
		cleanupTarget()
		return fail("preflight", "target", "same_file", "源文件和目标文件为同一主机上的同一文件，已拒绝复制", "请指定不同的目标文件或目标主机")
	}
	maxSize := MaxSupportedFileSize(srcPrep.Tool, targetPrep.Tool)
	if srcPrep.Snapshot.Size > maxSize {
		cleanupTarget()
		return fail("preflight", "source", "file_too_large", fmt.Sprintf("源文件大小 %d 字节超出两端工具组合支持上限 %d 字节", srcPrep.Snapshot.Size, maxSize), "请升级两端 lrzsz 或拆分文件")
	}

	if err := emitChecked(control.TransferEvent{
		Phase: "plan", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
		Source: &res.Source, Target: &res.Target, TotalBytes: srcPrep.Snapshot.Size,
		Message: fmt.Sprintf("通道=%s 中转=%s（本机内存直转不落盘）源=%s:%s (%d 字节) -> 目标=%s:%s", res.Channel, res.Relay, source.SessionID(), req.SourcePath, srcPrep.Snapshot.Size, target.SessionID(), req.DestPath),
	}); err != nil {
		cleanupTarget()
		return fail("plan", "client", "client_disconnected", "控制连接已断开，传输已取消", "")
	}

	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("preflight", "client", "cancelled", "传输已取消", "")
	}
	if err := source.CheckBound(); err != nil {
		cleanupTarget()
		return fail("preflight", "source", "binding_lost", err.Error(), "请检查源会话状态")
	}
	if err := target.CheckBound(); err != nil {
		cleanupTarget()
		return fail("preflight", "target", "binding_lost", err.Error(), "请检查目标会话状态")
	}

	srcNonce := randomHex(12)
	dstNonce := randomHex(12)
	dstDemux, err := target.StartDemux(dstNonce, ZRINIT)
	if err != nil {
		cleanupTarget()
		return fail("transferring", "target", "demux_failed", err.Error(), "请检查目标会话状态")
	}
	defer target.StopDemux()

	srcDemux, err := source.StartDemux(srcNonce, ZRQINIT)
	if err != nil {
		cleanupTarget()
		return fail("transferring", "source", "demux_failed", err.Error(), "请检查源会话状态")
	}
	defer source.StopDemux()

	tCtx, tCancel := context.WithCancel(runCtx)
	defer tCancel()
	go func() {
		select {
		case <-source.CancelCh():
			tCancel()
		case <-target.CancelCh():
			tCancel()
		case <-tCtx.Done():
		}
	}()

	type cmdDone struct {
		code int
		err  error
	}
	rzCmdDone := make(chan cmdDone, 1)
	go func() {
		_, code, _, rErr := target.RunRemoteCommand(tCtx, BuildRemoteToolCommand(dstNonce, "rz", targetPrep.Tool.Path, targetPrep.TempDir), true)
		rzCmdDone <- cmdDone{code: code, err: rErr}
	}()

	szCmdDone := make(chan cmdDone, 1)
	var senderLaunched bool

	hsWait := c.HandshakeWait
	if hsWait <= 0 {
		hsWait = defaultHandshakeWait
	}

	receiver := PeerEndpoint{
		Name:   "remote-target-rz",
		Reader: dstDemux,
		Writer: func(wCtx context.Context, p []byte) error {
			return target.WriteTransfer(wCtx, p)
		},
		OnCancel: func() {
			if !source.TakenOver() {
				_ = target.WriteTransferCancel(context.Background())
			}
			dstDemux.Close()
		},
	}

	_, bridgeErr := Bridge(tCtx, receiver, BridgeOptions{
		Filter: FilterConfig{
			ExpectedFilename: srcPrep.Snapshot.Name,
			ExpectedSize:     srcPrep.Snapshot.Size,
			MaxFileSize:      maxSize,
		},
		HandshakeWait:  hsWait,
		IdleStallLimit: c.IdleStallLimit,
		StartSender: func(sCtx context.Context) (PeerEndpoint, error) {
			if err := sCtx.Err(); err != nil {
				return PeerEndpoint{}, err
			}
			if err := source.CheckBound(); err != nil {
				return PeerEndpoint{}, err
			}
			if err := target.CheckBound(); err != nil {
				return PeerEndpoint{}, err
			}
			senderLaunched = true
			go func() {
				_, code, _, rErr := source.RunRemoteCommand(tCtx, BuildRemoteToolCommand(srcNonce, "sz", srcPrep.Tool.Path, req.SourcePath), true)
				szCmdDone <- cmdDone{code: code, err: rErr}
			}()
			waitCtx, waitCancel := context.WithTimeout(sCtx, hsWait)
			defer waitCancel()
			if err := srcDemux.WaitHandshake(waitCtx); err != nil {
				return PeerEndpoint{}, fmt.Errorf("等待源端 sz 握手失败: %w", err)
			}
			return PeerEndpoint{
				Name:   "remote-source-sz",
				Reader: srcDemux,
				Writer: func(wCtx context.Context, p []byte) error {
					return source.WriteTransfer(wCtx, p)
				},
				OnCancel: func() {
					if !target.TakenOver() {
						_ = source.WriteTransferCancel(context.Background())
					}
					srcDemux.Close()
				},
			}, nil
		},
		OnProgress: func(transferred, total int64, retransmits int) {
			_ = emitChecked(control.TransferEvent{
				Phase: "transferring", RequestID: reqID, Direction: res.Direction,
				TotalBytes: total, TransferredBytes: transferred, Retransmits: retransmits,
			})
		},
	})

	waitCmd := func(ch <-chan cmdDone, sess RemoteSession, label string) cmdDone {
		timer := time.NewTimer(12 * time.Second)
		defer timer.Stop()
		select {
		case d := <-ch:
			return d
		case <-timer.C:
			tCancel()
			sess.MarkRemoteNotReady()
			return cmdDone{code: -1, err: fmt.Errorf("等待%s退出和提示符就绪超时", label)}
		}
	}

	rzExit := waitCmd(rzCmdDone, target, "目标端 rz")
	var szExit cmdDone
	if senderLaunched {
		szExit = waitCmd(szCmdDone, source, "源端 sz")
	}
	source.StopDemux()
	target.StopDemux()
	srcToolCode, srcToolExited := srcDemux.ToolExit()
	dstToolCode, dstToolExited := dstDemux.ToolExit()

	if source.TakenOver() || target.TakenOver() {
		who := "source"
		if target.TakenOver() {
			who = "target"
		}
		if !source.IsRemoteReady() {
			source.MarkRemoteNotReady()
		}
		if !target.IsRemoteReady() {
			target.MarkRemoteNotReady()
		}
		cleanupTarget()
		return fail("transferring", who, "human_takeover", "任一端已由人类接管，双端内存转发已立即停止", "请在对应终端核对前台程序状态，勿向未就绪提示符发送命令")
	}
	if bridgeErr != nil {
		if !source.IsRemoteReady() {
			source.MarkRemoteNotReady()
		}
		if !target.IsRemoteReady() {
			target.MarkRemoteNotReady()
		}
		cleanupTarget()
		return fail("transferring", "target", "transfer_failed", bridgeErr.Error(), "目标文件未发布；如任一端仍在等待，请先核对终端或恢复远端接入")
	}
	if szExit.err != nil || szExit.code != 0 || (srcToolExited && srcToolCode != 0) || !source.IsRemoteReady() {
		source.MarkRemoteNotReady()
		cleanupTarget()
		return fail("transferring", "source", "sender_exit_nonzero", fmt.Sprintf("源端 sz 异常退出或提示符未确认就绪（工具退出码 %s, 命令退出码 %d, err=%v）", formatToolExit(srcToolCode, srcToolExited), szExit.code, szExit.err), "目标文件未发布")
	}
	if rzExit.err != nil || rzExit.code != 0 || (dstToolExited && dstToolCode != 0) || !target.IsRemoteReady() {
		target.MarkRemoteNotReady()
		cleanupTarget()
		return fail("transferring", "target", "receiver_exit_nonzero", fmt.Sprintf("目标端 rz 异常退出或提示符未确认就绪（工具退出码 %s, 命令退出码 %d, err=%v）", formatToolExit(dstToolCode, dstToolExited), rzExit.code, rzExit.err), "目标文件未发布")
	}

	// 4. 独立校验阶段。
	if err := emitChecked(control.TransferEvent{Phase: "verifying", RequestID: reqID, TotalBytes: srcPrep.Snapshot.Size, TransferredBytes: srcPrep.Snapshot.Size, Message: "正在独立复核源端与目标端 SHA-256"}); err != nil {
		cleanupTarget()
		return fail("verifying", "client", "client_disconnected", "控制连接已断开，未执行发布", "")
	}
	if c.Hooks.AfterTransferModify != nil {
		_ = c.Hooks.AfterTransferModify()
	}
	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("verifying", "client", "cancelled", "传输已取消，未执行发布", "")
	}
	if err := RemoteRecheckSource(runCtx, source, srcPrep.Snapshot, "WTCR"+randomHex(4)); err != nil {
		cleanupTarget()
		return fail("verifying", "source", "source_changed", err.Error(), "目标文件未发布且原文件未修改")
	}
	verified, err := RemoteVerifyTempFile(runCtx, target, targetPrep, srcPrep.Snapshot.Name, srcPrep.Snapshot.Size, srcPrep.Snapshot.SHA256, "WTCV"+randomHex(4))
	if err != nil {
		if verified.Path != "" {
			targetSnap = &verified
			res.TargetSHA256 = verified.SHA256
		}
		cleanupTarget()
		return fail("verifying", "target", "verify_failed", err.Error(), "校验未通过，目标文件未发布且原文件未修改")
	}
	targetSnap = &verified
	res.TargetSHA256 = verified.SHA256

	// 5. 发布前复核 ctx、双端绑定及主机与用户身份。
	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("publishing", "client", "cancelled", "发布前传输已取消，未执行发布", "")
	}
	recheckSrcID, err := source.VerifyIdentity(runCtx, req.ExpectFromHost, true)
	if err != nil || !sameIdentity(srcID, recheckSrcID) {
		cleanupTarget()
		return fail("publishing", "source", "identity_changed", "发布前源端身份复核失败，未执行发布", "目标文件未发布")
	}
	recheckDstID, err := target.VerifyIdentity(runCtx, req.ExpectToHost, true)
	if err != nil || !sameIdentity(dstID, recheckDstID) {
		cleanupTarget()
		return fail("publishing", "target", "identity_changed", "发布前目标端身份复核失败，未执行发布", "目标文件未发布")
	}

	if err := emitChecked(control.TransferEvent{Phase: "publishing", RequestID: reqID, Message: "校验通过，正在目标端原子发布文件"}); err != nil {
		cleanupTarget()
		return fail("publishing", "client", "client_disconnected", "控制连接在发布前断开，未执行发布", "")
	}
	if c.Hooks.BeforeRemotePublish != nil {
		if err := c.Hooks.BeforeRemotePublish(verified.Path, req.DestPath); err != nil {
			cleanupTarget()
			return fail("publishing", "target", "publish_hook_failed", err.Error(), "目标文件未发布")
		}
	}
	if err := runCtx.Err(); err != nil {
		cleanupTarget()
		return fail("publishing", "client", "cancelled", "发布前传输已取消，未执行发布", "")
	}

	pubStatus, pubErr := RemoteAtomicPublish(runCtx, target, targetPrep, verified, req.DestPath, req.Overwrite, randomHex(12))
	res.PublishStatus = pubStatus
	cleanupTarget()

	if pubErr != nil {
		reason := "publish_failed"
		action := "目标文件未发布，原文件保持不变"
		if pubStatus == control.PublishUnknown {
			reason = "publish_unknown"
			action = "请人工登录目标终端核对文件长度和 SHA-256，切勿自动重试或删除目标文件"
		}
		return fail("publishing", "target", reason, pubErr.Error(), action)
	}

	res.Success = true
	res.Phase = "done"
	if res.CleanupStatus != control.CleanupCleaned && res.CleanupStatus != control.CleanupNotNeeded {
		res.Message = "跨会话复制已原子发布且 SHA-256 匹配，但目标端临时目录清理异常"
		res.SuggestedAction = "文件发布已确认成功，请仅核查并清理残留临时路径"
		return res
	}
	res.Message = "跨会话内存复制、SHA-256 校验、原子发布与清理均已完成"
	return res
}
