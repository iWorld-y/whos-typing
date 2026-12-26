package zmodem

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"whos-typing/internal/control"
)

type ptyDirectPeer struct {
	file       *os.File
	initial    []byte
	mu         sync.Mutex
	closed     bool
	cancelOnce sync.Once
	trailing   []byte
}

func (p *ptyDirectPeer) Read(b []byte) (int, error) {
	p.mu.Lock()
	if len(p.initial) > 0 {
		n := copy(b, p.initial)
		p.initial = p.initial[n:]
		p.mu.Unlock()
		return n, nil
	}
	p.mu.Unlock()
	return p.file.Read(b)
}

func (p *ptyDirectPeer) WriteTransfer(ctx context.Context, data []byte) error {
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := p.file.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *ptyDirectPeer) WriteTransferCancel(ctx context.Context) error {
	var err error
	p.cancelOnce.Do(func() {
		_, err = p.file.Write([]byte{0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08})
	})
	return err
}

func (p *ptyDirectPeer) CloseRead() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	_ = p.file.SetReadDeadline(time.Now())
}

func (p *ptyDirectPeer) Finish(completed bool, trailing []byte) {
	p.mu.Lock()
	p.trailing = append([]byte(nil), trailing...)
	p.mu.Unlock()
}

func TestDirectUploadAndDownloadRealToolsAndEdgeCases(t *testing.T) {
	szPath, err := FindLocalTool("sz")
	if err != nil {
		t.Skipf("本机缺少 sz: %v", err)
	}
	rzPath, err := FindLocalTool("rz")
	if err != nil {
		t.Skipf("本机缺少 rz: %v", err)
	}

	allBytes := make([]byte, 4096)
	for i := range allBytes {
		allBytes[i] = byte(i % 256)
	}

	// 1. 免接入真实上传（空文件 + 全字节值样本）：对接已在 PTY 上等待的真实 rz，不伪造远端发布或远端 SHA-256。
	for _, tc := range []struct {
		name string
		file string
		data []byte
	}{
		{"empty_file", "empty.bin", nil},
		{"all_256_bytes_with_space", "中文 sample .bin ", allBytes},
	} {
		t.Run("direct_upload_"+tc.name, func(t *testing.T) {
			srcDir := t.TempDir()
			dstDir := t.TempDir()
			srcPath := filepath.Join(srcDir, tc.file)
			if err := os.WriteFile(srcPath, tc.data, 0600); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(rzPath)
			cmd.Dir = dstDir
			master, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = master.Close()
				if cmd.Process != nil {
					_ = cmd.Process.Signal(syscall.SIGTERM)
					done := make(chan error, 1)
					go func() { done <- cmd.Wait() }()
					select {
					case <-done:
					case <-time.After(300 * time.Millisecond):
						_ = cmd.Process.Kill()
						<-done
					}
				}
			})

			peer := &ptyDirectPeer{file: master}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			res := (Coordinator{HandshakeWait: 5 * time.Second}).UploadDirect(ctx, "session_01", srcPath, peer, nil)
			if !res.Success || res.Channel != "zmodem_direct" || res.PublishStatus != control.PublishSent || res.TargetSHA256 != "" || !res.AutoDismissEligible() {
				t.Fatalf("免接入上传终态应诚实报告协议发送完成且不含伪造远端摘要: %+v", res)
			}

			// 独立验证远端目录实际落盘字节一致。
			gotPath := filepath.Join(dstDir, tc.file)
			gotBytes, err := os.ReadFile(gotPath)
			if err != nil {
				t.Fatalf("读取远端落盘文件失败: %v", err)
			}
			if !bytes.Equal(gotBytes, tc.data) {
				t.Fatalf("远端落盘内容与源不一致: got=%d want=%d", len(gotBytes), len(tc.data))
			}
		})
	}

	// 2. 免接入真实下载（空文件 + 全字节值含中文和尾空格文件名 + 同名拒绝/确认覆盖 + 并发创建拦截）。
	for _, tc := range []struct {
		name string
		file string
		data []byte
	}{
		{"empty_file", "empty_dl.bin", nil},
		{"all_256_bytes_trailing_space", "下载 a b.bin ", allBytes},
	} {
		t.Run("direct_download_"+tc.name, func(t *testing.T) {
			srcDir := t.TempDir()
			destDir := t.TempDir()
			srcPath := filepath.Join(srcDir, tc.file)
			if err := os.WriteFile(srcPath, tc.data, 0600); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(szPath, srcPath)
			cmd.Dir = srcDir
			master, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = master.Close()
				if cmd.Process != nil {
					_ = cmd.Process.Signal(syscall.SIGTERM)
					done := make(chan error, 1)
					go func() { done <- cmd.Wait() }()
					select {
					case <-done:
					case <-time.After(300 * time.Millisecond):
						_ = cmd.Process.Kill()
						<-done
					}
				}
			})

			peer := &ptyDirectPeer{file: master}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			res := (Coordinator{HandshakeWait: 5 * time.Second}).DownloadDirect(ctx, "session_01", destDir, peer, nil, nil)
			if !res.Success || res.Channel != "zmodem_direct" || res.PublishStatus != control.PublishPublished || res.SourceSHA256 != "" || !res.AutoDismissEligible() {
				t.Fatalf("免接入下载终态异常: %+v", res)
			}
			wantPath := filepath.Join(destDir, tc.file)
			if res.Target.Path != wantPath {
				t.Fatalf("保存路径未保留原文件名与尾空格: got=%q want=%q", res.Target.Path, wantPath)
			}
			gotBytes, err := os.ReadFile(wantPath)
			if err != nil || !bytes.Equal(gotBytes, tc.data) {
				t.Fatalf("本地保存内容校验失败: err=%v len=%d", err, len(gotBytes))
			}
			sum := sha256.Sum256(tc.data)
			if res.TargetSHA256 != hex.EncodeToString(sum[:]) {
				t.Fatalf("本地 SHA-256 不匹配: got=%s want=%x", res.TargetSHA256, sum)
			}
		})
	}

	// 3. 免接入下载遇同名文件：拒绝覆盖则保留原文件并清理临时目录；确认覆盖则原子替换。
	t.Run("direct_download_collision_decline_and_confirm", func(t *testing.T) {
		srcDir := t.TempDir()
		destDir := t.TempDir()
		srcPath := filepath.Join(srcDir, "dup.bin")
		if err := os.WriteFile(srcPath, []byte("NEW_PAYLOAD"), 0600); err != nil {
			t.Fatal(err)
		}
		existingPath := filepath.Join(destDir, "dup.bin")
		if err := os.WriteFile(existingPath, []byte("KEEP_OLD"), 0600); err != nil {
			t.Fatal(err)
		}

		runOnce := func(confirm bool) control.TransferResult {
			cmd := exec.Command(szPath, srcPath)
			cmd.Dir = srcDir
			master, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = master.Close()
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			peer := &ptyDirectPeer{file: master}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			askedPath := ""
			res := (Coordinator{HandshakeWait: 5 * time.Second}).DownloadDirect(ctx, "session_01", destDir, peer, func(c context.Context, fullPath string) (bool, error) {
				askedPath = fullPath
				return confirm, nil
			}, nil)
			if askedPath != existingPath {
				t.Fatalf("同名确认回调未传入完整目标路径: got=%q want=%q", askedPath, existingPath)
			}
			return res
		}

		resDecline := runOnce(false)
		if resDecline.Success || resDecline.PublishStatus != control.PublishNotPublished || resDecline.CleanupStatus != control.CleanupCleaned {
			t.Fatalf("拒绝覆盖应报未发布且清理本次临时文件: %+v", resDecline)
		}
		if got, _ := os.ReadFile(existingPath); string(got) != "KEEP_OLD" {
			t.Fatalf("拒绝覆盖后原文件被篡改: %q", got)
		}

		resConfirm := runOnce(true)
		if !resConfirm.Success || resConfirm.PublishStatus != control.PublishPublished || resConfirm.CleanupStatus != control.CleanupCleaned {
			t.Fatalf("确认覆盖应原子替换并清理临时目录: %+v", resConfirm)
		}
		if got, _ := os.ReadFile(existingPath); string(got) != "NEW_PAYLOAD" {
			t.Fatalf("确认覆盖后内容不符: %q", got)
		}
	})

	// 4. 远端跳过文件 (ZSKIP) 与越界文件头均不得报告成功。
	t.Run("direct_upload_skip_fails_and_download_rejects_traversal", func(t *testing.T) {
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		srcPath := filepath.Join(srcDir, "skipme.bin")
		if err := os.WriteFile(srcPath, []byte("skip-body"), 0600); err != nil {
			t.Fatal(err)
		}
		// 预先在远端目录创建同名文件，让默认不带 -y 的远端 rz 发送 ZSKIP。
		if err := os.WriteFile(filepath.Join(dstDir, "skipme.bin"), []byte("remote-existing"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(rzPath)
		cmd.Dir = dstDir
		master, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = master.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		peer := &ptyDirectPeer{file: master}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res := (Coordinator{HandshakeWait: 5 * time.Second}).UploadDirect(ctx, "session_01", srcPath, peer, nil)
		if res.Success || res.AutoDismissEligible() {
			t.Fatalf("远端 rz 跳过文件 (ZSKIP) 绝不能报成功: %+v", res)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "skipme.bin")); string(got) != "remote-existing" {
			t.Fatalf("免接入上传绝不能强制覆盖远端已有文件: %q", got)
		}

		// 协议级 AllowProtocolFilename 仍须严格拒绝路径穿越、绝对路径和多文件 ZFILE。
		f := NewStreamFilter(DirSenderToReceiver, FilterConfig{AllowProtocolFilename: true, ExpectedSize: -1, MaxFileSize: 1024})
		badZFile := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("../escape.txt\x004 0 0\x00"), ZCRCW, true)...)
		if _, fErr := f.Feed(badZFile); fErr == nil {
			t.Fatal("AllowProtocolFilename 模式也必须拒绝路径穿越文件名")
		}
		f2 := NewStreamFilter(DirSenderToReceiver, FilterConfig{AllowProtocolFilename: true, ExpectedSize: -1, MaxFileSize: 1024})
		absZFile := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("/etc/passwd\x004 0 0\x00"), ZCRCW, true)...)
		if _, fErr := f2.Feed(absZFile); fErr == nil {
			t.Fatal("AllowProtocolFilename 模式也必须拒绝绝对路径文件名")
		}
		f3 := NewStreamFilter(DirSenderToReceiver, FilterConfig{AllowProtocolFilename: true, ExpectedSize: -1, MaxFileSize: 1024})
		firstZFile := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("one.txt\x004 0 0\x00"), ZCRCW, true)...)
		if _, fErr := f3.Feed(firstZFile); fErr != nil {
			t.Fatalf("首个合法 ZFILE 不应被拒绝: %v", fErr)
		}
		secondZFile := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("two.txt\x004 0 0\x00"), ZCRCW, true)...)
		if _, fErr := f3.Feed(secondZFile); fErr == nil {
			t.Fatal("AllowProtocolFilename 模式必须拒绝同一传输中的第二个 ZFILE（多文件）")
		}
	})

	// 4b. 本机工具缺失（临时清空 trustedToolDirs 与 PATH 并恢复）时，免接入上传下载均须干净失败且不写协议字节。
	t.Run("direct_missing_local_tool_fails", func(t *testing.T) {
		origDirs := trustedToolDirs
		t.Cleanup(func() { trustedToolDirs = origDirs })
		trustedToolDirs = nil
		t.Setenv("PATH", t.TempDir())

		srcPath := filepath.Join(t.TempDir(), "a.bin")
		if err := os.WriteFile(srcPath, []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
		dstDir := t.TempDir()
		r1, w1 := io.Pipe()
		defer r1.Close()
		defer w1.Close()
		var upWrites int
		peerUp := &mockDirectPeer{
			r: r1,
			onWrite: func(p []byte) error {
				upWrites += len(p)
				return nil
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		upRes := (Coordinator{}).UploadDirect(ctx, "session_01", srcPath, peerUp, nil)
		if upRes.Success || upRes.Reason != "tool_missing" || upWrites != 0 || upRes.AutoDismissEligible() {
			t.Fatalf("缺本机 sz 时 UploadDirect 应报 tool_missing 且零协议写入: res=%+v writes=%d", upRes, upWrites)
		}

		r2, w2 := io.Pipe()
		defer r2.Close()
		defer w2.Close()
		var dlWrites int
		peerDl := &mockDirectPeer{
			r: r2,
			onWrite: func(p []byte) error {
				dlWrites += len(p)
				return nil
			},
		}
		dlRes := (Coordinator{}).DownloadDirect(ctx, "session_01", dstDir, peerDl, nil, nil)
		if dlRes.Success || dlRes.Reason != "tool_missing" || dlWrites != 0 || dlRes.PublishStatus != control.PublishNotPublished {
			t.Fatalf("缺本机 rz 时 DownloadDirect 应报 tool_missing 且零协议写入: res=%+v writes=%d", dlRes, dlWrites)
		}
	})

	// 4c. 对端在免接入传输中直接断开（EOF）时，上传与下载均须在有界时间内失败并清理本机临时文件，不得报成功。
	t.Run("direct_peer_eof_disconnect_fails", func(t *testing.T) {
		srcPath := filepath.Join(t.TempDir(), "eof.bin")
		if err := os.WriteFile(srcPath, []byte("hello-eof"), 0600); err != nil {
			t.Fatal(err)
		}
		dstDir := t.TempDir()

		// 上传对端给出 ZRINIT 后立即 EOF。
		rUp, wUp := io.Pipe()
		go func() {
			_, _ = wUp.Write(EncodeHexHeader(ZRINIT, [4]byte{}))
			_ = wUp.Close()
		}()
		ctxUp, cancelUp := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancelUp()
		upRes := (Coordinator{HandshakeWait: 3 * time.Second}).UploadDirect(ctxUp, "session_01", srcPath, &mockDirectPeer{r: rUp}, nil)
		if upRes.Success || upRes.PublishStatus != control.PublishNotPublished || upRes.AutoDismissEligible() {
			t.Fatalf("上传对端 EOF 断开必须失败且不得报成功: %+v", upRes)
		}

		// 下载对端给出 ZRQINIT 后立即 EOF。
		rDl, wDl := io.Pipe()
		go func() {
			_, _ = wDl.Write(EncodeHexHeader(ZRQINIT, [4]byte{}))
			_ = wDl.Close()
		}()
		ctxDl, cancelDl := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancelDl()
		dlRes := (Coordinator{HandshakeWait: 3 * time.Second}).DownloadDirect(ctxDl, "session_01", dstDir, &mockDirectPeer{r: rDl}, nil, nil)
		if dlRes.Success || dlRes.PublishStatus != control.PublishNotPublished || dlRes.CleanupStatus != control.CleanupCleaned || dlRes.AutoDismissEligible() {
			t.Fatalf("下载对端 EOF 断开必须失败、未发布且清理临时目录: %+v", dlRes)
		}
		entries, _ := os.ReadDir(dstDir)
		if len(entries) != 0 {
			t.Fatalf("下载对端 EOF 失败后接收目录不应残留文件或临时目录: %v", entries)
		}
	})

	// 5. 验证 DirectSender 双方 ZFIN 后即使对端延迟/丢失 "OO"，Bridge 也只能通过 CloseRead/CloseWrite 收尾，
	// 绝不能调用 OnCancel 向已结束的远端终端写入任何 CAN (0x18) 取消字节。
	t.Run("direct_sender_post_ZFIN_never_writes_CAN_to_peer", func(t *testing.T) {
		s2rR, s2rW := io.Pipe()
		r2sR, r2sW := io.Pipe()
		defer s2rW.Close()
		defer r2sW.Close()

		gotRecvZFIN := make(chan struct{}, 1)
		gotSenderZFIN := make(chan struct{}, 1)
		zfinHdr := EncodeHexHeader(ZFIN, [4]byte{})
		var peerCancelCalls int
		var writtenToPeer bytes.Buffer
		var writeMu sync.Mutex

		receiver := PeerEndpoint{
			Name:   "local-rz-sim",
			Reader: r2sR,
			Writer: func(ctx context.Context, p []byte) error {
				if bytes.Contains(p, zfinHdr) {
					select {
					case gotSenderZFIN <- struct{}{}:
					default:
					}
				}
				return nil
			},
			CloseWrite: func() { _ = r2sW.Close() },
			OnCancel:   func() { _ = r2sR.Close() },
		}
		go func() {
			_, _ = r2sW.Write(EncodeHexHeader(ZRINIT, [4]byte{}))
			<-gotSenderZFIN
			_, _ = r2sW.Write(zfinHdr)
			// 等待 CloseWrite 触发 r2sW 关闭。
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		res, err := Bridge(ctx, receiver, BridgeOptions{
			Filter: FilterConfig{
				AllowProtocolFilename: true,
				ExpectedSize:          -1,
				MaxFileSize:           1024,
			},
			DirectSender: true,
			FinishWait:   200 * time.Millisecond,
			StartSender: func(ctx context.Context) (PeerEndpoint, error) {
				go func() {
					_, _ = s2rW.Write(EncodeBin32Header(ZFILE, [4]byte{}))
					_, _ = s2rW.Write(EncodeSubpacket([]byte("ok.bin\x000 0 0\x00"), ZCRCW, true))
					_, _ = s2rW.Write(EncodeBin32Header(ZEOF, [4]byte{}))
					_, _ = s2rW.Write(zfinHdr)
					<-gotRecvZFIN
					// 模拟对端已结束但未发 "OO"（也不关 PTY）。
				}()
				return PeerEndpoint{
					Name:   "remote-direct-sz",
					Reader: s2rR,
					Writer: func(ctx context.Context, p []byte) error {
						writeMu.Lock()
						writtenToPeer.Write(p)
						writeMu.Unlock()
						if bytes.Contains(p, zfinHdr) {
							select {
							case gotRecvZFIN <- struct{}{}:
							default:
							}
						}
						return nil
					},
					CloseRead: func() { _ = s2rR.Close() },
					OnCancel: func() {
						writeMu.Lock()
						peerCancelCalls++
						writtenToPeer.Write([]byte{0x18, 0x18, 0x18, 0x18, 0x18})
						writeMu.Unlock()
						_ = s2rR.Close()
					},
				}, nil
			},
		})
		if err != nil || !res.SenderZFIN || !res.ReceiverZFIN {
			t.Fatalf("双方 ZFIN 后无 OO 应平滑收尾: res=%+v err=%v", res, err)
		}
		writeMu.Lock()
		cancels := peerCancelCalls
		sentBytes := append([]byte(nil), writtenToPeer.Bytes()...)
		writeMu.Unlock()
		if cancels != 0 || bytes.Contains(sentBytes, []byte{0x18, 0x18, 0x18, 0x18, 0x18}) {
			t.Fatalf("双方 ZFIN 正常收尾绝不能调用 OnCancel 或向已结束远端写 CAN: cancels=%d", cancels)
		}
	})
}

type mockDirectPeer struct {
	r       io.ReadCloser
	onWrite func([]byte) error
}

func (m *mockDirectPeer) Read(p []byte) (int, error) {
	if m.r == nil {
		return 0, io.EOF
	}
	return m.r.Read(p)
}

func (m *mockDirectPeer) WriteTransfer(ctx context.Context, p []byte) error {
	if m.onWrite != nil {
		return m.onWrite(p)
	}
	return nil
}

func (m *mockDirectPeer) WriteTransferCancel(ctx context.Context) error {
	return nil
}

func (m *mockDirectPeer) CloseRead() {
	if m.r != nil {
		_ = m.r.Close()
	}
}

func (m *mockDirectPeer) Finish(completed bool, trailing []byte) {
	m.CloseRead()
}
