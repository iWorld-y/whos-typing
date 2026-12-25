package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"whos-typing/internal/control"
	"whos-typing/internal/shell"
	"whos-typing/internal/zmodem"
)

type realRemotePane struct {
	sh       *shell.Session
	pane     *pane
	mu       sync.Mutex
	screen   bytes.Buffer
	sendCh   chan []byte
	stopSend chan struct{}
	readDone chan struct{}
}

func (r *realRemotePane) screenText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.screen.String()
}

func (r *realRemotePane) waitScreen(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(r.screenText(), substr) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待屏幕出现 %q 超时；当前内容: %q", substr, r.screenText())
}

func (r *realRemotePane) waitReady(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		d := r.sh.SessionDiagnostic()
		if d.Remote == "ready" && !d.Unknown {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待远端 Bash 就绪超时: %+v", r.sh.SessionDiagnostic())
}

func (r *realRemotePane) close() {
	_ = r.sh.Close()
	select {
	case <-r.stopSend:
	default:
		close(r.stopSend)
	}
	select {
	case <-r.readDone:
	case <-time.After(3 * time.Second):
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func makeAttachedRemoteWorkspace(t *testing.T, count int) (*workspace, []*realRemotePane) {
	return makeAttachedRemoteWorkspaceWithPrompt(t, count, nil)
}

func makeAttachedRemoteWorkspaceWithPrompt(t *testing.T, count int, onPrompt func(paneID string, req shell.PromptTransferRequest)) (*workspace, []*realRemotePane) {
	t.Helper()
	if _, err := zmodem.FindLocalTool("sz"); err != nil {
		t.Skipf("本机缺少 sz: %v", err)
	}
	if _, err := zmodem.FindLocalTool("rz"); err != nil {
		t.Skipf("本机缺少 rz: %v", err)
	}
	t.Setenv("SHELL", "/bin/zsh")

	var remotes []*realRemotePane
	var mu sync.Mutex
	ws := newWorkspace(testIDs(t), func(id string, onExit func(int)) (*pane, error) {
		shDir := t.TempDir()
		sh, err := shell.New(shDir)
		if err != nil {
			return nil, err
		}
		if onPrompt != nil {
			paneID := id
			sh.SetPromptTransferHandler(func(req shell.PromptTransferRequest) {
				onPrompt(paneID, req)
			})
		}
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

		p := &pane{
			id:      id,
			ctx:     ctx,
			cancel:  cancel,
			view:    &controlView{control: sh},
			closeFn: rp.close,
		}
		p.target = controller{Session: sh, pane: p}
		rp.pane = p
		mu.Lock()
		remotes = append(remotes, rp)
		mu.Unlock()
		return p, nil
	})
	t.Cleanup(ws.shutdown)

	for i := range count {
		if _, err := ws.NewTab(i == 0); err != nil {
			t.Fatal(err)
		}
	}

	// 启动隔离嵌套交互式 Bash 并完成 remote_attach 握手。
	scriptDir := t.TempDir()
	for i, rp := range remotes {
		// 先等外层 zsh 初始化完成再启动内层 Bash。
		readyDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(readyDeadline) {
			if rp.sh.ControlStatus() != "" && strings.Contains(rp.screenText(), "") {
				// 试探外层是否完成初始化：等待短暂时间或直接检查诊断。
			}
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
			time.Sleep(30 * time.Millisecond)
		}
		_ = rp.sh.ReleaseControl()

		marker := fmt.Sprintf("WT_BASH_READY_%d", i+1)
		launcher := filepath.Join(scriptDir, fmt.Sprintf("launch-%d.sh", i+1))
		body := fmt.Sprintf("#!/bin/sh\nexport PS1='WT_P%d> '\nexport PATH='%s:/opt/homebrew/bin:/usr/local/bin'\nprintf '%s\\n'\nexec /bin/bash --noprofile --norc -i\n", i+1, os.Getenv("PATH"), marker)
		if err := os.WriteFile(launcher, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := rp.sh.Write([]byte(launcher + "\r")); err != nil {
			t.Fatal(err)
		}
		rp.waitScreen(t, marker, 8*time.Second)
		rp.waitScreen(t, fmt.Sprintf("WT_P%d> ", i+1), 5*time.Second)

		attachCtx, attachCancel := context.WithTimeout(context.Background(), 10*time.Second)
		scriptCh := make(chan string, 1)
		attachDone := make(chan error, 1)
		go func() {
			attachDone <- rp.sh.Attach(attachCtx, "bash", func(script string) error {
				scriptCh <- script
				return nil
			})
		}()
		var script string
		select {
		case script = <-scriptCh:
		case err := <-attachDone:
			attachCancel()
			t.Fatalf("会话 %d 接入提前失败: %v", i+1, err)
		case <-time.After(5 * time.Second):
			attachCancel()
			t.Fatalf("会话 %d 未生成接入命令", i+1)
		}
		if _, err := rp.sh.Write([]byte(script + "\r")); err != nil {
			attachCancel()
			t.Fatal(err)
		}
		select {
		case err := <-attachDone:
			attachCancel()
			if err != nil {
				t.Fatalf("会话 %d 远端接入失败: %v", i+1, err)
			}
		case <-time.After(8 * time.Second):
			attachCancel()
			t.Fatalf("会话 %d 远端接入超时", i+1)
		}
		rp.waitReady(t, 5*time.Second)
	}
	return ws, remotes
}

func all256BytesSample(repeat int) []byte {
	out := make([]byte, 0, repeat*256)
	for range repeat {
		for b := range 256 {
			out = append(out, byte(b))
		}
	}
	return out
}

func sha256Hex(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func runNextCommandMustSucceed(t *testing.T, sh *shell.Session, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	res := sh.Execute(ctx, "printf '"+token+"'")
	if res.Output != nil {
		defer os.Remove(res.Output.Name())
		defer res.Output.Close()
	}
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("传输后下一条命令执行失败: code=%d err=%v diag=%+v", res.ExitCode, res.Err, sh.SessionDiagnostic())
	}
	got, _ := io.ReadAll(res.Output)
	if !strings.Contains(string(got), token) {
		t.Fatalf("传输后下一条命令输出异常: got=%q want=%q", string(got), token)
	}
}

func TestRealRemoteBashUploadDownloadAndCopyAll256Bytes(t *testing.T) {
	ws, remotes := makeAttachedRemoteWorkspace(t, 2)
	s1 := remotes[0].pane.id
	s2 := remotes[1].pane.id

	workDir := t.TempDir()
	localDir := filepath.Join(workDir, "local")
	remoteADir := filepath.Join(workDir, "remote-a")
	remoteBDir := filepath.Join(workDir, "remote-b")
	for _, d := range []string{localDir, remoteADir, remoteBDir} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}

	sample := all256BytesSample(40) // 10,240 bytes covering every byte 0x00..0xFF
	wantSHA := sha256Hex(sample)
	localSrc := filepath.Join(localDir, "payload - '测试'.bin")
	if err := os.WriteFile(localSrc, sample, 0600); err != nil {
		t.Fatal(err)
	}
	remoteAFile := filepath.Join(remoteADir, "uploaded.bin")
	remoteBFile := filepath.Join(remoteBDir, "copied.bin")
	localDownloaded := filepath.Join(localDir, "downloaded.bin")

	// 1. 真实隔离 remote_attach Bash 上传（含传输中途切换焦点不改目标 + 核对两端 SHA-256 与下一条命令）。
	t.Run("upload all 256 bytes and focus switch does not alter target", func(t *testing.T) {
		var sawPlan, sawVerify bool
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res := ws.TransferFile(ctx, control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  s1,
			LocalPath:  localSrc,
			RemotePath: remoteAFile,
		}, func(ev control.TransferEvent) error {
			if ev.Phase == "plan" {
				sawPlan = true
				// 模拟传输期间切换焦点到 s2，目标必须仍固定在 s1。
				_ = ws.FocusSession(s2)
			}
			if ev.Phase == "verifying" {
				sawVerify = true
			}
			return nil
		})
		if !res.OK() {
			t.Fatalf("真实上传失败: %+v", res)
		}
		if !sawPlan || !sawVerify || res.FileBytes != int64(len(sample)) || res.SourceSHA256 != wantSHA || res.TargetSHA256 != wantSHA {
			t.Fatalf("上传结果核对失败: plan=%v verify=%v res=%+v", sawPlan, sawVerify, res)
		}
		gotBytes, err := os.ReadFile(remoteAFile)
		if err != nil || sha256Hex(gotBytes) != wantSHA {
			t.Fatalf("远端落点文件 SHA-256 不一致: err=%v", err)
		}
		// 确认远端父目录下没有残留 .wt-zmodem-* 临时目录。
		entries, _ := os.ReadDir(remoteADir)
		if len(entries) != 1 || entries[0].Name() != "uploaded.bin" {
			t.Fatalf("远端存在残留临时条目: %v", entries)
		}
		// 确认 stty 与提示符完全还原，紧接着可以执行普通命令。
		runNextCommandMustSucceed(t, remotes[0].sh, "AFTER_UPLOAD_OK")
	})

	// 2. 默认禁止覆盖 & 显式 --overwrite 原子替换。
	t.Run("default no overwrite and explicit overwrite", func(t *testing.T) {
		ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel1()
		refused := ws.TransferFile(ctx1, control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  s1,
			LocalPath:  localSrc,
			RemotePath: remoteAFile,
			Overwrite:  false,
		}, nil)
		if refused.Success || refused.PublishStatus != control.PublishNotPublished {
			t.Fatalf("默认模式应拒绝覆盖已存在目标: %+v", refused)
		}

		updated := []byte("overwritten-v2-content")
		localV2 := filepath.Join(localDir, "v2.bin")
		if err := os.WriteFile(localV2, updated, 0600); err != nil {
			t.Fatal(err)
		}
		ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel2()
		okRes := ws.TransferFile(ctx2, control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  s1,
			LocalPath:  localV2,
			RemotePath: remoteAFile,
			Overwrite:  true,
		}, nil)
		if !okRes.OK() || okRes.TargetSHA256 != sha256Hex(updated) {
			t.Fatalf("显式覆盖失败: %+v", okRes)
		}
		// 恢复原始 256-byte 样本以便后续 copy 和 download 测试。
		ctx3, cancel3 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel3()
		restoreRes := ws.TransferFile(ctx3, control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  s1,
			LocalPath:  localSrc,
			RemotePath: remoteAFile,
			Overwrite:  true,
		}, nil)
		if !restoreRes.OK() {
			t.Fatalf("恢复样本失败: %+v", restoreRes)
		}
	})

	// 3. 真实双会话内存复制（s1 -> local memory -> s2，本机不落盘）。
	t.Run("cross session memory relay copy with zero local file copy", func(t *testing.T) {
		beforeLocal, _ := os.ReadDir(localDir)
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		res := ws.TransferFile(ctx, control.TransferRequest{
			Direction:     control.TransferCopy,
			FromSessionID: s1,
			SourcePath:    remoteAFile,
			ToSessionID:   s2,
			DestPath:      remoteBFile,
		}, nil)
		if !res.OK() {
			t.Fatalf("跨会话复制失败: %+v", res)
		}
		if res.Channel != "zmodem_memory_relay" || res.SourceSHA256 != wantSHA || res.TargetSHA256 != wantSHA || res.FileBytes != int64(len(sample)) {
			t.Fatalf("跨会话复制元数据异常: %+v", res)
		}
		gotB, err := os.ReadFile(remoteBFile)
		if err != nil || sha256Hex(gotB) != wantSHA {
			t.Fatalf("目标会话落点 SHA-256 不一致: err=%v", err)
		}
		afterLocal, _ := os.ReadDir(localDir)
		if len(beforeLocal) != len(afterLocal) {
			t.Fatalf("跨会话复制不应在本机目录产生副本: before=%d after=%d", len(beforeLocal), len(afterLocal))
		}
		entriesB, _ := os.ReadDir(remoteBDir)
		if len(entriesB) != 1 || entriesB[0].Name() != "copied.bin" {
			t.Fatalf("目标会话残留临时条目: %v", entriesB)
		}
		// 确认两端会话在复制后都能继续正常执行命令。
		runNextCommandMustSucceed(t, remotes[0].sh, "AFTER_COPY_SRC_OK")
		runNextCommandMustSucceed(t, remotes[1].sh, "AFTER_COPY_DST_OK")
	})

	// 4. 真实隔离 remote_attach Bash 下载（从 s2 下载全部 256 字节值样本到本机）。
	t.Run("download all 256 bytes and run next command", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res := ws.TransferFile(ctx, control.TransferRequest{
			Direction:  control.TransferDownload,
			SessionID:  s2,
			RemotePath: remoteBFile,
			LocalPath:  localDownloaded,
		}, nil)
		if !res.OK() {
			t.Fatalf("真实下载失败: %+v", res)
		}
		if res.SourceSHA256 != wantSHA || res.TargetSHA256 != wantSHA || res.FileBytes != int64(len(sample)) {
			t.Fatalf("下载摘要或大小不符: %+v", res)
		}
		gotLocal, err := os.ReadFile(localDownloaded)
		if err != nil || sha256Hex(gotLocal) != wantSHA {
			t.Fatalf("本地落点文件 SHA-256 不一致: err=%v", err)
		}
		runNextCommandMustSucceed(t, remotes[1].sh, "AFTER_DOWNLOAD_OK")
	})

	// 5. 空文件双向端到端校验。
	t.Run("empty file upload and download", func(t *testing.T) {
		emptyLocal := filepath.Join(localDir, "empty.bin")
		emptyRemote := filepath.Join(remoteADir, "empty-remote.bin")
		emptyBack := filepath.Join(localDir, "empty-back.bin")
		if err := os.WriteFile(emptyLocal, nil, 0600); err != nil {
			t.Fatal(err)
		}
		ctxUp, cancelUp := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelUp()
		up := ws.TransferFile(ctxUp, control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  s1,
			LocalPath:  emptyLocal,
			RemotePath: emptyRemote,
		}, nil)
		if !up.OK() || up.FileBytes != 0 {
			t.Fatalf("空文件上传失败: %+v", up)
		}
		ctxDl, cancelDl := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelDl()
		dl := ws.TransferFile(ctxDl, control.TransferRequest{
			Direction:  control.TransferDownload,
			SessionID:  s1,
			RemotePath: emptyRemote,
			LocalPath:  emptyBack,
		}, nil)
		if !dl.OK() || dl.FileBytes != 0 {
			t.Fatalf("空文件下载失败: %+v", dl)
		}
	})

	// 6. 发布前 emit 断开 / 取消竞争测试：即使校验已完成，客户端在发布前断开也不得发布目标文件！
	t.Run("cancel before publish prevents overwriting target", func(t *testing.T) {
		existingLocal := filepath.Join(localDir, "preserve-me.bin")
		if err := os.WriteFile(existingLocal, []byte("original-intact"), 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res := ws.TransferFile(ctx, control.TransferRequest{
			Direction:  control.TransferDownload,
			SessionID:  s2,
			RemotePath: remoteBFile,
			LocalPath:  existingLocal,
			Overwrite:  true,
		}, func(ev control.TransferEvent) error {
			if ev.Phase == "publishing" {
				return errors.New("模拟 CLI 在发布前断开")
			}
			return nil
		})
		if res.Success || res.PublishStatus != control.PublishNotPublished {
			t.Fatalf("发布前断连必须中止发布: %+v", res)
		}
		got, _ := os.ReadFile(existingLocal)
		if string(got) != "original-intact" {
			t.Fatalf("原本地目标文件被误覆盖: %q", got)
		}
		runNextCommandMustSucceed(t, remotes[1].sh, "AFTER_CANCEL_PUBLISH_OK")
	})

	// 7. 同 ID、主机不符及反向并发复制冲突不死锁且无残留预留。
	t.Run("workspace conflict host mismatch and reverse copy concurrency", func(t *testing.T) {
		sameID := ws.TransferFile(context.Background(), control.TransferRequest{
			Direction:     control.TransferCopy,
			FromSessionID: s1,
			SourcePath:    remoteAFile,
			ToSessionID:   s1,
			DestPath:      remoteBFile,
		}, nil)
		if sameID.Success || sameID.PublishStatus != control.PublishNotPublished {
			t.Fatalf("相同会话 ID 应拒绝: %+v", sameID)
		}

		badHost := ws.TransferFile(context.Background(), control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  s1,
			LocalPath:  localSrc,
			RemotePath: filepath.Join(remoteADir, "never.bin"),
			ExpectHost: "wrong-host.invalid",
		}, nil)
		if badHost.Success || badHost.PublishStatus != control.PublishNotPublished {
			t.Fatalf("主机不符应拒绝: %+v", badHost)
		}
		if _, err := os.Stat(filepath.Join(remoteADir, "never.bin")); err == nil {
			t.Fatal("主机不符时不得创建目标文件")
		}

		// 并发反向复制：用较大样本与显式起跑屏障确保两次申请在预留阶段真正重叠，绝不死锁且无残留预留。
		raceSrcA := filepath.Join(remoteADir, "race-src-a.bin")
		raceSrcB := filepath.Join(remoteBDir, "race-src-b.bin")
		raceData := all256BytesSample(512) // 128 KiB，保证胜出方持有预留期间另一方必撞冲突
		if err := os.WriteFile(raceSrcA, raceData, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(raceSrcB, raceData, 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		var readyWG sync.WaitGroup
		readyWG.Add(2)
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var r1, r2 control.TransferResult
		go func() {
			defer wg.Done()
			readyWG.Done()
			<-startCh
			r1 = ws.TransferFile(ctx, control.TransferRequest{
				Direction:     control.TransferCopy,
				FromSessionID: s1,
				SourcePath:    raceSrcA,
				ToSessionID:   s2,
				DestPath:      filepath.Join(remoteBDir, "race-1.bin"),
			}, nil)
		}()
		go func() {
			defer wg.Done()
			readyWG.Done()
			<-startCh
			r2 = ws.TransferFile(ctx, control.TransferRequest{
				Direction:     control.TransferCopy,
				FromSessionID: s2,
				SourcePath:    raceSrcB,
				ToSessionID:   s1,
				DestPath:      filepath.Join(remoteADir, "race-2.bin"),
			}, nil)
		}()
		readyWG.Wait()
		close(startCh)
		wg.Wait()
		if !r1.OK() && !r2.OK() {
			t.Fatalf("反向并发复制至少应有一侧成功: r1=%+v r2=%+v", r1, r2)
		}
		if r1.OK() && r2.OK() {
			t.Fatalf("同一对会话反向并发复制不应同时占用成功: r1=%+v r2=%+v", r1, r2)
		}
		loser := r2
		if !r1.OK() {
			loser = r1
		}
		if loser.Reason != "session_busy" || loser.PublishStatus != control.PublishNotPublished {
			t.Fatalf("冲突失败侧应立即因 session_busy 返回且未发布: loser=%+v", loser)
		}
		runNextCommandMustSucceed(t, remotes[0].sh, "AFTER_RACE_1_OK")
		runNextCommandMustSucceed(t, remotes[1].sh, "AFTER_RACE_2_OK")
	})
}

func TestCrossSessionCopyAbortOnTakeOverAndSourceClose(t *testing.T) {
	// 1. 跨会话复制期间人工接管目标端：立即停止双方转发，不向被接管端发清理命令或终止信号，保留接管状态。
	t.Run("human takeover mid copy stops both ends", func(t *testing.T) {
		ws, remotes := makeAttachedRemoteWorkspace(t, 2)
		s1, s2 := remotes[0].pane.id, remotes[1].pane.id

		workDir := t.TempDir()
		srcFile := filepath.Join(workDir, "big.bin")
		// 构造较大样本确保有足够窗口在 transferring 期间触发接管。
		big := all256BytesSample(1200) // ~300 KiB
		if err := os.WriteFile(srcFile, big, 0600); err != nil {
			t.Fatal(err)
		}
		dstFile := filepath.Join(workDir, "dst-takeover.bin")

		var triggered atomic.Bool
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res := ws.TransferFile(ctx, control.TransferRequest{
			Direction:     control.TransferCopy,
			FromSessionID: s1,
			SourcePath:    srcFile,
			ToSessionID:   s2,
			DestPath:      dstFile,
		}, func(ev control.TransferEvent) error {
			if ev.Phase == "transferring" && triggered.CompareAndSwap(false, true) {
				remotes[1].sh.TakeOver()
			}
			return nil
		})
		if !triggered.Load() {
			t.Fatalf("未进入 transferring 阶段触发接管: %+v", res)
		}
		if res.Success || res.PublishStatus != control.PublishNotPublished {
			t.Fatalf("接管中止的复制不应发布目标: %+v", res)
		}
		if remotes[1].sh.ControlOwner() != shell.ControlHumanTakeover {
			t.Fatalf("目标端应保持人类接管状态: %v", remotes[1].sh.ControlOwner())
		}
		if _, err := os.Stat(dstFile); err == nil {
			t.Fatal("接管中止后不得创建最终目标文件")
		}
	})

	// 2. 跨会话复制期间源窗格关闭：立即中止转发并报告目标状态，不向未就绪目标提示符乱写命令。
	t.Run("source pane close mid copy stops relay safely", func(t *testing.T) {
		ws, remotes := makeAttachedRemoteWorkspace(t, 2)
		s1, s2 := remotes[0].pane.id, remotes[1].pane.id

		workDir := t.TempDir()
		srcFile := filepath.Join(workDir, "big2.bin")
		if err := os.WriteFile(srcFile, all256BytesSample(1200), 0600); err != nil {
			t.Fatal(err)
		}
		dstFile := filepath.Join(workDir, "dst-srcclose.bin")

		var closed atomic.Bool
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res := ws.TransferFile(ctx, control.TransferRequest{
			Direction:     control.TransferCopy,
			FromSessionID: s1,
			SourcePath:    srcFile,
			ToSessionID:   s2,
			DestPath:      dstFile,
		}, func(ev control.TransferEvent) error {
			if ev.Phase == "transferring" && closed.CompareAndSwap(false, true) {
				go ws.remove(s1, remotes[0].pane)
			}
			return nil
		})
		if !closed.Load() {
			t.Fatalf("未进入 transferring 阶段触发源窗格关闭: %+v", res)
		}
		if res.Success || res.PublishStatus != control.PublishNotPublished {
			t.Fatalf("源窗格关闭后不应发布目标: %+v", res)
		}
		if _, err := os.Stat(dstFile); err == nil {
			t.Fatal("源窗格关闭后不得创建最终目标文件")
		}
	})
}

func TestGUIPaneTransferCancelTabSwitchBindingExpiryAndUnsolicitedHandshake(t *testing.T) {
	ws, remotes := makeAttachedRemoteWorkspace(t, 2)
	s1 := remotes[0].pane.id
	s2 := remotes[1].pane.id

	tmpDir := t.TempDir()
	samplePath := filepath.Join(tmpDir, "gui-sample.bin")
	if err := os.WriteFile(samplePath, []byte("gui-content"), 0600); err != nil {
		t.Fatal(err)
	}
	remoteDst := filepath.Join(tmpDir, "gui-remote.bin")

	// 1. 用户在文件选择对话框取消 -> 不弹出确认、不启动工具、不读写文件。
	var pickerResult atomic.Bool
	view := &workspaceView{
		workspace: ws,
		update:    func(fn func()) { fn() },
		dialogs: fileDialogHooks{
			pickUploadFile: func(title string) (string, bool, error) {
				if !pickerResult.Load() {
					return "", false, nil
				}
				return samplePath, true, nil
			},
			pickDownloadDir: func(title string) (string, bool, error) {
				return "", false, nil
			},
		},
	}

	view.startPaneTransfer(s1, control.TransferUpload)
	time.Sleep(40 * time.Millisecond)
	ws.mu.Lock()
	if remotes[0].pane.transferConfirm != nil || remotes[0].pane.transferProgress != nil {
		ws.mu.Unlock()
		t.Fatal("文件选择取消后不应显示确认框或启动传输")
	}
	ws.mu.Unlock()

	// 2. 选择文件后弹出确认框 -> 切换标签页不改变绑定目标 -> 点击取消不创建目标文件。
	pickerResult.Store(true)
	view.startPaneTransfer(s1, control.TransferUpload)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ws.mu.Lock()
		hasConfirm := remotes[0].pane.transferConfirm != nil
		ws.mu.Unlock()
		if hasConfirm {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 切换焦点到 s2 后再切回 s1，确认框绑定的 sessionID 仍为 s1。
	if err := ws.FocusSession(s2); err != nil {
		t.Fatal(err)
	}
	if err := ws.FocusSession(s1); err != nil {
		t.Fatal(err)
	}
	ws.mu.Lock()
	confirm := remotes[0].pane.transferConfirm
	if confirm == nil || confirm.sessionID != s1 {
		ws.mu.Unlock()
		t.Fatalf("切换标签后确认框绑定丢失或变化: %+v", confirm)
	}
	confirm.remotePath = remoteDst
	ws.mu.Unlock()

	tester := ui.NewTester(func(c *ui.Context) {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		view.viewPaneTransfer(c, remotes[0].pane)
	}, 640, 320)
	tester.Frame()
	if !tester.HasText("确认上传文件到远端") || !tester.HasText("允许覆盖已存在的目标文件") {
		t.Fatalf("确认框缺少必要元素: %v", tester.Texts())
	}
	if err := tester.Click("取消"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if _, err := os.Stat(remoteDst); err == nil {
		t.Fatal("取消确认后不得创建目标文件")
	}

	// 3. 确认提交前绑定失效（人工接管或远端未就绪）-> 点击开始传输拒绝并不创建目标文件。
	view.startPaneTransfer(s1, control.TransferUpload)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ws.mu.Lock()
		hasConfirm := remotes[0].pane.transferConfirm != nil
		ws.mu.Unlock()
		if hasConfirm {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 在用户点击“开始传输”前模拟远端退出/失效。
	remotes[0].sh.TakeOver()
	ws.mu.Lock()
	remotes[0].pane.transferConfirm.remotePath = remoteDst
	ws.mu.Unlock()
	// 构造一个已进入 ControlHumanTakeover 的状态：先设为 Agent 再 TakeOver。
	// 若当前为 ControlHuman，直接用未就绪标记（向远端输入未提交字符使其 not_ready）。
	_, _ = remotes[0].sh.Write([]byte("partial-input"))
	time.Sleep(30 * time.Millisecond)

	tester.Frame()
	if err := tester.Click("开始传输"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if !tester.HasText("未启动传输") {
		t.Fatalf("确认前绑定失效时应拒绝启动: %v", tester.Texts())
	}
	if _, err := os.Stat(remoteDst); err == nil {
		t.Fatal("绑定失效拒绝后不得创建目标文件")
	}

	// 4. 未经请求的 ZMODEM 握手输出（远端打印 ZRINIT/ZRQINIT）绝不能触发确认框或访问本地文件。
	if _, err := remotes[1].sh.Write([]byte("printf '**\\030B00000000000000\\r\\n'\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	ws.mu.Lock()
	unsolicitedConfirm := remotes[1].pane.transferConfirm
	unsolicitedProgress := remotes[1].pane.transferProgress
	ws.mu.Unlock()
	if unsolicitedConfirm != nil || unsolicitedProgress != nil {
		t.Fatalf("未经请求的握手输出不得触发传输 UI 或访问文件: confirm=%v progress=%v", unsolicitedConfirm, unsolicitedProgress)
	}
}

func TestWorkspaceViewNoTopBarTransferButtonAndContextMenuNoDeadlock(t *testing.T) {
	ws, remotes := makeAttachedRemoteWorkspace(t, 2)
	s1 := remotes[0].pane.id
	if err := ws.FocusSession(s1); err != nil {
		t.Fatal(err)
	}

	picked := make(chan string, 4)
	view := &workspaceView{
		workspace: ws,
		update:    func(fn func()) { fn() },
		dialogs: fileDialogHooks{
			pickUploadFile: func(title string) (string, bool, error) {
				picked <- "upload"
				return "", false, nil
			},
			pickDownloadDir: func(title string) (string, bool, error) {
				picked <- "download"
				return "", false, nil
			},
		},
	}

	tester := ui.NewTester(view.view, 760, 480)
	tester.SetFocused(true)
	tester.Frame()

	// 1. 顶栏不得再显示“传输”按钮。
	if tester.HasText("传输") {
		t.Fatalf("顶栏不应再显示“传输”按钮，当前文本: %v", tester.Texts())
	}
	if err := tester.Click("传输"); err == nil {
		t.Fatal("顶栏不应存在可点击的“传输”按钮")
	}

	// 2. 窗格标签右键菜单保留“上传文件…”和“下载文件…”，且在已持有 w.mu 的视图回调内无死锁。
	for _, tc := range []struct {
		item string
		want string
	}{
		{"上传文件…", "upload"},
		{"下载文件…", "download"},
	} {
		done := make(chan error, 1)
		go func() {
			// 在持 w.mu 状态下同步调用 startPaneTransferLocked 验证同锁路径不死锁。
			ws.mu.Lock()
			view.startPaneTransferLocked(s1, tc.want)
			ws.mu.Unlock()
			done <- nil
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("调用右键传输菜单 %s 失败: %v", tc.item, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("右键传输回调 %s 触发了 w.mu 同锁死锁", tc.item)
		}
		select {
		case got := <-picked:
			if got != tc.want {
				t.Fatalf("触发方向 = %q，期望 %q", got, tc.want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("选择 %s 后未打开对应选择器", tc.item)
		}
	}
}

func TestPromptInitiatedTransferDialogFlowAndSafety(t *testing.T) {
	// 0. 路径解析边界单元测试：支持 ./file、保留合法结尾空格、严禁静默折叠 .. 或剥离尾斜杠。
	if got := resolvePromptDownloadRemotePath("/srv/work", "./file.txt"); got != "/srv/work/file.txt" {
		t.Fatalf("./file.txt 应解析为 /srv/work/file.txt，实际 %q", got)
	}
	if got := resolvePromptDownloadRemotePath("/srv/work", "目录/a b.txt "); got != "/srv/work/目录/a b.txt " {
		t.Fatalf("带结尾空格的合法文件名必须原样保留，实际 %q", got)
	}
	if got := resolvePromptDownloadRemotePath("/srv/work", "link/../a.txt"); control.ValidateRemotePath(got) == nil {
		t.Fatalf("含 .. 的相对路径绝不能默默折叠为另一合法路径: got=%q", got)
	}
	if got := resolvePromptDownloadRemotePath("/srv/work", "dir/"); control.ValidateRemotePath(got) == nil {
		t.Fatalf("含尾斜杠的路径绝不能默默剥离斜杠变成文件: got=%q", got)
	}
	if got := suggestRemotePath("", "/tmp/a.bin"); got != "" {
		t.Fatalf("远端目录无法确认时不得猜测根路径，应留空让用户填写: %q", got)
	}
	if got := suggestRemotePath("/srv/work/", "/tmp/trail .bin "); got != "/srv/work/trail .bin " {
		t.Fatalf("suggestRemotePath 必须保留合法结尾空格: %q", got)
	}
	if got := resolvePromptDownloadRemotePath("", "目录/a b.txt"); got != "" {
		t.Fatalf("远端目录无法确认时相对下载路径应留空让用户填写: %q", got)
	}

	// 1. 接入前即绑定 GUI 提示符回调，使真实隔离 Bash 安装 __wt_ztr 临时入口。
	var viewRef atomic.Pointer[workspaceView]
	ws, remotes := makeAttachedRemoteWorkspaceWithPrompt(t, 2, func(paneID string, req shell.PromptTransferRequest) {
		if v := viewRef.Load(); v != nil {
			v.handlePromptTransfer(paneID, req)
		}
	})
	s1, s2 := remotes[0].pane.id, remotes[1].pane.id
	tmpDir := t.TempDir()
	localUpload := filepath.Join(tmpDir, "app build.bin ") // 含中间与结尾空格的合法文件名
	sampleData := all256BytesSample(8)                     // 2048 字节全字节值样本
	if err := os.WriteFile(localUpload, sampleData, 0600); err != nil {
		t.Fatal(err)
	}
	downloadDir := filepath.Join(tmpDir, "dl-folder")
	if err := os.Mkdir(downloadDir, 0700); err != nil {
		t.Fatal(err)
	}

	type dialogCall struct {
		kind string
	}
	dialogCh := make(chan dialogCall, 12)
	var dialogRespMu sync.Mutex
	var nextUploadPath string
	var nextUploadOK bool
	var nextDownloadDir string
	var nextDownloadOK bool
	var gateMu sync.Mutex
	dialogGate := make(chan struct{})
	close(dialogGate)

	var updateMu sync.Mutex
	var updateCalls atomic.Int32
	view := &workspaceView{
		workspace: ws,
		update: func(fn func()) {
			updateCalls.Add(1)
			updateMu.Lock()
			defer updateMu.Unlock()
			fn()
		},
		dialogs: fileDialogHooks{
			pickUploadFile: func(title string) (string, bool, error) {
				dialogCh <- dialogCall{kind: "upload"}
				gateMu.Lock()
				g := dialogGate
				gateMu.Unlock()
				<-g
				dialogRespMu.Lock()
				p, ok := nextUploadPath, nextUploadOK
				dialogRespMu.Unlock()
				return p, ok, nil
			},
			pickDownloadDir: func(title string) (string, bool, error) {
				dialogCh <- dialogCall{kind: "download_dir"}
				gateMu.Lock()
				g := dialogGate
				gateMu.Unlock()
				<-g
				dialogRespMu.Lock()
				p, ok := nextDownloadDir, nextDownloadOK
				dialogRespMu.Unlock()
				return p, ok, nil
			},
		},
	}
	ws.onPromptTransfer = view.handlePromptTransfer
	viewRef.Store(view)

	waitDialog := func(label string) dialogCall {
		t.Helper()
		select {
		case c := <-dialogCh:
			return c
		case <-time.After(5 * time.Second):
			t.Fatalf("等待 %s 打开文件选择框超时", label)
			return dialogCall{}
		}
	}
	waitConfirm := func(p *pane) *paneTransferConfirm {
		t.Helper()
		dl := time.Now().Add(3 * time.Second)
		for time.Now().Before(dl) {
			ws.mu.Lock()
			c := p.transferConfirm
			ws.mu.Unlock()
			if c != nil {
				return c
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("等待窗格 %s 出现确认框超时", p.id)
		return nil
	}

	// 2. 真实端到端：在已接入 Bash 提示符手输 rz -> 弹出上传框 -> 取消 -> 不启动工具且可立即续输普通命令。
	dialogRespMu.Lock()
	nextUploadPath, nextUploadOK = "", false
	dialogRespMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("rz\r")); err != nil {
		t.Fatal(err)
	}
	if call := waitDialog("真实输入 rz"); call.kind != "upload" {
		t.Fatalf("rz 应打开上传文件选择框: %+v", call)
	}
	time.Sleep(40 * time.Millisecond)
	ws.mu.Lock()
	if remotes[0].pane.transferConfirm != nil || remotes[0].pane.transferProgress != nil {
		ws.mu.Unlock()
		t.Fatal("取消 rz 选择后不应挂载确认框或启动传输")
	}
	ws.mu.Unlock()
	runNextCommandMustSucceed(t, remotes[0].sh, "AFTER_PROMPT_RZ_CANCEL_OK")
	_ = remotes[0].sh.ReleaseControl()

	// 3. 真实端到端：在已接入 Bash 提示符手输带空格与结尾空格的 sz '目录/a b.txt ' -> 弹出文件夹选择器 -> 确认框按所选文件夹拼接原名并保留尾空格 -> 取消后可续输。
	dialogRespMu.Lock()
	nextDownloadDir, nextDownloadOK = downloadDir, true
	dialogRespMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("sz '目录/a b.txt '\r")); err != nil {
		t.Fatal(err)
	}
	if call := waitDialog("真实输入 sz 带空格"); call.kind != "download_dir" {
		t.Fatalf("sz 应打开文件夹选择器: %+v", call)
	}
	conf := waitConfirm(remotes[0].pane)
	if !strings.HasSuffix(conf.remotePath, "/目录/a b.txt ") || conf.localDir != downloadDir {
		t.Fatalf("sz 确认框路径应保留相对目录与结尾空格并记录接收文件夹: remote=%q dir=%q", conf.remotePath, conf.localDir)
	}
	previewTarget, pErr := resolveAttachedDownloadLocalPath(conf.localDir, conf.remotePath)
	if pErr != nil || previewTarget != filepath.Join(downloadDir, "a b.txt ") {
		t.Fatalf("目标保存路径应自动保留原文件名及结尾空格: got=%q err=%v", previewTarget, pErr)
	}
	// 取消确认框后立即验证原 Bash 可继续执行普通命令。
	ws.mu.Lock()
	conf.closed = true
	remotes[0].pane.transferConfirm = nil
	ws.mu.Unlock()
	runNextCommandMustSucceed(t, remotes[0].sh, "AFTER_PROMPT_SZ_CANCEL_OK")
	_ = remotes[0].sh.ReleaseControl()

	// 4. 真实输入含 .. 和尾斜杠的 sz：绝不能默默折叠为另一合法路径，点击提交时必须被 ValidateRemotePath 拒绝。
	for _, badCmd := range []string{"sz 'link/../a.txt'\r", "sz 'dir/'\r"} {
		if _, err := remotes[0].sh.Write([]byte(badCmd)); err != nil {
			t.Fatal(err)
		}
		if call := waitDialog(badCmd); call.kind != "download_dir" {
			t.Fatalf("下载应使用文件夹选择器: %+v", call)
		}
		c := waitConfirm(remotes[0].pane)
		ws.mu.Lock()
		view.submitPaneTransfer(c)
		errMsg := c.errMessage
		c.closed = true
		remotes[0].pane.transferConfirm = nil
		ws.mu.Unlock()
		if errMsg == "" {
			t.Fatalf("含 .. 或尾斜杠的 %q 必须被校验拒绝而不能静默提交", badCmd)
		}
	}

	// 5. 真实输入裸 sz：打开文件夹选择器，未补全远端源路径时拒绝提交。
	if _, err := remotes[0].sh.Write([]byte("sz\r")); err != nil {
		t.Fatal(err)
	}
	if call := waitDialog("真实输入裸 sz"); call.kind != "download_dir" {
		t.Fatalf("裸 sz 应打开文件夹选择器: %+v", call)
	}
	conf = waitConfirm(remotes[0].pane)
	if conf.remotePath != "" || conf.localDir != downloadDir {
		t.Fatalf("裸 sz 远端源路径初始应为空且保留所选文件夹: remote=%q dir=%q", conf.remotePath, conf.localDir)
	}
	ws.mu.Lock()
	view.submitPaneTransfer(conf)
	errMsg := conf.errMessage
	conf.closed = true
	remotes[0].pane.transferConfirm = nil
	ws.mu.Unlock()
	if errMsg == "" {
		t.Fatal("裸 sz 未补全远端源路径时不得启动下载")
	}

	// 6. 在启用提示符回调的隔离远端 Bash 上经真实 GUI 确认路径提交（submitPaneTransfer）单文件上传与下载（文件名含结尾空格），
	// 证明 GUI bootstrap 临时 rz/sz 入口绝不干扰内部 ZMODEM 工具收发，且 submitPaneTransfer 不截断结尾空格。
	remoteDir := t.TempDir()
	remoteUploaded := filepath.Join(remoteDir, "app build.bin ")
	wantSHA := sha256Hex(sampleData)

	dialogRespMu.Lock()
	nextUploadPath, nextUploadOK = localUpload, true
	dialogRespMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("rz\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("真实上传 rz")
	upConf := waitConfirm(remotes[0].pane)
	ws.mu.Lock()
	upConf.remotePath = remoteUploaded
	view.submitPaneTransfer(upConf)
	upSubmitErr := upConf.errMessage
	ws.mu.Unlock()
	if upSubmitErr != "" {
		t.Fatalf("submitPaneTransfer 提交带结尾空格路径失败: %q", upSubmitErr)
	}
	waitTransferDone := func(label string) control.TransferResult {
		t.Helper()
		dl := time.Now().Add(30 * time.Second)
		for time.Now().Before(dl) {
			ws.mu.Lock()
			pr := remotes[0].pane.transferProgress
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
	upRes := waitTransferDone("启用提示符回调后的真实 GUI 上传")
	if !upRes.OK() || upRes.TargetSHA256 != wantSHA {
		t.Fatalf("启用提示符回调后的真实单文件上传失败: %+v", upRes)
	}
	gotRemoteBytes, err := os.ReadFile(remoteUploaded)
	if err != nil || sha256Hex(gotRemoteBytes) != wantSHA {
		t.Fatalf("带结尾空格的远端落点文件校验失败（确认未被 TrimSpace 改名）: err=%v", err)
	}
	ws.mu.Lock()
	if remotes[0].pane.transferProgress != nil {
		remotes[0].pane.transferProgress.dismiss()
		remotes[0].pane.transferProgress = nil
	}
	ws.mu.Unlock()

	dialogRespMu.Lock()
	nextDownloadDir, nextDownloadOK = downloadDir, true
	dialogRespMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("sz '" + remoteUploaded + "'\r")); err != nil {
		t.Fatal(err)
	}
	if call := waitDialog("真实下载 sz"); call.kind != "download_dir" {
		t.Fatalf("真实下载 sz 应打开文件夹选择器: %+v", call)
	}
	dlConf := waitConfirm(remotes[0].pane)
	if dlConf.remotePath != remoteUploaded || dlConf.localDir != downloadDir {
		t.Fatalf("真实下载 sz 远端路径与接收文件夹异常: remote=%q dir=%q", dlConf.remotePath, dlConf.localDir)
	}
	ws.mu.Lock()
	view.submitPaneTransfer(dlConf)
	dlSubmitErr := dlConf.errMessage
	ws.mu.Unlock()
	if dlSubmitErr != "" {
		t.Fatalf("submitPaneTransfer 提交真实下载失败: %q", dlSubmitErr)
	}
	dlRes := waitTransferDone("启用提示符回调后的真实 GUI 下载")
	if !dlRes.OK() || dlRes.TargetSHA256 != wantSHA {
		t.Fatalf("启用提示符回调后的真实单文件下载失败: %+v", dlRes)
	}
	expectedDownloaded := filepath.Join(downloadDir, "app build.bin ")
	gotLocalBytes, err := os.ReadFile(expectedDownloaded)
	if err != nil || sha256Hex(gotLocalBytes) != wantSHA {
		t.Fatalf("带结尾空格的本地文件夹落点文件校验失败 (%s): err=%v", expectedDownloaded, err)
	}
	runNextCommandMustSucceed(t, remotes[0].sh, "AFTER_PROMPT_REAL_TRANSFER_OK")
	_ = remotes[0].sh.ReleaseControl()

	// 7. 清理已完成成功提示后验证：选择期间切换标签到 s2 确认框仍只挂在原发起窗格 s1；
	// 旧/不匹配 RemoteToken 必须经 v.update 在 UI 线程报告错误且不打开选择框。
	ws.mu.Lock()
	if remotes[0].pane.transferProgress != nil {
		remotes[0].pane.transferProgress.dismiss()
		remotes[0].pane.transferProgress = nil
	}
	ws.mu.Unlock()

	binding1, _, err := remotes[0].sh.CaptureTransferBinding()
	if err != nil {
		t.Fatal(err)
	}
	beforeUpdateCalls := updateCalls.Load()
	view.handlePromptTransfer(s1, shell.PromptTransferRequest{
		Direction:   control.TransferUpload,
		RemoteToken: "stale-token",
		RemoteCWD:   "/srv/work",
	})
	if updateCalls.Load() <= beforeUpdateCalls {
		t.Fatal("handlePromptTransfer 必须经 v.update 在 UI 线程更新状态并触发重绘")
	}
	updateMu.Lock()
	staleMsg := view.message
	updateMu.Unlock()
	if !strings.Contains(staleMsg, "代次") {
		t.Fatalf("旧 token 错误应通过 UI 线程写入 v.message: %q", staleMsg)
	}
	select {
	case c := <-dialogCh:
		t.Fatalf("绑定代次不符时不得打开文件选择框: %+v", c)
	case <-time.After(40 * time.Millisecond):
	}

	dialogRespMu.Lock()
	nextUploadPath, nextUploadOK = localUpload, true
	dialogRespMu.Unlock()
	gateMu.Lock()
	dialogGate = make(chan struct{})
	g1 := dialogGate
	gateMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("rz\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("切标签场景 rz")
	if err := ws.FocusSession(s2); err != nil {
		t.Fatal(err)
	}
	close(g1)
	conf = waitConfirm(remotes[0].pane)
	ws.mu.Lock()
	s2Confirm := remotes[1].pane.transferConfirm
	conf.closed = true
	remotes[0].pane.transferConfirm = nil
	ws.mu.Unlock()
	if conf.sessionID != s1 || s2Confirm != nil {
		t.Fatalf("切换标签后确认框仍须绑定在原窗格 s1: conf=%+v s2=%v", conf, s2Confirm)
	}

	// 8. 选择框打开期间原窗格远端退出/绑定失效，返回后必须中止且不挂载确认框。
	gateMu.Lock()
	dialogGate = make(chan struct{})
	g2 := dialogGate
	gateMu.Unlock()
	if _, err := remotes[0].sh.Write([]byte("rz\r")); err != nil {
		t.Fatal(err)
	}
	waitDialog("断线失效场景 rz")
	if _, err := remotes[0].sh.Write([]byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	detachDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(detachDeadline) {
		if remotes[0].sh.SessionDiagnostic().Remote == "none" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	close(g2)
	time.Sleep(60 * time.Millisecond)
	ws.mu.Lock()
	staleConfirm := remotes[0].pane.transferConfirm
	ws.mu.Unlock()
	if staleConfirm != nil {
		t.Fatalf("选择期间远端退出失效后不得挂载确认框: %+v", staleConfirm)
	}
	_ = binding1
}

func TestTransferSuccessAutoDismissAfter10Seconds(t *testing.T) {
	type fakeTimer struct {
		dur     time.Duration
		fn      func()
		stopped bool
	}
	var mu sync.Mutex
	var timers []*fakeTimer

	ws := newWorkspace(testIDs(t), func(id string, onExit func(int)) (*pane, error) {
		ctx, cancel := context.WithCancel(context.Background())
		return &pane{id: id, ctx: ctx, cancel: cancel, view: &controlView{}}, nil
	})
	t.Cleanup(ws.shutdown)
	ws.transferAfter = func(d time.Duration, fn func()) func() {
		ft := &fakeTimer{dur: d, fn: fn}
		mu.Lock()
		timers = append(timers, ft)
		mu.Unlock()
		return func() {
			mu.Lock()
			ft.stopped = true
			mu.Unlock()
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
	ws.mu.Lock()
	p1, p2 := ws.panes[c1.SessionID], ws.panes[c2.SessionID]
	ws.mu.Unlock()

	view := &workspaceView{workspace: ws, update: func(fn func()) { fn() }}
	tester := ui.NewTester(func(c *ui.Context) {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		view.viewPaneTransfer(c, p1)
	}, 640, 360)

	// 1. 上传成功且清理完成 -> 恰好注册 10s 计时器；期间点击、失焦、切换标签均不重置也不取消；到期后自动关闭。
	upOK := control.TransferResult{
		Direction:     control.TransferUpload,
		Phase:         "done",
		Success:       true,
		FileBytes:     128,
		PublishStatus: control.PublishPublished,
		CleanupStatus: control.CleanupCleaned,
		Message:       "上传完成",
	}
	ws.showPaneTransferResult(p1, upOK)
	mu.Lock()
	if len(timers) != 1 || timers[0].dur != 10*time.Second || timers[0].stopped {
		mu.Unlock()
		t.Fatalf("上传成功应注册 10s 自动关闭计时器: %+v", timers)
	}
	t1 := timers[0]
	mu.Unlock()

	// 点击提示区域、失焦、切换标签到 p2 再切回，都不应新增或重置计时器。
	tester.SetFocused(true)
	tester.Frame()
	if !tester.HasText("上传完成") {
		t.Fatalf("成功提示未展示: %v", tester.Texts())
	}
	_ = tester.Click("上传完成")
	tester.SetFocused(false)
	_ = ws.FocusSession(p2.id)
	_ = ws.FocusSession(p1.id)
	tester.Frame()
	mu.Lock()
	if len(timers) != 1 || t1.stopped {
		mu.Unlock()
		t.Fatalf("用户交互/失焦/切换标签不应重置或取消成功计时器: count=%d stopped=%t", len(timers), t1.stopped)
	}
	mu.Unlock()

	// 10s 到期触发自动关闭。
	t1.fn()
	ws.mu.Lock()
	afterAuto := p1.transferProgress
	ws.mu.Unlock()
	if afterAuto != nil {
		t.Fatal("10 秒到期后应自动关闭成功提示")
	}

	// 2. 下载成功且无需清理 -> 同样 10s 自动关闭；用户提前手动点击“关闭”后停止计时器，旧回调再触发也不影响后续结果。
	dlOK := control.TransferResult{
		Direction:     control.TransferDownload,
		Phase:         "done",
		Success:       true,
		FileBytes:     64,
		PublishStatus: control.PublishPublished,
		CleanupStatus: control.CleanupNotNeeded,
		Message:       "下载完成",
	}
	ws.showPaneTransferResult(p1, dlOK)
	mu.Lock()
	if len(timers) != 2 || timers[1].dur != 10*time.Second {
		mu.Unlock()
		t.Fatalf("下载成功应注册 10s 计时器: %+v", timers)
	}
	t2 := timers[1]
	mu.Unlock()

	tester.Frame()
	if err := tester.Click("关闭"); err != nil {
		t.Fatalf("手动点击关闭失败: %v", err)
	}
	tester.Frame()
	mu.Lock()
	stoppedAfterManual := t2.stopped
	mu.Unlock()
	if !stoppedAfterManual {
		t.Fatal("手动提前关闭应停止原计时器")
	}

	// 3. 连续传输：p1 开始新进度，旧计时器回调即使再触发也不得关闭新进度或影响 p2。
	ws.showPaneTransferResult(p1, upOK)
	mu.Lock()
	t3 := timers[len(timers)-1]
	mu.Unlock()
	newProg := newPaneTransferProgress(control.TransferUpload, nil)
	ws.attachPaneProgress([]*boundEndpoint{{id: p1.id, pane: p1}}, newProg)
	ws.showPaneTransferResult(p2, dlOK)
	mu.Lock()
	t3Stopped := t3.stopped
	mu.Unlock()
	if !t3Stopped {
		t.Fatal("同一窗格发起新传输时应停止上一次成功计时器")
	}
	t3.fn()
	t2.fn()
	ws.mu.Lock()
	if p1.transferProgress != newProg || p2.transferProgress == nil {
		ws.mu.Unlock()
		t.Fatal("旧计时器到期不得影响新传输进度或其他窗格")
	}
	ws.mu.Unlock()

	// 4. 窗格销毁应停止其成功计时器且旧回调触发不崩溃。
	mu.Lock()
	tP2 := timers[len(timers)-1]
	mu.Unlock()
	ws.remove(p2.id, nil)
	mu.Lock()
	p2TimerStopped := tP2.stopped
	mu.Unlock()
	if !p2TimerStopped {
		t.Fatal("销毁窗格时应停止其成功自动关闭计时器")
	}
	tP2.fn()

	// 5. 失败、取消、发布未知、清理失败/未知以及跨会话复制均不得注册成功自动关闭计时器。
	mu.Lock()
	baseTimers := len(timers)
	mu.Unlock()
	for _, nonEligible := range []control.TransferResult{
		{Direction: control.TransferUpload, Success: false, PublishStatus: control.PublishNotPublished, CleanupStatus: control.CleanupCleaned, Reason: "verify_failed"},
		{Direction: control.TransferDownload, Success: false, PublishStatus: control.PublishNotPublished, CleanupStatus: control.CleanupNotNeeded, Reason: "cancelled"},
		{Direction: control.TransferUpload, Success: false, PublishStatus: control.PublishUnknown, CleanupStatus: control.CleanupUnknown, Reason: "publish_unknown"},
		{Direction: control.TransferUpload, Success: true, PublishStatus: control.PublishPublished, CleanupStatus: control.CleanupFailed},
		{Direction: control.TransferDownload, Success: true, PublishStatus: control.PublishPublished, CleanupStatus: control.CleanupUnknown},
		{Direction: control.TransferCopy, Success: true, PublishStatus: control.PublishPublished, CleanupStatus: control.CleanupCleaned},
	} {
		ws.showPaneTransferResult(p1, nonEligible)
	}
	mu.Lock()
	afterNonEligible := len(timers)
	mu.Unlock()
	if afterNonEligible != baseTimers {
		t.Fatalf("失败/取消/未知/清理异常/跨会话复制不应启动 10s 自动关闭计时器: before=%d after=%d", baseTimers, afterNonEligible)
	}
}

func TestGUIBindingGenerationReconnectErrorVisibilityAndProgressUI(t *testing.T) {
	ws, remotes := makeAttachedRemoteWorkspace(t, 1)
	s1 := remotes[0].pane.id
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "local.bin")
	if err := os.WriteFile(srcFile, []byte("hello-binding"), 0600); err != nil {
		t.Fatal(err)
	}
	dstFile := filepath.Join(tmpDir, "remote.bin")

	// 1. 捕获原接入代次后，在同一台主机上退出并重新接入新的远端 Bash（同主机重连 -> 新 token）。
	binding, _, err := remotes[0].sh.CaptureTransferBinding()
	if err != nil {
		t.Fatalf("捕获绑定失败: %v", err)
	}
	// 主动结束原内层 Bash 并重新起一个内层 Bash 接入，模拟同主机重连。
	if _, err := remotes[0].sh.Write([]byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if remotes[0].sh.SessionDiagnostic().Remote == "none" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	reLauncher := filepath.Join(tmpDir, "relaunch.sh")
	body := fmt.Sprintf("#!/bin/sh\nexport PS1='WT_RE> '\nexport PATH='%s:/opt/homebrew/bin:/usr/local/bin'\nprintf 'WT_REATTACH_READY\\n'\nexec /bin/bash --noprofile --norc -i\n", os.Getenv("PATH"))
	if err := os.WriteFile(reLauncher, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := remotes[0].sh.Write([]byte(reLauncher + "\r")); err != nil {
		t.Fatal(err)
	}
	remotes[0].waitScreen(t, "WT_REATTACH_READY", 6*time.Second)
	remotes[0].waitScreen(t, "WT_RE> ", 5*time.Second)

	scriptCh := make(chan string, 1)
	attachDone := make(chan error, 1)
	go func() {
		attachDone <- remotes[0].sh.Attach(context.Background(), "bash", func(s string) error {
			scriptCh <- s
			return nil
		})
	}()
	script := <-scriptCh
	if _, err := remotes[0].sh.Write([]byte(script + "\r")); err != nil {
		t.Fatal(err)
	}
	if err := <-attachDone; err != nil {
		t.Fatalf("重新接入失败: %v", err)
	}
	remotes[0].waitReady(t, 5*time.Second)

	// 使用旧 binding 发起 GUI 传输：必须在预留临界区拒绝，不发命令，且把错误直接展示在窗格上。
	res := ws.runTransferWithBinding(context.Background(), control.TransferRequest{
		Direction:  control.TransferUpload,
		SessionID:  s1,
		LocalPath:  srcFile,
		RemotePath: dstFile,
	}, false, remotes[0].pane, &binding, nil)
	if res.Success || res.PublishStatus != control.PublishNotPublished {
		t.Fatalf("同主机重连后旧绑定应被拒绝: %+v", res)
	}
	if _, err := os.Stat(dstFile); err == nil {
		t.Fatal("旧绑定拒绝后不得创建目标文件")
	}
	ws.mu.Lock()
	prog := remotes[0].pane.transferProgress
	ws.mu.Unlock()
	if prog == nil {
		t.Fatal("GUI 预检/预留失败必须在窗格显示错误，不能静默丢弃")
	}

	// 2. 验证 publishing/cleaning 事件不重置已传字节，且终态展示双端 SHA-256、权限、失败原因和核查建议。
	st := newPaneTransferProgress(control.TransferUpload, nil)
	st.applyEvent(control.TransferEvent{
		Phase: "plan",
		Source: &control.TransferEndpoint{
			Path:        "/tmp/a.bin",
			Permissions: "读取本地源文件",
		},
		Target: &control.TransferEndpoint{
			Path:        "/srv/a.bin",
			Permissions: "远端父目录可写",
		},
		TotalBytes: 2048,
	})
	st.applyEvent(control.TransferEvent{Phase: "transferring", TotalBytes: 2048, TransferredBytes: 2048})
	st.applyEvent(control.TransferEvent{Phase: "publishing"})
	st.applyEvent(control.TransferEvent{Phase: "cleaning"})
	st.mu.Lock()
	keptBytes := st.transferredBytes
	st.mu.Unlock()
	if keptBytes != 2048 {
		t.Fatalf("publishing/cleaning 缺省事件重置了 GUI 已传字节: got=%d want=2048", keptBytes)
	}

	st.finish(control.TransferResult{
		Direction:       control.TransferUpload,
		Phase:           "verifying",
		Success:         false,
		FileBytes:       2048,
		SourceSHA256:    "1111111111111111111111111111111111111111111111111111111111111111",
		TargetSHA256:    "2222222222222222222222222222222222222222222222222222222222222222",
		PublishStatus:   control.PublishNotPublished,
		CleanupStatus:   control.CleanupFailed,
		FailedEndpoint:  "target",
		Reason:          "verify_failed",
		Message:         "摘要不匹配",
		SuggestedAction: "请核对远端文件后重试",
		Cleanup: &control.TransferCleanup{
			Status:          control.CleanupFailed,
			TempPath:        "/srv/.wt-zmodem-xyz",
			RequestID:       "tr-xyz",
			SuggestedAction: "仅核查并清理残留目录",
		},
	})

	view := &workspaceView{workspace: ws, update: func(fn func()) { fn() }}
	ws.mu.Lock()
	remotes[0].pane.transferProgress = st
	ws.mu.Unlock()
	tester := ui.NewTester(func(c *ui.Context) {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		view.viewPaneTransfer(c, remotes[0].pane)
	}, 640, 420)
	tester.Frame()
	for _, want := range []string{
		"源端 SHA-256: 11111111",
		"目标 SHA-256: 22222222",
		"失败原因: verify_failed（端点: target）",
		"核查建议: 请核对远端文件后重试",
		"权限: 读取本地源文件 | 远端父目录可写",
		"残留路径: /srv/.wt-zmodem-xyz（请求 tr-xyz）",
	} {
		if !tester.HasText(want) {
			t.Fatalf("GUI 终态缺少 %q；实际文本: %v", want, tester.Texts())
		}
	}
}

func TestRemotePublishRejectsSameInodeSameLengthInPlaceOverwrite(t *testing.T) {
	ws, remotes := makeAttachedRemoteWorkspace(t, 1)
	_ = ws
	tmpDir := t.TempDir()
	src := filepath.Join(tmpDir, "src.bin")
	orig := []byte("REMOTE_ORIG_1234")
	if err := os.WriteFile(src, orig, 0600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(tmpDir, "dst.bin")
	if err := os.WriteFile(dst, []byte("existing-keep"), 0600); err != nil {
		t.Fatal(err)
	}

	resv, err := remotes[0].sh.ReserveTransfer("req-inplace", true)
	if err != nil {
		t.Fatal(err)
	}
	defer resv.Release(true)

	coord := zmodem.Coordinator{
		Hooks: zmodem.TransferHooks{
			BeforeRemotePublish: func(tempFile, targetPath string) error {
				// 校验通过后、远端原子发布前，同 inode 同长度原位覆写临时文件。
				f, err := os.OpenFile(tempFile, os.O_WRONLY, 0)
				if err != nil {
					return err
				}
				_, wErr := f.WriteAt([]byte("REMOTE_EVIL_1234"), 0)
				_ = f.Close()
				return wErr
			},
		},
	}
	res := coord.Upload(context.Background(), control.TransferRequest{
		Direction:  control.TransferUpload,
		SessionID:  remotes[0].pane.id,
		LocalPath:  src,
		RemotePath: dst,
		Overwrite:  true,
	}, &shellRemoteAdapter{sessionID: remotes[0].pane.id, res: resv}, nil)
	if res.Success || res.PublishStatus != control.PublishNotPublished {
		t.Fatalf("远端同 inode 同长度原位篡改后必须拒绝发布: %+v", res)
	}
	gotDst, _ := os.ReadFile(dst)
	if string(gotDst) != "existing-keep" {
		t.Fatalf("远端原目标文件被覆盖: %q", gotDst)
	}
}
