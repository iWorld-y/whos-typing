package zmodem

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamFilterSecurityRejectionsBeforeForwarding(t *testing.T) {
	cfg := FilterConfig{ExpectedFilename: "app.bin", ExpectedSize: 10, MaxFileSize: 1024}

	t.Run("reject ZCOMMAND before forwarding any byte", func(t *testing.T) {
		f := NewStreamFilter(DirSenderToReceiver, cfg)
		cmdFrame := EncodeHexHeader(ZCOMMAND, [4]byte{})
		out, err := f.Feed(cmdFrame)
		if err == nil || !strings.Contains(err.Error(), "ZCOMMAND") {
			t.Fatalf("应拒绝 ZCOMMAND 帧: err=%v", err)
		}
		if len(out) != 0 {
			t.Fatalf("被拒绝的 ZCOMMAND 帧不得放行任何字节: %x", out)
		}
	})

	t.Run("reject ZSTDERR ZFREECNT ZCHALLENGE and wrong direction", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			dir  StreamDirection
			typ  uint8
		}{
			{"ZSTDERR", DirSenderToReceiver, ZSTDERR},
			{"ZFREECNT", DirSenderToReceiver, ZFREECNT},
			{"ZCHALLENGE", DirReceiverToSender, ZCHALLENGE},
			{"ZRINIT from sender", DirSenderToReceiver, ZRINIT},
			{"ZFILE from receiver", DirReceiverToSender, ZFILE},
			{"ZDATA from receiver", DirReceiverToSender, ZDATA},
		} {
			f := NewStreamFilter(tc.dir, cfg)
			out, err := f.Feed(EncodeHexHeader(tc.typ, [4]byte{}))
			if err == nil || len(out) != 0 {
				t.Errorf("%s: 应拒绝且不放行字节: out=%x err=%v", tc.name, out, err)
			}
		}
	})

	t.Run("reject excessive ZPAD run without unbounded needMore", func(t *testing.T) {
		f := NewStreamFilter(DirSenderToReceiver, cfg)
		out, err := f.Feed(bytes.Repeat([]byte{ZPAD}, maxZPADRun+2))
		if err == nil || len(out) != 0 {
			t.Fatalf("过多连续 ZPAD 必须立即拒绝: out=%x err=%v", out, err)
		}
	})

	t.Run("reject ZDATA and ZEOF before verified ZFILE", func(t *testing.T) {
		f := NewStreamFilter(DirSenderToReceiver, cfg)
		if out, err := f.Feed(EncodeBin32Header(ZDATA, [4]byte{})); err == nil || len(out) != 0 {
			t.Fatalf("未核验 ZFILE 前必须拒绝 ZDATA: out=%x err=%v", out, err)
		}
		f2 := NewStreamFilter(DirSenderToReceiver, cfg)
		var pos10 [4]byte
		binary.LittleEndian.PutUint32(pos10[:], 10)
		if out, err := f2.Feed(EncodeBin32Header(ZEOF, pos10)); err == nil || len(out) != 0 {
			t.Fatalf("未核验 ZFILE 前必须拒绝 ZEOF: out=%x err=%v", out, err)
		}
	})

	t.Run("reject ZDATA ZRPOS and subpacket end exceeding ExpectedSize", func(t *testing.T) {
		f := NewStreamFilter(DirSenderToReceiver, cfg)
		zfile := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("app.bin\x0010 0 0\x00"), ZCRCW, true)...)
		if _, err := f.Feed(zfile); err != nil {
			t.Fatal(err)
		}
		// ZDATA 起始偏移超过文件长度。
		var pos11 [4]byte
		binary.LittleEndian.PutUint32(pos11[:], 11)
		if out, err := f.Feed(EncodeBin32Header(ZDATA, pos11)); err == nil || len(out) != 0 {
			t.Fatalf("越界 ZDATA 起始偏移应被拒绝: out=%x err=%v", out, err)
		}
		// 子包载荷累加超过文件长度（偏移 6 + 载荷 5 = 11 > 10）。
		f2 := NewStreamFilter(DirSenderToReceiver, cfg)
		if _, err := f2.Feed(zfile); err != nil {
			t.Fatal(err)
		}
		var pos6 [4]byte
		binary.LittleEndian.PutUint32(pos6[:], 6)
		if _, err := f2.Feed(EncodeBin32Header(ZDATA, pos6)); err != nil {
			t.Fatal(err)
		}
		if out, err := f2.Feed(EncodeSubpacket([]byte("12345"), ZCRCE, true)); err == nil || len(out) != 0 {
			t.Fatalf("越界 ZDATA 子包应被拒绝且不放行: out=%x err=%v", out, err)
		}
		// 接收端 ZRPOS 超过文件长度。
		rf := NewStreamFilter(DirReceiverToSender, cfg)
		if out, err := rf.Feed(EncodeHexHeader(ZRPOS, pos11)); err == nil || len(out) != 0 {
			t.Fatalf("越界 ZRPOS 应被拒绝: out=%x err=%v", out, err)
		}
	})

	t.Run("reject bad ZFILE filename traversal absolute unexpected and size mismatch", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
		}{
			{"parent traversal", "../evil.bin\x0010 0 0\x00"},
			{"absolute path", "/etc/passwd\x0010 0 0\x00"},
			{"subdir path", "sub/app.bin\x0010 0 0\x00"},
			{"windows sep", `sub\app.bin` + "\x0010 0 0\x00"},
			{"unexpected filename", "other.bin\x0010 0 0\x00"},
			{"declared length mismatch", "app.bin\x00999 0 0\x00"},
			{"negative length", "app.bin\x00-5 0 0\x00"},
			{"control char in name", "app\n.bin\x0010 0 0\x00"},
		}
		for _, tc := range cases {
			f := NewStreamFilter(DirSenderToReceiver, cfg)
			raw := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte(tc.payload), ZCRCW, true)...)
			out, err := f.Feed(raw)
			if err == nil || len(out) != 0 {
				t.Errorf("%s: 非法 ZFILE 应被拒绝且不放行任何字节: out=%x err=%v", tc.name, out, err)
			}
		}
	})

	t.Run("reject second ZFILE in single transfer", func(t *testing.T) {
		f := NewStreamFilter(DirSenderToReceiver, cfg)
		first := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("app.bin\x0010 0 0\x00"), ZCRCW, true)...)
		out1, err := f.Feed(first)
		if err != nil || len(out1) == 0 {
			t.Fatalf("首个合法 ZFILE 应通过: len=%d err=%v", len(out1), err)
		}
		second := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("app.bin\x0010 0 0\x00"), ZCRCW, true)...)
		out2, err := f.Feed(second)
		if err == nil || len(out2) != 0 {
			t.Fatalf("第二个 ZFILE 应被拒绝且不放行字节: len=%d err=%v", len(out2), err)
		}
	})

	t.Run("accept OO preceded by split ZHEX CRLF after both ZFIN", func(t *testing.T) {
		f := NewStreamFilter(DirSenderToReceiver, cfg)
		f.CanExpectOO = func() bool { return true }
		gotOO := false
		f.OnOO = func() { gotOO = true }
		out, err := f.Feed([]byte("\r\n\x11OO"))
		if err != nil || string(out) != "OO" || !gotOO {
			t.Fatalf("带前导 CRLF/XON 的 OO 应正确转发: out=%q gotOO=%v err=%v", out, gotOO, err)
		}
	})

	t.Run("reject corrupted header CRC and subpacket CRC", func(t *testing.T) {
		f := NewStreamFilter(DirSenderToReceiver, cfg)
		badHdr := EncodeHexHeader(ZRQINIT, [4]byte{})
		badHdr[len(badHdr)-5] ^= 0x01
		if out, err := f.Feed(badHdr); err == nil || len(out) != 0 {
			t.Fatalf("坏帧头 CRC 应拒绝: out=%x err=%v", out, err)
		}

		f2 := NewStreamFilter(DirSenderToReceiver, cfg)
		badSub := append(EncodeBin32Header(ZFILE, [4]byte{}), EncodeSubpacket([]byte("app.bin\x0010 0 0\x00"), ZCRCW, true)...)
		idx := bytes.Index(badSub, []byte("app.bin"))
		badSub[idx] = 'b'
		if out, err := f2.Feed(badSub); err == nil || len(out) != 0 {
			t.Fatalf("坏子包 CRC 应拒绝且不放行 ZFILE: out=%x err=%v", out, err)
		}
	})
}

