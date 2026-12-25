package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type transferWorkspaceStub struct {
	*workspaceStub
	supported bool
	mu        sync.Mutex
	seen      []TransferRequest
	handler   func(ctx context.Context, req TransferRequest, emit func(TransferEvent) error) TransferResult
}

func (w *transferWorkspaceStub) SupportsZmodemTransfer() bool { return w.supported }

func (w *transferWorkspaceStub) TransferFile(ctx context.Context, req TransferRequest, emit func(TransferEvent) error) TransferResult {
	w.mu.Lock()
	w.seen = append(w.seen, req)
	h := w.handler
	w.mu.Unlock()
	if h != nil {
		return h(ctx, req, emit)
	}
	return TransferResult{
		Direction:     req.Direction,
		Channel:       "zmodem",
		Phase:         "done",
		Success:       true,
		PublishStatus: PublishPublished,
		CleanupStatus: CleanupCleaned,
	}
}

func TestTransferProtocolNegotiationSameConnectionAndOldGUIRefusal(t *testing.T) {
	dir := testDir(t)
	// 旧窗口只实现 Workspace，不支持 zmodem_transfer。
	oldWS := &workspaceStub{
		sessions: map[string]Executor{
			"session_01": executorFunc(func(_ context.Context, cmd string) Result {
				return Result{ExitCode: 0}
			}),
		},
		current: "session_01",
	}
	srv, err := listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(oldWS)
	defer srv.Close()

	req := TransferRequest{
		Direction:  TransferUpload,
		SessionID:  "session_01",
		LocalPath:  "/tmp/local-secret.bin",
		RemotePath: "/srv/app.bin",
	}
	res, err := transferFile(context.Background(), socketPath(dir), req, nil)
	if err == nil || !strings.Contains(err.Error(), "升级") {
		t.Fatalf("旧窗口应拒绝 ZMODEM 传输: res=%+v err=%v", res, err)
	}
	if res.PublishStatus != PublishNotPublished || res.CleanupStatus != CleanupNotNeeded {
		t.Fatalf("旧窗口拒绝状态异常: %+v", res)
	}
	// 旧 CLI 命令（不经 hello 直接执行）仍应继续工作。
	var out bytes.Buffer
	code, err := run(socketPath(dir), "echo legacy", &out)
	if err != nil || code != 0 {
		t.Fatalf("旧 CLI 命令不应受影响: code=%d err=%v", code, err)
	}
	// 不经 hello 直接发送 file.transfer 必须被服务端拒绝。
	conn, err := net.DialTimeout("unix", socketPath(dir), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = json.NewEncoder(conn).Encode(request{Action: "file.transfer", Transfer: &req})
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := json.Unmarshal(line, &reply); err != nil || reply.Error == "" {
		t.Fatalf("未握手请求应被拒绝: %s", line)
	}
}

func TestTransferProtocolRejectsBeforeSendingPayloadToOldGUI(t *testing.T) {
	dir := testDir(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath(dir), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	observed := make(chan string, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			observed <- ""
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		first, _ := reader.ReadBytes('\n')
		_ = json.NewEncoder(conn).Encode(response{Version: protocolVersion, MultiSession: true, ZmodemTransfer: false})
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		rest, _ := io.ReadAll(reader)
		observed <- string(append(first, rest...))
	}()

	req := TransferRequest{
		Direction:  TransferUpload,
		SessionID:  "session_01",
		LocalPath:  "/tmp/never-send-this.bin",
		RemotePath: "/srv/never-send-remote.bin",
	}
	if _, err := transferFile(context.Background(), socketPath(dir), req, nil); err == nil {
		t.Fatal("缺少 zmodem_transfer 能力时应拒绝")
	}
	wire := <-observed
	if !strings.Contains(wire, `"hello"`) || strings.Contains(wire, "never-send") || strings.Contains(wire, "file.transfer") {
		t.Fatalf("能力不满足时不应发送传输请求: %q", wire)
	}
}

func TestTransferProtocolStreamingEventsAndDisconnectClassification(t *testing.T) {
	dir := testDir(t)
	ws := &transferWorkspaceStub{
		workspaceStub: &workspaceStub{
			sessions: map[string]Executor{
				"session_01": executorFunc(func(context.Context, string) Result { return Result{} }),
			},
			current: "session_01",
		},
		supported: true,
	}
	ws.handler = func(ctx context.Context, req TransferRequest, emit func(TransferEvent) error) TransferResult {
		_ = emit(TransferEvent{
			Phase:     "plan",
			RequestID: "req-1",
			Direction: req.Direction,
			Channel:   "zmodem",
			Relay:     "local_sz -> remote_rz",
			Source:    &TransferEndpoint{Role: "local", Path: req.LocalPath},
			Target:    &TransferEndpoint{Role: "remote_attach", SessionID: req.SessionID, Path: req.RemotePath},
		})
		_ = emit(TransferEvent{Phase: "transferring", RequestID: "req-1", TotalBytes: 100, TransferredBytes: 50})
		_ = emit(TransferEvent{Phase: "verifying", RequestID: "req-1", TotalBytes: 100, TransferredBytes: 100})
		_ = emit(TransferEvent{Phase: "publishing", RequestID: "req-1"})
		_ = emit(TransferEvent{Phase: "cleaning", RequestID: "req-1"})
		return TransferResult{
			RequestID:     "req-1",
			Direction:     req.Direction,
			Channel:       "zmodem",
			Relay:         "local_sz -> remote_rz",
			Phase:         "done",
			Success:       true,
			Source:        TransferEndpoint{Role: "local", Path: req.LocalPath},
			Target:        TransferEndpoint{Role: "remote_attach", SessionID: req.SessionID, Path: req.RemotePath},
			FileBytes:     100,
			SourceSHA256:  strings.Repeat("a", 64),
			TargetSHA256:  strings.Repeat("a", 64),
			PublishStatus: PublishPublished,
			CleanupStatus: CleanupCleaned,
		}
	}
	srv, err := listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ws)
	defer srv.Close()

	var phases []string
	res, err := transferFile(context.Background(), socketPath(dir), TransferRequest{
		Direction:  TransferUpload,
		SessionID:  "session_01",
		LocalPath:  "/tmp/sample.bin",
		RemotePath: "/srv/sample.bin",
	}, func(ev TransferEvent) {
		phases = append(phases, ev.Phase)
	})
	if err != nil || !res.OK() {
		t.Fatalf("正常传输失败: res=%+v err=%v", res, err)
	}
	want := []string{"plan", "transferring", "verifying", "publishing", "cleaning"}
	if strings.Join(phases, ",") != strings.Join(want, ",") {
		t.Fatalf("事件顺序 = %v，期望 %v", phases, want)
	}

	// 模拟发布阶段断连 -> PublishStatus 必须为 unknown。
	dirDrop := testDir(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath(dirDrop), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		_, _ = r.ReadBytes('\n')
		_ = json.NewEncoder(conn).Encode(response{Version: protocolVersion, MultiSession: true, ZmodemTransfer: true})
		_, _ = r.ReadBytes('\n')
		_ = json.NewEncoder(conn).Encode(response{Phase: "publishing", TransferEvent: &TransferEvent{Phase: "publishing", RequestID: "req-pub"}})
		// 直接断开不发 done 回执。
	}()
	dropRes, dropErr := transferFile(context.Background(), socketPath(dirDrop), TransferRequest{
		Direction:  TransferUpload,
		SessionID:  "session_01",
		LocalPath:  "/tmp/sample.bin",
		RemotePath: "/srv/sample.bin",
	}, nil)
	if dropErr == nil || dropRes.PublishStatus != PublishUnknown || dropRes.CleanupStatus != CleanupUnknown {
		t.Fatalf("发布中段断连应报告 unknown: res=%+v err=%v", dropRes, dropErr)
	}
}
