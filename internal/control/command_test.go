// 验证同一条命令可跨连接查询，等待超时不改变终态或再次提交。
package control

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type trackedTarget struct {
	calls      atomic.Int32
	record     *Command
	onDeadline func(*Command)
}

func (e *trackedTarget) Execute(context.Context, string) Result { panic("追踪请求绕过受理") }
func (e *trackedTarget) StartCommand(cmd string, record *Command, async bool) (WaitResult, error) {
	e.record = record
	e.calls.Add(1)
	return func(ctx context.Context) Result {
		select {
		case <-ctx.Done():
			if e.onDeadline != nil {
				e.onDeadline(record)
			}
			return Result{Err: ctx.Err()}
		case <-time.After(time.Second):
			return Result{ExitCode: 7}
		}
	}, nil
}

func TestCommandTracking(t *testing.T) {
	e := &trackedTarget{}
	ws := &workspaceStub{sessions: map[string]Executor{"a": e}}
	path := readTestServer(t, ws)
	_, err := runSession(path, "", "once", 20*time.Millisecond, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "本次等待超时") || !strings.Contains(err.Error(), "command status") || !strings.Contains(err.Error(), "command wait") {
		t.Fatalf("缺少超时提示: %v", err)
	}
	id := strings.Fields(strings.SplitN(err.Error(), "command_id=", 2)[1])[0]
	for _, action := range []string{"command.status", "command.wait"} {
		info, err := commandCall(path, request{Action: action, CommandID: id, Timeout: int64(10 * time.Millisecond)})
		if err != nil || info.CommandID != id || info.SessionID != "a" || info.State != "running" || info.ExitCode != nil || info.WaitTimeout != (action == "command.wait") {
			t.Fatalf("%+v %v", info, err)
		}
	}
	if e.calls.Load() != 1 {
		t.Fatal("重复提交")
	}
	go func() { time.Sleep(20 * time.Millisecond); e.record.Completed(7) }()
	info, err := commandCall(path, request{Action: "command.wait", CommandID: id, Timeout: int64(time.Second)})
	if err != nil || info.State != "completed" || info.WaitTimeout || info.ExitCode == nil || *info.ExitCode != 7 || info.ElapsedMS < 20 {
		t.Fatalf("%+v %v", info, err)
	}
	ws.mu.Lock()
	delete(ws.sessions, "a")
	ws.mu.Unlock()
	final, err := commandCall(path, request{Action: "command.status", CommandID: id})
	if err != nil || final.State != "completed" || final.ElapsedMS != info.ElapsedMS || *final.ExitCode != 7 || !strings.Contains(final.Message, "会话已关闭") || e.calls.Load() != 1 {
		t.Fatalf("%+v %v", final, err)
	}
}

func TestCommandAsyncAndExpired(t *testing.T) {
	e := &trackedTarget{}
	ws := &workspaceStub{sessions: map[string]Executor{"a": e}}
	path := readTestServer(t, ws)
	info, err := commandCall(path, request{Action: "command.submit", Command: "async"})
	if err != nil || info.CommandID == "" || info.SessionID != "a" || info.State != "running" || e.calls.Load() != 1 {
		t.Fatalf("%+v %v", info, err)
	}
	ws.mu.Lock()
	delete(ws.sessions, "a")
	ws.mu.Unlock()
	e.record.Unknown("窗格已关闭")
	info, err = commandCall(path, request{Action: "command.wait", CommandID: info.CommandID, Timeout: int64(time.Second)})
	if err != nil || info.State != "unknown" || info.ExitCode != nil || !strings.Contains(info.Message, "会话已关闭") {
		t.Fatalf("%+v %v", info, err)
	}
	if _, err := commandCall(path, request{Action: "command.status", CommandID: "missing"}); err == nil || !strings.Contains(err.Error(), "已失效") {
		t.Fatal(err)
	}
}

func TestCommandRetention(t *testing.T) {
	var log CommandLog
	running := log.Start("a")
	first := log.Start("b")
	first.Interrupted("未发送")
	if info := first.Status(); info.State != "interrupted" || info.ExitCode != nil {
		t.Fatal(info)
	}
	for range commandHistoryLimit {
		log.Start("b").Completed(0)
	}
	if log.lookup(first.Status().CommandID) != nil || log.lookup(running.Status().CommandID) != running {
		t.Fatal("未按结束顺序淘汰")
	}
	running.Unknown("断线")
	running.Completed(0)
	if info := running.Status(); info.State != "unknown" || info.ExitCode != nil {
		t.Fatal(info)
	}
}