func TestBridgeRealLocalSZAndRZFullBytesAndEmptyFile(t *testing.T) {
	szPath, err := FindLocalTool("sz")
	if err != nil {
		t.Skipf("本机缺少 sz: %v", err)
	}
	rzPath, err := FindLocalTool("rz")
	if err != nil {
		t.Skipf("本机缺少 rz: %v", err)
	}

	cases := []struct {
		name     string
		filename string
		data     []byte
	}{
		{
			name:     "all 256 byte values repeated",
			filename: "sample all bytes.bin",
			data: func() []byte {
				var b []byte
				for range 64 {
					for v := range 256 {
						b = append(b, byte(v))
					}
				}
				return b
			}(),
		},
		{
			name:     "empty zero byte file",
			filename: "empty.bin",
			data:     []byte{},
		},
		{
			name:     "special characters in filename",
			filename: "-weird 'name' 中文.dat",
			data:     []byte("hello zmodem special chars\x00\x18\x11\x13\xff\r\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcDir := t.TempDir()
			dstDir := filepath.Join(t.TempDir(), "recv")
			if err := os.Mkdir(dstDir, 0700); err != nil {
				t.Fatal(err)
			}
			srcPath := filepath.Join(srcDir, tc.filename)
			if err := os.WriteFile(srcPath, tc.data, 0600); err != nil {
				t.Fatal(err)
			}

			rzProc, err := StartLocalRZ(rzPath, dstDir)
			if err != nil {
				t.Fatal(err)
			}
			defer rzProc.Terminate()

			var szProc *LocalToolProcess
			var senderStarted atomic.Bool

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			receiver := PeerEndpoint{
				Name:   "local-rz",
				Reader: rzProc,
				Writer: func(ctx context.Context, p []byte) error {
					_, err := rzProc.Write(p)
					return err
				},
				OnCancel: rzProc.Terminate,
			}

			res, err := Bridge(ctx, receiver, BridgeOptions{
				Filter: FilterConfig{
					ExpectedFilename: tc.filename,
					ExpectedSize:     int64(len(tc.data)),
					MaxFileSize:      1 << 20,
				},
				HandshakeWait: 5 * time.Second,
				StartSender: func(ctx context.Context) (PeerEndpoint, error) {
					senderStarted.Store(true)
					var sErr error
					szProc, sErr = StartLocalSZ(szPath, srcPath)
					if sErr != nil {
						return PeerEndpoint{}, sErr
					}
					return PeerEndpoint{
						Name:   "local-sz",
						Reader: szProc,
						Writer: func(ctx context.Context, p []byte) error {
							_, err := szProc.Write(p)
							return err
						},
						OnCancel: szProc.Terminate,
					}, nil
				},
				OnProgress: func(transferred, total int64, retransmits int) {
					if transferred > int64(len(tc.data)) {
						t.Errorf("进度字节数 %d 超过了源文件长度 %d", transferred, len(tc.data))
					}
				},
			})
			if szProc != nil {
				defer szProc.Terminate()
			}
			if err != nil {
				t.Fatalf("Bridge 失败: %v (rz stderr=%q)", err, rzProc.StderrSummary())
			}
			if !senderStarted.Load() || !res.SenderZFIN || !res.ReceiverZFIN {
				t.Fatalf("结束状态异常: %+v", res)
			}
			szCode, szErr := szProc.Wait(5 * time.Second)
			rzCode, rzErr := rzProc.Wait(5 * time.Second)
			if szErr != nil || szCode != 0 || rzErr != nil || rzCode != 0 {
				t.Fatalf("工具退出非零: sz=(%d,%v) rz=(%d,%v)", szCode, szErr, rzCode, rzErr)
			}

			gotPath := filepath.Join(dstDir, tc.filename)
			gotBytes, err := os.ReadFile(gotPath)
			if err != nil {
				t.Fatalf("读取接收文件失败: %v", err)
			}
			wantSum := sha256.Sum256(tc.data)
			gotSum := sha256.Sum256(gotBytes)
			if hex.EncodeToString(wantSum[:]) != hex.EncodeToString(gotSum[:]) {
				t.Fatalf("SHA-256 不一致: got=%x want=%x", gotSum, wantSum)
			}
		})
	}
}

