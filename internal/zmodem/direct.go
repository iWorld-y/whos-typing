// 本文件实现未接入远端 Bash 时的 GUI 免接入单文件上传与下载编排。
package zmodem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"whos-typing/internal/control"
)

// DirectPeer 抽象未接入远端 Bash 时已被免接入握手占用的终端读写端点。
type DirectPeer interface {
	io.Reader
	WriteTransfer(ctx context.Context, p []byte) error
	WriteTransferCancel(ctx context.Context) error
	CloseRead()
	Finish(completed bool, trailing []byte)
}

// OverwriteConfirmFunc 在免接入下载临时校验完成后、目标路径已存在同名普通文件时询问用户是否覆盖。
type OverwriteConfirmFunc func(ctx context.Context, fullTargetPath string) (bool, error)

// UploadDirect 对接已在未接入终端中等待 ZRINIT 的远端 rz，发送单个本地普通文件。
// 绝不向远端注入 Shell 命令，也不伪造远端发布回执或远端 SHA-256。
func (c Coordinator) UploadDirect(ctx context.Context, sessionID, localPath string, peer DirectPeer, emit func(control.TransferEvent) error) control.TransferResult {
	reqID := "tr-" + randomHex(8)
	res := control.TransferResult{
		RequestID:     reqID,
		Direction:     control.TransferUpload,
		Channel:       "zmodem_direct",
		Relay:         "local_sz -> terminal_rz",
		Phase:         "preflight",
		Source:        control.TransferEndpoint{Role: "local", Path: localPath, Permissions: "读取本地源文件"},
		Target:        control.TransferEndpoint{Role: "terminal_direct", SessionID: sessionID, Permissions: "由远端当前 rz 决定落点与重名策略"},
		PublishStatus: control.PublishNotPublished,
		CleanupStatus: control.CleanupNotNeeded,
	}

	fail := func(phase, ep, pubStatus, reason, msg, action string) control.TransferResult {
		res.Phase = phase
		res.Success = false
		res.PublishStatus = pubStatus
		res.FailedEndpoint = ep
		res.Reason = reason
		res.Message = msg
		res.SuggestedAction = action
		return res
	}

	localTool, err := ProbeLocalTool(ctx, "sz")
	if err != nil {
		_ = peer.WriteTransferCancel(context.Background())
		peer.Finish(false, nil)
		return fail("preflight", "local", control.PublishNotPublished, "tool_missing", err.Error(), "请在本机安装 lrzsz（提供 sz/rz）")
	}
	res.Source.Tool = fmt.Sprintf("%s (%s)", filepath.Base(localTool.Path), localTool.Version)

	srcSnap, err := PreflightLocalSource(localPath)
	if err != nil {
		_ = peer.WriteTransferCancel(context.Background())
		peer.Finish(false, nil)
		return fail("preflight", "local", control.PublishNotPublished, "source_preflight_failed", err.Error(), "请选择可读的本地普通文件（非目录或符号链接）")
	}
	res.FileBytes = srcSnap.Size
	res.SourceSHA256 = srcSnap.SHA256

	// 免接入模式无法探测远端 rz 版本，按兼容 lrzsz 0.12 的保守上限 2 GiB - 1 检查。
	const maxDirectSize = (1 << 31) - 1
	if srcSnap.Size > maxDirectSize {
		_ = peer.WriteTransferCancel(context.Background())
		peer.Finish(false, nil)
		return fail("preflight", "local", control.PublishNotPublished, "file_too_large", fmt.Sprintf("源文件大小 %d 字节超出免接入保守上限 %d 字节", srcSnap.Size, maxDirectSize), "请拆分文件或接入远端 Bash 后重试")
	}

	if emit != nil {
		_ = emit(control.TransferEvent{
			Phase: "plan", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
			Source: &res.Source, Target: &res.Target, TotalBytes: srcSnap.Size,
			Message: fmt.Sprintf("免接入上传 %s（%d 字节）到当前终端等待中的 rz", srcSnap.Name, srcSnap.Size),
		})
	}

	var szProc *LocalToolProcess
	receiver := PeerEndpoint{
		Name:   "terminal-direct-rz",
		Reader: peer,
		Writer: func(wCtx context.Context, p []byte) error {
			return peer.WriteTransfer(wCtx, p)
		},
		CloseRead: peer.CloseRead,
		OnCancel: func() {
			_ = peer.WriteTransferCancel(context.Background())
			peer.CloseRead()
		},
	}

	bRes, bridgeErr := Bridge(ctx, receiver, BridgeOptions{
		Filter: FilterConfig{
			ExpectedFilename: srcSnap.Name,
			ExpectedSize:     srcSnap.Size,
			MaxFileSize:      maxDirectSize,
		},
		HandshakeWait:  c.HandshakeWait,
		IdleStallLimit: c.IdleStallLimit,
		DirectReceiver: true,
		StartSender: func(sCtx context.Context) (PeerEndpoint, error) {
			if err := sCtx.Err(); err != nil {
				return PeerEndpoint{}, err
			}
			var sErr error
			szProc, sErr = StartLocalSZ(localTool.Path, localPath)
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
			if emit != nil {
				_ = emit(control.TransferEvent{
					Phase: "transferring", RequestID: reqID, Direction: res.Direction,
					TotalBytes: total, TransferredBytes: transferred, Retransmits: retransmits,
				})
			}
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

	if bridgeErr != nil {
		peer.Finish(false, nil)
		pub := control.PublishNotPublished
		action := "传输未完成；如终端仍停留在 rz，请核对前台状态"
		if bRes.Transferred > 0 && !errors.Is(bridgeErr, ErrPeerCancelled) {
			pub = control.PublishUnknown
			action = "远端接收状态未知，请手工在目标终端核对文件，切勿自动重试"
		}
		return fail("transferring", "target", pub, "transfer_failed", bridgeErr.Error(), action)
	}
	if szErr != nil || szCode != 0 {
		peer.Finish(false, nil)
		return fail("transferring", "local", control.PublishUnknown, "sender_exit_nonzero", fmt.Sprintf("本机 sz 异常退出（退出码 %d）: %v", szCode, szErr), "请核对远端终端状态与文件")
	}
	if bRes.Transferred != srcSnap.Size {
		peer.Finish(false, nil)
		return fail("transferring", "target", control.PublishUnknown, "size_mismatch", fmt.Sprintf("协议传输字节数 %d 与源文件长度 %d 不符", bRes.Transferred, srcSnap.Size), "请核对远端文件完整性")
	}
	if err := RecheckLocalSource(srcSnap); err != nil {
		peer.Finish(true, bRes.Trailing)
		return fail("verifying", "local", control.PublishUnknown, "source_changed", err.Error(), "本地源文件在发送期间发生变化，请核对远端实际收到的文件内容")
	}

	peer.Finish(true, bRes.Trailing)
	res.Success = true
	res.Phase = "done"
	res.PublishStatus = control.PublishSent
	res.Message = "协议发送完成（免接入模式未核验远端落盘路径与远端 SHA-256）"
	return res
}

// DownloadDirect 对接已在未接入终端中发出 ZRQINIT 的远端 sz，先收到所选目录内的 0700 私有临时目录，
// 独立校验并按需确认同名覆盖后再原子发布到目标文件夹，绝不修改原目标或越界写入。
func (c Coordinator) DownloadDirect(ctx context.Context, sessionID, destDir string, peer DirectPeer, confirmOverwrite OverwriteConfirmFunc, emit func(control.TransferEvent) error) control.TransferResult {
	reqID := "tr-" + randomHex(8)
	res := control.TransferResult{
		RequestID:     reqID,
		Direction:     control.TransferDownload,
		Channel:       "zmodem_direct",
		Relay:         "terminal_sz -> local_rz",
		Phase:         "preflight",
		Source:        control.TransferEndpoint{Role: "terminal_direct", SessionID: sessionID, Permissions: "由远端当前 sz 提供单文件"},
		Target:        control.TransferEndpoint{Role: "local", Path: destDir, Permissions: "在所选文件夹创建 0700 临时目录并原子保存原文件名"},
		PublishStatus: control.PublishNotPublished,
		CleanupStatus: control.CleanupNotNeeded,
	}

	fail := func(phase, ep, reason, msg, action string) control.TransferResult {
		res.Phase = phase
		res.Success = false
		res.FailedEndpoint = ep
		res.Reason = reason
		res.Message = msg
		res.SuggestedAction = action
		return res
	}

	localTool, err := ProbeLocalTool(ctx, "rz")
	if err != nil {
		_ = peer.WriteTransferCancel(context.Background())
		peer.Finish(false, nil)
		return fail("preflight", "local", "tool_missing", err.Error(), "请在本机安装 lrzsz（提供 sz/rz）")
	}
	res.Target.Tool = fmt.Sprintf("%s (%s)", filepath.Base(localTool.Path), localTool.Version)

	localPrep, err := PreflightLocalTargetDir(destDir, localTool)
	if err != nil {
		_ = peer.WriteTransferCancel(context.Background())
		peer.Finish(false, nil)
		return fail("preflight", "local", "target_preflight_failed", err.Error(), "请选择可写且非符号链接的本地文件夹")
	}

	var localTempSnap *FileSnapshot
	var expectedName string
	cleanupLocal := func() {
		if localPrep.TempDir == "" {
			return
		}
		if emit != nil {
			_ = emit(control.TransferEvent{Phase: "cleaning", RequestID: reqID, Message: "正在清理本地临时文件"})
		}
		cl := CleanupLocalTemp(reqID, localPrep, localTempSnap, expectedName)
		res.CleanupStatus = cl.Status
		res.Cleanup = &cl
	}

	if emit != nil {
		_ = emit(control.TransferEvent{
			Phase: "plan", RequestID: reqID, Direction: res.Direction, Channel: res.Channel, Relay: res.Relay,
			Source: &res.Source, Target: &res.Target,
			Message: fmt.Sprintf("免接入下载到文件夹 %s（等待协议文件头）", destDir),
		})
	}

	rzProc, err := StartLocalRZ(localTool.Path, localPrep.TempDir)
	if err != nil {
		_ = peer.WriteTransferCancel(context.Background())
		peer.Finish(false, nil)
		cleanupLocal()
		return fail("transferring", "local", "receiver_start_failed", err.Error(), "请检查本机 rz 工具")
	}
	defer rzProc.Terminate()

	const maxDirectSize = (1 << 31) - 1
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

	bRes, bridgeErr := Bridge(ctx, receiver, BridgeOptions{
		Filter: FilterConfig{
			AllowProtocolFilename: true,
			ExpectedSize:          -1,
			MaxFileSize:           maxDirectSize,
		},
		HandshakeWait:  c.HandshakeWait,
		IdleStallLimit: c.IdleStallLimit,
		DirectSender:   true,
		StartSender: func(sCtx context.Context) (PeerEndpoint, error) {
			if err := sCtx.Err(); err != nil {
				return PeerEndpoint{}, err
			}
			return PeerEndpoint{
				Name:   "terminal-direct-sz",
				Reader: peer,
				Writer: func(wCtx context.Context, p []byte) error {
					return peer.WriteTransfer(wCtx, p)
				},
				CloseRead: peer.CloseRead,
				OnCancel: func() {
					_ = peer.WriteTransferCancel(context.Background())
					peer.CloseRead()
				},
			}, nil
		},
		OnProgress: func(transferred, total int64, retransmits int) {
			if emit != nil {
				_ = emit(control.TransferEvent{
					Phase: "transferring", RequestID: reqID, Direction: res.Direction,
					TotalBytes: total, TransferredBytes: transferred, Retransmits: retransmits,
				})
			}
		},
	})

	var rzCode int
	var rzErr error
	if bridgeErr != nil {
		rzProc.Terminate()
	} else {
		rzCode, rzErr = rzProc.Wait(5 * time.Second)
	}

	// 协议阶段已结束，立刻释放终端占用并归还终帧后的普通输出，避免后续询问同名覆盖时阻塞远端终端。
	peer.Finish(bridgeErr == nil && rzErr == nil && rzCode == 0, bRes.Trailing)

	expectedName = bRes.FileInfo.Name
	if bridgeErr != nil {
		cleanupLocal()
		return fail("transferring", "source", "transfer_failed", bridgeErr.Error(), "本地目标文件未发布，原文件保持不变")
	}
	if rzErr != nil || rzCode != 0 {
		cleanupLocal()
		return fail("transferring", "local", "receiver_exit_nonzero", fmt.Sprintf("本机 rz 异常退出（退出码 %d）: %v", rzCode, rzErr), "本地目标文件未发布")
	}
	if expectedName == "" {
		cleanupLocal()
		return fail("verifying", "source", "missing_filename", "对端未提供合法的 ZFILE 文件名，已拒绝保存", "本地目标文件未发布")
	}

	// 独立校验本地 0700 临时目录中的唯一普通文件及长度，并计算本地 SHA-256。
	if emit != nil {
		_ = emit(control.TransferEvent{Phase: "verifying", RequestID: reqID, TotalBytes: bRes.Transferred, TransferredBytes: bRes.Transferred, Message: "正在校验本地接收临时文件"})
	}
	if err := verifyLocalTempDirIdentity(localPrep); err != nil {
		cleanupLocal()
		return fail("verifying", "local", "verify_failed", err.Error(), "本地目标文件未发布")
	}
	entries, err := os.ReadDir(localPrep.TempDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != expectedName {
		cleanupLocal()
		return fail("verifying", "local", "verify_failed", "本地临时目录条目数量或文件名与协议声明不符，已拒绝保存", "本地目标文件未发布")
	}
	tmpFilePath := filepath.Join(localPrep.TempDir, expectedName)
	verified, err := preflightLocalSourceCtx(ctx, tmpFilePath)
	if err != nil {
		cleanupLocal()
		return fail("verifying", "local", "verify_failed", err.Error(), "本地目标文件未发布")
	}
	localTempSnap = &verified
	res.FileBytes = verified.Size
	res.TargetSHA256 = verified.SHA256
	if verified.Size != bRes.Transferred {
		cleanupLocal()
		return fail("verifying", "local", "size_mismatch", fmt.Sprintf("接收文件实际长度 %d 与协议传输字节数 %d 不符", verified.Size, bRes.Transferred), "本地目标文件未发布")
	}
	if bRes.FileInfo.HasSize && verified.Size != bRes.FileInfo.Size {
		cleanupLocal()
		return fail("verifying", "local", "size_mismatch", fmt.Sprintf("接收文件实际长度 %d 与 ZFILE 声明长度 %d 不符", verified.Size, bRes.FileInfo.Size), "本地目标文件未发布")
	}

	// 严格在所选目录内拼接最终文件名（保留合法空格），拒绝任何越界或链接。
	if err := validateWireFilename(expectedName); err != nil {
		cleanupLocal()
		return fail("verifying", "source", "invalid_filename", err.Error(), "本地目标文件未发布")
	}
	finalPath := filepath.Join(destDir, expectedName)
	if filepath.Dir(finalPath) != filepath.Clean(destDir) {
		cleanupLocal()
		return fail("verifying", "source", "path_escape", "拒绝写入所选文件夹之外的路径", "本地目标文件未发布")
	}
	res.Target.Path = finalPath

	overwrite := false
	if info, statErr := os.Lstat(finalPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			cleanupLocal()
			return fail("publishing", "local", "target_not_regular", fmt.Sprintf("目标位置已存在符号链接或非普通文件，拒绝覆盖: %s", finalPath), "本地已有条目保持不变")
		}
		if confirmOverwrite == nil {
			cleanupLocal()
			return fail("publishing", "local", "target_exists", fmt.Sprintf("目标文件已存在且未确认覆盖: %s", finalPath), "原文件保持不变")
		}
		allowed, cErr := confirmOverwrite(ctx, finalPath)
		if cErr != nil || !allowed {
			cleanupLocal()
			msg := fmt.Sprintf("已取消覆盖同名文件，保留原文件: %s", finalPath)
			if cErr != nil {
				msg = fmt.Sprintf("同名覆盖确认已取消: %v", cErr)
			}
			return fail("publishing", "local", "overwrite_declined", msg, "原文件保持不变，已清理本次临时文件")
		}
		overwrite = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		cleanupLocal()
		return fail("publishing", "local", "target_stat_failed", statErr.Error(), "本地目标文件未发布")
	}

	if emit != nil {
		_ = emit(control.TransferEvent{Phase: "publishing", RequestID: reqID, Message: "正在原子保存本地目标文件"})
	}
	pubStatus, pubErr := PublishLocalAtomicWithCheck(ctx, localPrep, verified, finalPath, overwrite, false, nil)
	res.PublishStatus = pubStatus
	cleanupLocal()
	if pubErr != nil {
		return fail("publishing", "local", "publish_failed", pubErr.Error(), "本地目标文件未发布，原文件保持不变")
	}

	res.Success = true
	res.Phase = "done"
	if res.CleanupStatus != control.CleanupCleaned && res.CleanupStatus != control.CleanupNotNeeded {
		res.Message = fmt.Sprintf("文件已保存到 %s，但本地临时目录清理异常", finalPath)
		res.SuggestedAction = "文件已保存成功，请仅核查并清理残留临时路径"
		return res
	}
	res.Message = fmt.Sprintf("保存完成：%s（免接入模式未核验远端 SHA-256）", finalPath)
	return res
}