// 模拟未声明追踪能力的 v2 窗口，以及仅成功发出受理帧的窗口。
func TestCommandProtocolCompatibility(t *testing.T) {
	for _, mode := range []string{"legacy", "reject-async", "lost-result", "reject-host-sync", "reject-host-async"} {
		t.Run(mode, func(t *testing.T) {
			path := socketPath(testDir(t))
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			deadline := time.Now().Add(3 * time.Second)
			_ = listener.SetDeadline(deadline)
			observed := make(chan request, 1)
			go func() {
				conn, err := listener.AcceptUnix()
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(deadline)
				enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
				var hello, req request
				if dec.Decode(&hello) != nil || hello.Action != "hello" {
					return
				}
				_ = enc.Encode(response{Version: 2, MultiSession: true, CommandTracking: mode == "lost-result" || strings.HasPrefix(mode, "reject-host-")})
				if dec.Decode(&req) == nil {
					if mode == "lost-result" {
						_ = enc.Encode(response{Phase: "accepted", Command: &CommandInfo{SessionID: "a", CommandID: "known-id", State: "running"}})
					} else {
						_ = enc.Encode(response{ExitCode: 7})
					}
				}
				observed <- req
			}()
			if mode == "reject-host-sync" {
				if _, err := runSessionExpected(path, "a", "once", "server", time.Second, io.Discard); err == nil || !strings.Contains(err.Error(), "升级") {
					t.Fatal(err)
				}
			} else if mode == "reject-async" || mode == "reject-host-async" {
				req := request{Action: "command.submit", Command: "once"}
				if mode == "reject-host-async" {
					req.ExpectHost = "server"
				}
				if _, err := commandCall(path, req); err == nil || !strings.Contains(err.Error(), "升级") {
					t.Fatal(err)
				}
			} else {
				code, err := runSession(path, "a", "once", time.Second, io.Discard)
				if mode == "legacy" && (code != 7 || err != nil) {
					t.Fatalf("%d %v", code, err)
				}
				if mode == "lost-result" && (err == nil || !strings.Contains(err.Error(), "command_id=known-id")) {
					t.Fatal(err)
				}
			}
			select {
			case req := <-observed:
				if strings.HasPrefix(mode, "reject-") && req.Command != "" || mode == "legacy" && (req.Action != "" || req.Command != "once") || mode == "lost-result" && req.Action != "command.exec" {
					t.Fatalf("意外请求 %+v", req)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("协议验证超时")
			}
		})
	}
}

func TestCommandWaitAlreadyClosed(t *testing.T) {
	var log CommandLog
	c := log.Start("closed")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	r := log.query(ctx, &workspaceStub{}, request{Action: "command.wait", CommandID: c.Status().CommandID})
	if ctx.Err() != nil || r.Command == nil || r.Command.State != "unknown" || r.Command.WaitTimeout || !strings.Contains(r.Command.Message, "会话已关闭") {
		t.Fatalf("未立即结束: %+v %v", r.Command, ctx.Err())
	}
}

func TestCommandDeadlineWithFinalState(t *testing.T) {
	for _, state := range []string{"interrupted", "completed"} {
		t.Run(state, func(t *testing.T) {
			e := &trackedTarget{onDeadline: func(c *Command) {
				if state == "completed" {
					c.Completed(7)
				} else {
					c.Interrupted("命令未发送")
				}
			}}
			path := readTestServer(t, &workspaceStub{sessions: map[string]Executor{"a": e}})
			c, err := connectWorkspace(path)
			if err != nil {
				t.Fatal(err)
			}
			defer c.conn.Close()
			_ = c.conn.SetDeadline(time.Now().Add(2 * time.Second))
			if err := c.send(request{Action: "command.exec", Command: "once", Timeout: int64(10 * time.Millisecond)}); err != nil {
				t.Fatal(err)
			}
			if ack, err := c.reply(); err != nil || ack.Phase != "accepted" {
				t.Fatalf("%+v %v", ack, err)
			}
			r, err := c.reply()
			if err != nil || r.Command == nil || r.Command.State != state || r.Command.WaitTimeout {
				t.Fatalf("%+v %v", r.Command, err)
			}
			if state == "interrupted" {
				_, err := runSession(path, "a", "once", 10*time.Millisecond, io.Discard)
				if err == nil || !strings.Contains(err.Error(), "未发送") || strings.Contains(err.Error(), "等待超时") || strings.Contains(err.Error(), "command wait") {
					t.Fatal(err)
				}
			}
		})
	}
}
