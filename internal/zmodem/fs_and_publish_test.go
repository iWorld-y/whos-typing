package zmodem

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

func TestLocalPreflightStabilityVerifyPublishAndCleanup(t *testing.T) {
	dir := t.TempDir()

	t.Run("source validation and stability", func(t *testing.T) {
		if _, err := PreflightLocalSource(dir); err == nil {
			t.Fatal("应拒绝目录作为源文件")
		}
		realFile := filepath.Join(dir, "-weird 'space' 中文.txt")
		if err := os.WriteFile(realFile, []byte("initial-body"), 0600); err != nil {
			t.Fatal(err)
		}
		linkFile := filepath.Join(dir, "link.txt")
		if err := os.Symlink(realFile, linkFile); err != nil {
			t.Fatal(err)
		}
		if _, err := PreflightLocalSource(linkFile); err == nil || !strings.Contains(err.Error(), "符号链接") {
			t.Fatalf("应拒绝符号链接作为源文件: %v", err)
		}

		snap, err := PreflightLocalSource(realFile)
		if err != nil {
			t.Fatalf("普通特殊文件名预检失败: %v", err)
		}
		if snap.Size != 12 || len(snap.SHA256) != 64 {
			t.Fatalf("快照异常: %+v", snap)
		}
		if err := os.WriteFile(realFile, []byte("mutated-body"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := RecheckLocalSource(snap); err == nil || !strings.Contains(err.Error(), "变化") {
			t.Fatalf("源文件变化时应拒绝: %v", err)
		}

		emptyFile := filepath.Join(dir, "empty.bin")
		if err := os.WriteFile(emptyFile, nil, 0600); err != nil {
			t.Fatal(err)
		}
		emptySnap, err := PreflightLocalSource(emptyFile)
		if err != nil || emptySnap.Size != 0 || emptySnap.SHA256 != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
			t.Fatalf("空文件预检失败: %+v err=%v", emptySnap, err)
		}
	})

	t.Run("target preflight and 0700 tempdir", func(t *testing.T) {
		existing := filepath.Join(dir, "exists.bin")
		if err := os.WriteFile(existing, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := PreflightLocalTarget(existing, false, ToolInfo{}); err == nil {
			t.Fatal("未允许覆盖时应拒绝已存在目标")
		}
		linkDst := filepath.Join(dir, "dst-link.bin")
		if err := os.Symlink(existing, linkDst); err != nil {
			t.Fatal(err)
		}
		if _, err := PreflightLocalTarget(linkDst, true, ToolInfo{}); err == nil {
			t.Fatal("即使允许覆盖也应拒绝目标位置符号链接")
		}
		roDir := filepath.Join(dir, "readonly")
		if err := os.Mkdir(roDir, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0700) })
		if _, err := PreflightLocalTarget(filepath.Join(roDir, "f.bin"), false, ToolInfo{}); err == nil {
			t.Fatal("不可写父目录应预检失败")
		}

		prep, err := PreflightLocalTarget(filepath.Join(dir, "new.bin"), false, ToolInfo{})
		if err != nil {
			t.Fatalf("合法目标预检失败: %v", err)
		}
		info, err := os.Lstat(prep.TempDir)
		if err != nil || info.Mode().Perm() != 0700 || prep.TempDirIno == 0 {
			t.Fatalf("临时目录权限或 inode 异常: info=%+v prep=%+v err=%v", info, prep, err)
		}
		cl := CleanupLocalTemp("req-1", prep, nil, "")
		if cl.Status != control.CleanupCleaned {
			t.Fatalf("空临时目录清理失败: %+v", cl)
		}
	})

	t.Run("verify concurrent create atomic overwrite and safe cleanup", func(t *testing.T) {
		workDir := filepath.Join(dir, "publish-test")
		if err := os.Mkdir(workDir, 0700); err != nil {
			t.Fatal(err)
		}
		unrelated := filepath.Join(workDir, ".wt-zmodem-unrelated")
		if err := os.Mkdir(unrelated, 0700); err != nil {
			t.Fatal(err)
		}
		unrelatedFile := filepath.Join(unrelated, "keep.txt")
		if err := os.WriteFile(unrelatedFile, []byte("other-request"), 0600); err != nil {
			t.Fatal(err)
		}

		src := filepath.Join(workDir, "src.bin")
		srcData := []byte("payload-v2-bytes")
		if err := os.WriteFile(src, srcData, 0600); err != nil {
			t.Fatal(err)
		}
		srcSnap, err := PreflightLocalSource(src)
		if err != nil {
			t.Fatal(err)
		}

		dst := filepath.Join(workDir, "target.bin")
		prep1, err := PreflightLocalTarget(dst, false, ToolInfo{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prep1.TempDir, "src.bin"), []byte("corrupted-bytes!"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyLocalTempFile(prep1, "src.bin", srcSnap.Size, srcSnap.SHA256); err == nil {
			t.Fatal("SHA-256 不符时校验必须失败")
		}
		cl1 := CleanupLocalTemp("req-bad", prep1, nil, "src.bin")
		if cl1.Status != control.CleanupCleaned {
			t.Fatalf("校验失败后定向清理失败: %+v", cl1)
		}

		prep2, err := PreflightLocalTarget(dst, false, ToolInfo{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prep2.TempDir, "src.bin"), srcData, 0600); err != nil {
			t.Fatal(err)
		}
		snap2, err := VerifyLocalTempFile(prep2, "src.bin", srcSnap.Size, srcSnap.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("concurrent-winner"), 0600); err != nil {
			t.Fatal(err)
		}
		pubStatus, pubErr := PublishLocalAtomic(prep2, snap2, dst, false)
		if pubErr == nil || pubStatus != control.PublishNotPublished {
			t.Fatalf("并发创建时默认模式应拒绝发布: status=%s err=%v", pubStatus, pubErr)
		}
		gotDst, _ := os.ReadFile(dst)
		if string(gotDst) != "concurrent-winner" {
			t.Fatalf("并发创建的目标文件被篡改: %q", gotDst)
		}
		if cl2 := CleanupLocalTemp("req-2", prep2, &snap2, "src.bin"); cl2.Status != control.CleanupCleaned {
			t.Fatalf("清理失败: %+v", cl2)
		}

		prep3, err := PreflightLocalTarget(dst, true, ToolInfo{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prep3.TempDir, "src.bin"), srcData, 0600); err != nil {
			t.Fatal(err)
		}
		snap3, err := VerifyLocalTempFile(prep3, "src.bin", srcSnap.Size, srcSnap.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		pubStatus, pubErr = PublishLocalAtomic(prep3, snap3, dst, true)
		if pubErr != nil || pubStatus != control.PublishPublished {
			t.Fatalf("显式原子替换失败: status=%s err=%v", pubStatus, pubErr)
		}
		gotDst, _ = os.ReadFile(dst)
		if !bytes.Equal(gotDst, srcData) {
			t.Fatalf("原子替换后内容不符: %q", gotDst)
		}
		if cl3 := CleanupLocalTemp("req-3", prep3, &snap3, "src.bin"); cl3.Status != control.CleanupCleaned {
			t.Fatalf("覆盖后清理临时目录失败: %+v", cl3)
		}

		// 确认无关临时目录保持完整。
		gotUnrelated, err := os.ReadFile(unrelatedFile)
		if err != nil || string(gotUnrelated) != "other-request" {
			t.Fatalf("无关请求的临时文件被破坏: %q err=%v", gotUnrelated, err)
		}
	})

	// 复核临时目录被移走并替换为另一目录或符号链接、以及已校验文件被同名替换时，绝不发布也不误删！
	t.Run("swapped temp dir symlink and swapped verified file rejected and preserved", func(t *testing.T) {
		workDir := filepath.Join(dir, "swap-test")
		if err := os.Mkdir(workDir, 0700); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(workDir, "final.bin")
		srcData := []byte("verified-content")
		src := filepath.Join(workDir, "s.bin")
		if err := os.WriteFile(src, srcData, 0600); err != nil {
			t.Fatal(err)
		}
		srcSnap, err := PreflightLocalSource(src)
		if err != nil {
			t.Fatal(err)
		}

		// A. 校验通过后，原临时文件被同名新文件替换 -> PublishLocalAtomic 必须拒绝，CleanupLocalTemp 保留新文件。
		prepA, err := PreflightLocalTarget(dst, false, ToolInfo{})
		if err != nil {
			t.Fatal(err)
		}
		origTmp := filepath.Join(prepA.TempDir, "s.bin")
		if err := os.WriteFile(origTmp, srcData, 0600); err != nil {
			t.Fatal(err)
		}
		snapA, err := VerifyLocalTempFile(prepA, "s.bin", srcSnap.Size, srcSnap.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(origTmp)
		if err := os.WriteFile(origTmp, []byte("evil-replacement"), 0600); err != nil {
			t.Fatal(err)
		}
		pubStatus, pubErr := PublishLocalAtomic(prepA, snapA, dst, false)
		if pubErr == nil || pubStatus != control.PublishNotPublished {
			t.Fatalf("已校验文件被同名替换后必须拒绝发布: status=%s err=%v", pubStatus, pubErr)
		}
		clA := CleanupLocalTemp("req-swap-file", prepA, &snapA, "s.bin")
		if clA.Status != control.CleanupFailed {
			t.Fatalf("文件身份不符时应报清理失败并保留: %+v", clA)
		}
		if got, _ := os.ReadFile(origTmp); string(got) != "evil-replacement" {
			t.Fatalf("身份不符的新文件不应被误删: %q", got)
		}
		_ = os.RemoveAll(prepA.TempDir)

		// B. 原临时目录被移走，并以另一个含同名文件的目录替换 -> CleanupLocalTemp 绝不能删替换目录里的同名文件！
		prepB, err := PreflightLocalTarget(dst, false, ToolInfo{})
		if err != nil {
			t.Fatal(err)
		}
		movedAway := filepath.Join(workDir, "moved-away")
		if err := os.Rename(prepB.TempDir, movedAway); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(prepB.TempDir, 0700); err != nil {
			t.Fatal(err)
		}
		precious := filepath.Join(prepB.TempDir, "s.bin")
		if err := os.WriteFile(precious, []byte("do-not-delete-me"), 0600); err != nil {
			t.Fatal(err)
		}
		clB := CleanupLocalTemp("req-swap-dir", prepB, nil, "s.bin")
		if clB.Status != control.CleanupFailed {
			t.Fatalf("目录被替换后应拒绝清理: %+v", clB)
		}
		if got, err := os.ReadFile(precious); err != nil || string(got) != "do-not-delete-me" {
			t.Fatalf("替换目录中的同名文件被误删或篡改: got=%q err=%v", got, err)
		}
		_ = os.RemoveAll(prepB.TempDir)
		_ = os.RemoveAll(movedAway)

		// C. 原临时目录被替换为符号链接 -> 校验、发布和清理都必须拒绝且保留链接目标。
		prepC, err := PreflightLocalTarget(dst, false, ToolInfo{})
		if err != nil {
			t.Fatal(err)
		}
		victimDir := filepath.Join(workDir, "victim-dir")
		if err := os.Mkdir(victimDir, 0700); err != nil {
			t.Fatal(err)
		}
		victimFile := filepath.Join(victimDir, "s.bin")
		if err := os.WriteFile(victimFile, []byte("victim-intact"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(prepC.TempDir)
		if err := os.Symlink(victimDir, prepC.TempDir); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyLocalTempFile(prepC, "s.bin", srcSnap.Size, srcSnap.SHA256); err == nil {
			t.Fatal("临时目录被替换为符号链接时校验必须拒绝")
		}
		clC := CleanupLocalTemp("req-swap-link", prepC, nil, "s.bin")
		if clC.Status != control.CleanupFailed {
			t.Fatalf("临时目录被替换为符号链接时清理必须拒绝: %+v", clC)
		}
		if got, err := os.ReadFile(victimFile); err != nil || string(got) != "victim-intact" {
			t.Fatalf("符号链接指向目录中的文件不应被触碰: got=%q err=%v", got, err)
		}
	})
}

type stubRemoteSession struct {
	id         string
	boundErr   error
	takenOver  bool
	ready      bool
	runHandler func(ctx context.Context, cmd string) ([]byte, int, bool, error)
}

func (s *stubRemoteSession) SessionID() string { return s.id }
func (s *stubRemoteSession) InitialIdentity() hostidentity.Identity {
	return hostidentity.Unknown("remote_attach")
}
func (s *stubRemoteSession) VerifyIdentity(context.Context, string, bool) (hostidentity.Identity, error) {
	return hostidentity.Observe("remote_attach", "host-a", "10.0.0.1", "user", "/tmp"), nil
}
func (s *stubRemoteSession) CheckBound() error         { return s.boundErr }
func (s *stubRemoteSession) TakenOver() bool           { return s.takenOver }
func (s *stubRemoteSession) IsRemoteReady() bool       { return s.ready }
func (s *stubRemoteSession) MarkRemoteNotReady()       { s.ready = false }
func (s *stubRemoteSession) CancelCh() <-chan struct{} { return make(chan struct{}) }
func (s *stubRemoteSession) RunRemoteCommand(ctx context.Context, cmd string, _ bool) ([]byte, int, bool, error) {
	return s.runHandler(ctx, cmd)
}
func (s *stubRemoteSession) StartDemux(string, uint8) (DemuxReader, error) {
	return nil, errors.New("not implemented")
}
func (s *stubRemoteSession) StopDemux()                                  {}
func (s *stubRemoteSession) WriteTransfer(context.Context, []byte) error { return nil }
func (s *stubRemoteSession) WriteTransferCancel(context.Context) error   { return nil }

func TestRemotePublishReceiptDistinguishesUnsubmittedVsUnknownAndCleanup(t *testing.T) {
	prep := RemoteTargetPrep{TempDir: "/srv/.wt-zmodem-1234", TempDirDev: 1, TempDirIno: 2, PublishPrim: "python3"}
	verified := FileSnapshot{Path: "/srv/.wt-zmodem-1234/a", Dev: 1, Ino: 3, Size: 5}

	// 1. 发布命令尚未发送（sent=false）即失败 -> PublishNotPublished。
	sessNotSent := &stubRemoteSession{
		id:    "session_01",
		ready: true,
		runHandler: func(ctx context.Context, cmd string) ([]byte, int, bool, error) {
			return nil, 1, false, errors.New("排队前已取消")
		},
	}
	status, err := RemoteAtomicPublish(context.Background(), sessNotSent, prep, verified, "/srv/a", false, "nonce-unsent")
	if err == nil || status != control.PublishNotPublished {
		t.Fatalf("未发送发布命令时必须报 PublishNotPublished: status=%s err=%v", status, err)
	}

	// 2. 发布命令已发送（sent=true）但丢失回执 -> PublishUnknown。
	sessSent := &stubRemoteSession{
		id:    "session_01",
		ready: true,
		runHandler: func(ctx context.Context, cmd string) ([]byte, int, bool, error) {
			return nil, 1, true, errors.New("连接已断开")
		},
	}
	status, err = RemoteAtomicPublish(context.Background(), sessSent, prep, verified, "/srv/a", false, "nonce-lost")
	if err == nil || status != control.PublishUnknown {
		t.Fatalf("发布回执丢失必须报告 PublishUnknown: status=%s err=%v", status, err)
	}

	// 3. 人工接管时清理不发送命令并明确报告残留路径与请求 ID。
	sessSent.takenOver = true
	cl := RemoteCleanupTemp(context.Background(), sessSent, "req-clean-1", prep, &verified, "a", "TAG")
	if cl.Status != control.CleanupFailed || cl.TempPath != prep.TempDir || cl.RequestID != "req-clean-1" {
		t.Fatalf("人工接管时清理报告异常: %+v", cl)
	}
}

func TestPublishLocalAtomicRejectsSameInodeSameLengthInPlaceOverwrite(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	orig := []byte("AAAAAAAA12345678")
	if err := os.WriteFile(src, orig, 0600); err != nil {
		t.Fatal(err)
	}
	srcSnap, err := PreflightLocalSource(src)
	if err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "target.bin")
	if err := os.WriteFile(dst, []byte("keep-original"), 0600); err != nil {
		t.Fatal(err)
	}
	prep, err := PreflightLocalTarget(dst, true, ToolInfo{})
	if err != nil {
		t.Fatal(err)
	}
	tmpFile := filepath.Join(prep.TempDir, "src.bin")
	if err := os.WriteFile(tmpFile, orig, 0600); err != nil {
		t.Fatal(err)
	}
	verified, err := VerifyLocalTempFile(prep, "src.bin", srcSnap.Size, srcSnap.SHA256)
	if err != nil {
		t.Fatal(err)
	}

	// 同 inode 同长度原位覆写（不删不建，dev/ino/size 全不变，只有内容变化）。
	f, err := os.OpenFile(tmpFile, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("BBBBBBBB12345678"), 0); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	status, pubErr := PublishLocalAtomic(prep, verified, dst, true)
	if pubErr == nil || status != control.PublishNotPublished {
		t.Fatalf("同 inode 同长度原位篡改后必须拒绝发布: status=%s err=%v", status, pubErr)
	}
	gotDst, _ := os.ReadFile(dst)
	if string(gotDst) != "keep-original" {
		t.Fatalf("原目标文件不应被覆盖: %q", gotDst)
	}
	_ = os.RemoveAll(prep.TempDir)
}

func TestFindLocalToolRejectsRelativeWorldWritableAndNonRegular(t *testing.T) {
	origDirs := trustedToolDirs
	trustedToolDirs = nil
	t.Cleanup(func() { trustedToolDirs = origDirs })

	dir := t.TempDir()

	// 1. 相对路径（包括 .）必须被忽略。
	relDir := filepath.Join(dir, "rel")
	if err := os.Mkdir(relDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relDir, "sz"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(relDir)
	t.Setenv("PATH", ".:./")
	if got, err := FindLocalTool("sz"); err == nil {
		t.Fatalf("应拒绝相对 PATH 中的工具: %s", got)
	}

	// 2. 全局可写目录中的工具必须被拒绝。
	wwDir := filepath.Join(dir, "ww")
	if err := os.Mkdir(wwDir, 0777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(wwDir, 0777)
	if err := os.WriteFile(filepath.Join(wwDir, "sz"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wwDir)
	if got, err := FindLocalTool("sz"); err == nil {
		t.Fatalf("应拒绝全局可写目录中的工具: %s", got)
	}

	// 3. 受信任目录中若存在非普通文件（例如命名管道 FIFO）或全局可写可执行文件，必须拒绝。
	safeDir := filepath.Join(dir, "safe")
	if err := os.Mkdir(safeDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(safeDir, "sz"), 0755); err != nil {
		t.Fatal(err)
	}
	wwBin := filepath.Join(safeDir, "lsz")
	if err := os.WriteFile(wwBin, []byte("#!/bin/sh\n"), 0777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(wwBin, 0777)
	t.Setenv("PATH", safeDir)
	if got, err := FindLocalTool("sz"); err == nil {
		t.Fatalf("应拒绝目录和全局可写工具: %s", got)
	}
}

func TestRemotePreflightTargetReceiptLostReportsCleanupUnknown(t *testing.T) {
	if _, err := FindLocalTool("sz"); err != nil {
		t.Skipf("本机缺少 sz，跳过 Upload 预检模拟: %v", err)
	}
	dir := t.TempDir()
	localSrc := filepath.Join(dir, "src.bin")
	if err := os.WriteFile(localSrc, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Upload：预检命令已发出（sent=true）但回执丢失 -> 必须报告 cleanup=unknown、含请求 ID 的定位模式，且绝不额外补发清理/扫描命令。
	t.Run("upload sent receipt lost reports cleanup unknown without extra commands", func(t *testing.T) {
		calls := 0
		target := &stubRemoteSession{
			id:    "session_dst",
			ready: true,
			runHandler: func(ctx context.Context, cmd string) ([]byte, int, bool, error) {
				calls++
				return nil, 1, true, errors.New("远端连接超时，回执丢失")
			},
		}
		res := (Coordinator{}).Upload(context.Background(), control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  "session_dst",
			LocalPath:  localSrc,
			RemotePath: "/srv/data/out.bin",
		}, target, nil)
		if res.Success || res.PublishStatus != control.PublishNotPublished {
			t.Fatalf("预检失败结果异常: %+v", res)
		}
		if res.CleanupStatus != control.CleanupUnknown || res.Cleanup == nil {
			t.Fatalf("预检发出后回执丢失必须报告 cleanup=unknown: %+v", res)
		}
		if res.Cleanup.Endpoint != "session_dst" || res.Cleanup.RequestID != res.RequestID || !strings.Contains(res.Cleanup.TempPath, res.RequestID) {
			t.Fatalf("清理未知详情必须包含端点、请求 ID 和可定位前缀: %+v", res.Cleanup)
		}
		if calls != 1 {
			t.Fatalf("预检丢回执后绝不能扫描目录、补发或尝试删除，实际命令数=%d", calls)
		}
	})

	// 2. Upload：预检命令确定未发出（sent=false）-> 报告 cleanup=not_needed。
	t.Run("upload unsent reports cleanup not_needed", func(t *testing.T) {
		target := &stubRemoteSession{
			id:    "session_dst",
			ready: true,
			runHandler: func(ctx context.Context, cmd string) ([]byte, int, bool, error) {
				return nil, 1, false, errors.New("排队期间已取消")
			},
		}
		res := (Coordinator{}).Upload(context.Background(), control.TransferRequest{
			Direction:  control.TransferUpload,
			SessionID:  "session_dst",
			LocalPath:  localSrc,
			RemotePath: "/srv/data/out.bin",
		}, target, nil)
		if res.CleanupStatus != control.CleanupNotNeeded || res.Cleanup != nil {
			t.Fatalf("确定未发出预检命令时应报 cleanup=not_needed: %+v", res)
		}
	})

	// 3. Copy：源端预检成功，目标端预检发出后回执丢失 -> 报告 cleanup=unknown 且含请求 ID 与目标端点，不补发清理命令。
	t.Run("copy target preflight sent receipt lost reports cleanup unknown", func(t *testing.T) {
		source := &stubRemoteSession{
			id:    "session_src",
			ready: true,
			runHandler: func(ctx context.Context, cmd string) ([]byte, int, bool, error) {
				// 从命令中提取 TAG（第一个 b64 参数）。
				tag := extractFirstTagArg(t, cmd)
				out := strings.Join([]string{
					tag + ":TOOL=/usr/bin/sz",
					tag + ":VER=sz (lrzsz) 0.13.1",
					tag + ":HASH_TOOL=sha256sum",
					tag + ":DEV=1",
					tag + ":INO=100",
					tag + ":SIZE=5",
					tag + ":MTIME=1700000000",
					tag + ":SHA=2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
					tag + ":MID=host-src",
					tag + ":OK=1",
				}, "\n") + "\n"
				return []byte(out), 0, true, nil
			},
		}
		dstCalls := 0
		target := &stubRemoteSession{
			id:    "session_dst",
			ready: true,
			runHandler: func(ctx context.Context, cmd string) ([]byte, int, bool, error) {
				dstCalls++
				return nil, 1, true, errors.New("目标端断开，预检回执丢失")
			},
		}
		res := (Coordinator{}).Copy(context.Background(), control.TransferRequest{
			Direction:     control.TransferCopy,
			FromSessionID: "session_src",
			SourcePath:    "/srv/src/a.bin",
			ToSessionID:   "session_dst",
			DestPath:      "/srv/dst/b.bin",
		}, source, target, nil)
		if res.Success || res.CleanupStatus != control.CleanupUnknown || res.Cleanup == nil {
			t.Fatalf("Copy 目标预检丢回执必须报 cleanup=unknown: %+v", res)
		}
		if res.Cleanup.Endpoint != "session_dst" || !strings.Contains(res.Cleanup.TempPath, res.RequestID) || !strings.HasPrefix(res.Cleanup.TempPath, "/srv/dst/.wt-zmodem-") {
			t.Fatalf("Copy 清理未知路径应指向目标父目录下含请求 ID 的前缀: %+v", res.Cleanup)
		}
		if dstCalls != 1 {
			t.Fatalf("Copy 目标预检丢回执后绝不能补发清理命令，实际调用=%d", dstCalls)
		}
	})
}

func extractFirstTagArg(t *testing.T, cmd string) string {
	t.Helper()
	// b64Cmd 结尾形式为: __wt_zm_run '<script_b64>' '<tag_b64>' ...
	idx := strings.LastIndex(cmd, "__wt_zm_run '")
	if idx < 0 {
		t.Fatalf("无法解析 b64Cmd 中的 __wt_zm_run: %q", cmd)
	}
	parts := strings.Split(cmd[idx:], "'")
	if len(parts) < 4 {
		t.Fatalf("无法提取 b64Cmd 中的 TAG 参数: %q", cmd[idx:])
	}
	raw, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		t.Fatalf("解码 TAG 失败: %v", err)
	}
	return string(raw)
}

func TestPublishLocalAtomicWithCheckOrdersFullRecheckBeforeFinalGate(t *testing.T) {
	dir := t.TempDir()
	orig := []byte("verified-download-payload")
	src := filepath.Join(dir, "src.bin")
	if err := os.WriteFile(src, orig, 0600); err != nil {
		t.Fatal(err)
	}
	srcSnap, err := PreflightLocalSource(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "target.bin")
	if err := os.WriteFile(dst, []byte("original-target"), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. 全文件复核完成后若最终绑定/接管门禁失败，绝不能覆盖目标文件。
	prep, err := PreflightLocalTarget(dst, true, ToolInfo{})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(prep.TempDir)
	tmpFile := filepath.Join(prep.TempDir, "src.bin")
	if err := os.WriteFile(tmpFile, orig, 0600); err != nil {
		t.Fatal(err)
	}
	verified, err := VerifyLocalTempFile(prep, "src.bin", srcSnap.Size, srcSnap.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	status, pubErr := PublishLocalAtomicWithCheck(context.Background(), prep, verified, dst, true, true, func() error {
		return errors.New("用户已接管源会话")
	})
	if pubErr == nil || status != control.PublishNotPublished {
		t.Fatalf("全文件复核后最终绑定检查失败必须拒绝发布: status=%s err=%v", status, pubErr)
	}
	if got, _ := os.ReadFile(dst); string(got) != "original-target" {
		t.Fatalf("原目标文件不应被覆盖: %q", got)
	}

	// 2. 已取消的 ctx 必须在全文件复核阶段或最终落盘前阻止发布。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	status, pubErr = PublishLocalAtomicWithCheck(canceledCtx, prep, verified, dst, true, false, nil)
	if pubErr == nil || status != control.PublishNotPublished {
		t.Fatalf("已取消 ctx 必须拒绝发布: status=%s err=%v", status, pubErr)
	}
	if got, _ := os.ReadFile(dst); string(got) != "original-target" {
		t.Fatalf("已取消 ctx 后原目标文件不应被覆盖: %q", got)
	}

	// 3. 在 verifyFullHash=false（正常下载不重复算第二遍摘要）路径下，若落盘前文件被同名替换（dev/ino 变化），仍须拒绝发布。
	_ = os.Remove(tmpFile)
	if err := os.WriteFile(tmpFile, orig, 0600); err != nil {
		t.Fatal(err)
	}
	status, pubErr = PublishLocalAtomicWithCheck(context.Background(), prep, verified, dst, true, false, nil)
	if pubErr == nil || status != control.PublishNotPublished {
		t.Fatalf("最终落盘前 dev/ino 复核应拒绝同名替换文件: status=%s err=%v", status, pubErr)
	}
	if got, _ := os.ReadFile(dst); string(got) != "original-target" {
		t.Fatalf("同名替换后原目标文件不应被覆盖: %q", got)
	}
}