func TestBridgeRetransmitCountingAndCancelNoOrphan(t *testing.T) {
	// 1. 使用转发 Writer 实际收帧的因果信号驱动 ZRPOS、重发和 ZFIN/OO，确保零竞态。
	t.Run("retransmit does not double count progress", func(t *testing.T) {
		s2rR, s2rW := io.Pipe()
		r2sR, r2sW := io.Pipe()
		defer s2rR.Close()
		defer s2rW.Close()
		defer r2sR.Close()
		defer r2sW.Close()

		gotFirstData := make(chan struct{}, 1)
		gotZRPOS := make(chan struct{}, 1)
		gotSenderZFIN := make(chan struct{}, 1)
		gotRecvZFIN := make(chan struct{}, 1)
		gotOO := make(chan struct{}, 1)

		var recvAccum bytes.Buffer
		var sendAccum bytes.Buffer
		zfinHdr := EncodeHexHeader(ZFIN, [4]byte{})
		var pos50 [4]byte
		binary.LittleEndian.PutUint32(pos50[:], 50)
		zrpos50Hdr := EncodeHexHeader(ZRPOS, pos50)

		receiver := PeerEndpoint{
			Name:   "fake-recv",
			Reader: r2sR,
			Writer: func(ctx context.Context, p []byte) error {
				recvAccum.Write(p)
				if bytes.Contains(recvAccum.Bytes(), bytes.Repeat([]byte("A"), 100)) {
					select {
					case gotFirstData <- struct{}{}:
					default:
					}
				}
				if bytes.Contains(recvAccum.Bytes(), zfinHdr) {
					select {
					case gotSenderZFIN <- struct{}{}:
					default:
					}
				}
				if bytes.HasSuffix(recvAccum.Bytes(), []byte("OO")) {
					select {
					case gotOO <- struct{}{}:
					default:
					}
				}
				return nil
			},
			OnCancel: func() { _ = r2sR.Close() },
		}

		// 接收端脚本协程：发 ZRINIT -> 等 Bridge 真正交付首批 ZDATA(0..100) 后发 ZRPOS(50) -> 等 ZFIN 后回 ZFIN -> 等 OO 后关流。
		go func() {
			defer r2sW.Close()
			_, _ = r2sW.Write(EncodeHexHeader(ZRINIT, [4]byte{}))
			<-gotFirstData
			_, _ = r2sW.Write(zrpos50Hdr)
			<-gotSenderZFIN
			_, _ = r2sW.Write(zfinHdr)
			<-gotOO
		}()

		// 发送端脚本协程：发 ZFILE + ZDATA(0..100) -> 等 Bridge 交付 ZRPOS(50) 后重发 ZDATA(50..100) + ZEOF(100) + ZFIN -> 等接收端 ZFIN 后发 OO。
		startFakeSender := func() {
			go func() {
				defer s2rW.Close()
				_, _ = s2rW.Write(EncodeBin32Header(ZFILE, [4]byte{}))
				_, _ = s2rW.Write(EncodeSubpacket([]byte("f.bin\x00100 0 0\x00"), ZCRCW, true))
				_, _ = s2rW.Write(EncodeBin32Header(ZDATA, [4]byte{}))
				_, _ = s2rW.Write(EncodeSubpacket(bytes.Repeat([]byte("A"), 100), ZCRCE, true))
				<-gotZRPOS
				_, _ = s2rW.Write(EncodeBin32Header(ZDATA, pos50))
				_, _ = s2rW.Write(EncodeSubpacket(bytes.Repeat([]byte("B"), 50), ZCRCE, true))
				var pos100 [4]byte
				binary.LittleEndian.PutUint32(pos100[:], 100)
				_, _ = s2rW.Write(EncodeBin32Header(ZEOF, pos100))
				_, _ = s2rW.Write(zfinHdr)
				<-gotRecvZFIN
				_, _ = s2rW.Write([]byte("OO"))
			}()
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := Bridge(ctx, receiver, BridgeOptions{
			Filter: FilterConfig{ExpectedFilename: "f.bin", ExpectedSize: 100, MaxFileSize: 1024},
			StartSender: func(ctx context.Context) (PeerEndpoint, error) {
				startFakeSender()
				return PeerEndpoint{
					Name:   "fake-send",
					Reader: s2rR,
					Writer: func(ctx context.Context, p []byte) error {
						sendAccum.Write(p)
						if bytes.Contains(sendAccum.Bytes(), zrpos50Hdr) {
							select {
							case gotZRPOS <- struct{}{}:
							default:
							}
						}
						if bytes.Contains(sendAccum.Bytes(), zfinHdr) {
							select {
							case gotRecvZFIN <- struct{}{}:
							default:
							}
						}
						return nil
					},
					OnCancel: func() { _ = s2rR.Close() },
				}, nil
			},
			OnProgress: func(transferred, total int64, retransmits int) {
				if transferred > 100 {
					t.Errorf("重传导致进度越界: %d > 100", transferred)
				}
			},
		})
		if err != nil {
			t.Fatalf("重传测试失败: %v", err)
		}
		if res.Retransmits != 1 || res.Transferred != 100 || !res.SenderOO {
			t.Fatalf("重传/终态统计错误: %+v", res)
		}
	})

	// 2. 验证双方 ZFIN 后对端不关 EOF 时，收尾看门狗按 FinishWait 有界回收而非无限阻塞。
	t.Run("post ZFIN without EOF terminates cleanly at finish deadline", func(t *testing.T) {
		s2rR, s2rW := io.Pipe()
		r2sR, r2sW := io.Pipe()
		defer s2rW.Close()
		defer r2sW.Close()

		var cancelRecvCalls, cancelSendCalls atomic.Int32
		gotSenderZFIN := make(chan struct{}, 1)
		zfinHdr := EncodeHexHeader(ZFIN, [4]byte{})

		receiver := PeerEndpoint{
			Name:   "no-eof-recv",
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
			OnCancel: func() {
				cancelRecvCalls.Add(1)
				_ = r2sR.Close()
			},
		}

		go func() {
			_, _ = r2sW.Write(EncodeHexHeader(ZRINIT, [4]byte{}))
			<-gotSenderZFIN
			_, _ = r2sW.Write(zfinHdr)
			// 故意不关闭 r2sW 模拟不发 EOF 的对端。
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		res, err := Bridge(ctx, receiver, BridgeOptions{
			Filter:     FilterConfig{ExpectedFilename: "e.bin", ExpectedSize: 0, MaxFileSize: 1024},
			FinishWait: 80 * time.Millisecond,
			StartSender: func(ctx context.Context) (PeerEndpoint, error) {
				go func() {
					_, _ = s2rW.Write(EncodeBin32Header(ZFILE, [4]byte{}))
					_, _ = s2rW.Write(EncodeSubpacket([]byte("e.bin\x000 0 0\x00"), ZCRCW, true))
					_, _ = s2rW.Write(EncodeBin32Header(ZEOF, [4]byte{}))
					_, _ = s2rW.Write(zfinHdr)
					// 故意不关闭 s2rW。
				}()
				return PeerEndpoint{
					Name:   "no-eof-send",
					Reader: s2rR,
					Writer: func(ctx context.Context, p []byte) error { return nil },
					OnCancel: func() {
						cancelSendCalls.Add(1)
						_ = s2rR.Close()
					},
				}, nil
			},
		})
		if err != nil || !res.SenderZFIN || !res.ReceiverZFIN {
			t.Fatalf("双方 ZFIN 后收尾应正常结束: res=%+v err=%v", res, err)
		}
		if cancelRecvCalls.Load() > 1 || cancelSendCalls.Load() > 1 {
			t.Fatalf("每端取消回调至多调用一次: recv=%d send=%d", cancelRecvCalls.Load(), cancelSendCalls.Load())
		}
	})

	// 2.5 验证 ZHEX 帧在 14 位 hex 与 CR/LF 分片到达时不会提前放行并丢弃帧尾，且 ZFIN 后 "OO" 仍能完整通过。
	t.Run("ZHEX split after 14 hex digits preserves CRLF and trailing OO", func(t *testing.T) {
		fRecv := NewStreamFilter(DirReceiverToSender, FilterConfig{ExpectedFilename: "e.bin", ExpectedSize: 0, MaxFileSize: 1024})
		zrinit := []byte("**\x18B0100000067b610\r\x8a\x11")
		// 先喂恰好 18 字节（ZPAD*2 + ZDLE + ZHEX + 14 hex），此时不得放行。
		out1, err := fRecv.Feed(zrinit[:18])
		if err != nil || len(out1) != 0 {
			t.Fatalf("ZHEX 缺少 CR/LF 时不应提前放行: out=%q err=%v", out1, err)
		}
		// 再喂单独的 '\r'，仍须等待 LF/0x8a。
		out2, err := fRecv.Feed(zrinit[18:19])
		if err != nil || len(out2) != 0 {
			t.Fatalf("ZHEX 仅到 CR 时不应提前放行: out=%q err=%v", out2, err)
		}
		// 喂剩余 '\x8a\x11'，应完整放行含帧尾的整帧。
		out3, err := fRecv.Feed(zrinit[19:])
		if err != nil || !bytes.Equal(out3, zrinit) {
			t.Fatalf("ZHEX 完整帧尾未保留: got=%q want=%q err=%v", out3, zrinit, err)
		}

		// 验证发送端 ZFIN 分片后紧跟 "OO" 也能完整保留 ZFIN 帧尾与 "OO"。
		bothZFIN := false
		sawOO := false
		fSend := NewStreamFilter(DirSenderToReceiver, FilterConfig{ExpectedFilename: "e.bin", ExpectedSize: 0, MaxFileSize: 1024})
		fSend.CanExpectOO = func() bool { return bothZFIN }
		fSend.OnOO = func() { sawOO = true }
		fSend.OnFrame = func(_ StreamDirection, h Header) error {
			if h.Type == ZFIN {
				bothZFIN = true
			}
			return nil
		}
		zfin := []byte("**\x18B0800000000022d\r\x8a")
		if o, err := fSend.Feed(zfin[:18]); err != nil || len(o) != 0 {
			t.Fatalf("ZFIN 18 字节分片不应提前放行: out=%q err=%v", o, err)
		}
		if o, err := fSend.Feed(zfin[18:19]); err != nil || len(o) != 0 {
			t.Fatalf("ZFIN 仅 CR 分片不应提前放行: out=%q err=%v", o, err)
		}
		oFin, err := fSend.Feed(append(append([]byte(nil), zfin[19:]...), 'O', 'O'))
		if err != nil {
			t.Fatalf("ZFIN 尾部与 OO 校验失败: %v", err)
		}
		wantFinOO := append(append([]byte(nil), zfin...), 'O', 'O')
		if !bytes.Equal(oFin, wantFinOO) || !sawOO {
			t.Fatalf("ZFIN 帧尾或 OO 丢失: got=%q want=%q sawOO=%t", oFin, wantFinOO, sawOO)
		}
	})

	// 3. 验证等待首帧 ZRINIT 时累积溢出与超时均会清理并至多取消一次。
	t.Run("handshake overflow and timeout cancel at most once", func(t *testing.T) {
		r, w := io.Pipe()
		defer w.Close()
		var cancels atomic.Int32
		go func() {
			// 反复发送 ZACK 填充 initialOut 直到超过 maxInitialHandshakeOut，永远不发 ZRINIT。
			zack := EncodeHexHeader(ZACK, [4]byte{})
			for range 400 {
				if _, err := w.Write(zack); err != nil {
					return
				}
			}
		}()
		_, err := Bridge(context.Background(), PeerEndpoint{
			Name:     "flood-recv",
			Reader:   r,
			Writer:   func(context.Context, []byte) error { return nil },
			OnCancel: func() { cancels.Add(1); _ = r.Close() },
		}, BridgeOptions{
			Filter:        FilterConfig{ExpectedFilename: "a.bin", ExpectedSize: 1, MaxFileSize: 1024},
			HandshakeWait: 2 * time.Second,
			StartSender: func(context.Context) (PeerEndpoint, error) {
				t.Fatal("不应启动发送端")
				return PeerEndpoint{}, nil
			},
		})
		if err == nil || cancels.Load() != 1 {
			t.Fatalf("握手累积溢出应拒绝且仅取消一次: err=%v cancels=%d", err, cancels.Load())
		}
	})

	// 4. 验证慢端阻塞时取消立即生效并回收本地 rz 子进程，无僵尸遗留。
	t.Run("cancel terminates local rz cleanly", func(t *testing.T) {
		rzPath, err := FindLocalTool("rz")
		if err != nil {
			t.Skipf("本机缺少 rz: %v", err)
		}
		dir := filepath.Join(t.TempDir(), "rz")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		rzProc, err := StartLocalRZ(rzPath, dir)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		receiver := PeerEndpoint{
			Name:     "local-rz",
			Reader:   rzProc,
			Writer:   func(ctx context.Context, p []byte) error { _, err := rzProc.Write(p); return err },
			OnCancel: rzProc.Terminate,
		}
		blockR, blockW := io.Pipe()
		defer blockW.Close()
		defer blockR.Close()

		_, err = Bridge(ctx, receiver, BridgeOptions{
			Filter: FilterConfig{ExpectedFilename: "stall.bin", ExpectedSize: 100, MaxFileSize: 1024},
			StartSender: func(ctx context.Context) (PeerEndpoint, error) {
				return PeerEndpoint{
					Name:     "stalled-sender",
					Reader:   blockR,
					Writer:   func(ctx context.Context, p []byte) error { return nil },
					OnCancel: func() { _ = blockR.Close() },
				}, nil
			},
		})
		if err == nil {
			t.Fatal("取消后应返回错误")
		}
		select {
		case <-rzProc.done:
		case <-time.After(2 * time.Second):
			t.Fatal("取消后本机 rz 子进程未在有界时间内回收")
		}
	})
}

func TestToolVersionAndSizeLimits(t *testing.T) {
	v12 := ParseToolVersion("rz", "rz (lrzsz) 0.12.20\n")
	v13 := ParseToolVersion("sz", "sz (lsz) (lrzsz) 0.13.1\n")
	vUnk := ParseToolVersion("rz", "unknown-tool")
	if !v12.Known || v12.Major != 0 || v12.Minor != 12 {
		t.Fatalf("0.12 解析错误: %+v", v12)
	}
	if !v13.Known || v13.Major != 0 || v13.Minor != 13 {
		t.Fatalf("0.13 解析错误: %+v", v13)
	}
	if MaxSupportedFileSize(v13, v12) != (1<<31)-1 {
		t.Fatalf("含 0.12 时上限应为 2GiB-1，实际 %d", MaxSupportedFileSize(v13, v12))
	}
	if MaxSupportedFileSize(v13, v13) != (1<<32)-1 {
		t.Fatalf("双 0.13 时上限应为 4GiB-1，实际 %d", MaxSupportedFileSize(v13, v13))
	}
	if MaxSupportedFileSize(v13, vUnk) != (1<<31)-1 {
		t.Fatalf("未知版本应保守限制为 2GiB-1，实际 %d", MaxSupportedFileSize(v13, vUnk))
	}
}
