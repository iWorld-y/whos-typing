//go:build e2e

// 使用临时 sshd 和真实 CLI 验收命令追踪。仅省略桌面渲染，窗格按工作区生命周期回收。
package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/shell"
	"whos-typing/internal/sshlink"
)

func TestCommandLifecycleSSH(t *testing.T) {
	dir := os.Getenv("WT_LIFECYCLE_DIR")
	if dir == "" {
		t.Skip("由 scripts/test-ssh-managed.py --lifecycle 提供独立 SSH 环境")
	}
	t.Chdir(dir)
	t.Setenv("WHOS_TYPING_TEST_DIR", "ctl")
	server, err := control.Listen()
	if err != nil {
		t.Fatal(err)
	}
	ws := testWorkspace(t)
	go server.Serve(ws)
	defer server.Close()
	defer ws.shutdown()
	link := &sshlink.Link{Target: "wt-fixture", Config: "config", Socket: "master", SSH: "/usr/bin/ssh"}
	ws.managedFactory = func(_ string, _ func(int), _, _ string) (*pane, error) {
		sh, err := shell.NewManaged(dir, link)
		if err != nil {
			return nil, err
		}
		timer := time.AfterFunc(55*time.Second, func() { _ = sh.Close() })
		go io.Copy(io.Discard, sh)
		return &pane{target: managedController{ManagedSession: sh}, closeFn: func() {
			timer.Stop()
			_ = sh.Close()
			select {
			case <-sh.Done():
			case <-time.After(6 * time.Second):
				t.Error("受管通道未关闭")
			}
		}}, nil
	}
	run := func(want int, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = time.Second
		data, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || ctx.Err() != nil {
			t.Fatalf("%q: %s %v", args, data, err)
		}
		return string(data)
	}
	cli := func(want int, args ...string) string {
		t.Helper()
		return run(want, append([]string{"./cli"}, args...)...)
	}
	info := func(want int, args ...string) control.CommandInfo {
		t.Helper()
		data := cli(want, append(args, "--json")...)
		var result control.CommandInfo
		if err := json.Unmarshal([]byte(data), &result); err != nil || result.CommandID == "" || strings.Contains(data, "SECRET_OUTPUT") {
			t.Fatalf("追踪响应错误: %s %v", data, err)
		}
		return result
	}
	open := func() control.CreatedSession {
		t.Helper()
		created, err := ws.OpenManagedSSH(link.Target, link.Config, false)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	a := open()
	counter := filepath.Join(dir, "count")
	if err := os.WriteFile(counter, []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := "f='" + strings.ReplaceAll(counter, "'", "'\\''") + "'; echo $(($(cat \"$f\")+1)) > \"$f\"; echo SECRET_OUTPUT; sleep 1; (exit 7)"
	msg := cli(1, "--session", a.SessionID, "--timeout", "200ms", cmd)
	match := regexp.MustCompile(`command_id=([^ ]+)`).FindStringSubmatch(msg)
	if len(match) != 2 || !strings.Contains(msg, "本次等待超时") {
		t.Fatal(msg)
	}
	id := match[1]
	if got := info(0, "command", "status", id); got.State != "running" || got.SessionID != a.SessionID || got.WaitTimeout {
		t.Fatal(got)
	}
	if got := info(1, "command", "wait", id, "--timeout", "50ms"); !got.WaitTimeout || got.ExitCode != nil {
		t.Fatal(got)
	}
	got := info(7, "command", "wait", id, "--timeout", "8s")
	count, err := os.ReadFile(counter)
	if got.CommandID != id || got.State != "completed" || got.ExitCode == nil || *got.ExitCode != 7 || got.WaitTimeout || err != nil || strings.TrimSpace(string(count)) != "1" {
		t.Fatalf("%+v count=%s %v", got, count, err)
	}
	t.Logf("首次超时、再次超时、等待原退出码 7，执行次数 1，耗时 %d ms", got.ElapsedMS)
	b := open()
	submit := func(session string) string {
		t.Helper()
		data := cli(0, "--session", session, "--async", "--json", "echo SECRET_OUTPUT; sleep 15")
		var r control.CommandInfo
		if json.Unmarshal([]byte(data), &r) != nil || r.CommandID == "" || r.SessionID != session || r.State != "running" {
			t.Fatal(data)
		}
		end := time.Now().Add(5 * time.Second)
		for time.Now().Before(end) {
			var d control.Diagnostic
			if json.Unmarshal([]byte(cli(0, "--session", session, "session", "status", "--json")), &d) == nil && d.Remote == "running" {
				return r.CommandID
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("未收到 RUN")
		return ""
	}
	closeID := submit(a.SessionID)
	ws.closeTab(a.TabID)
	if r := info(0, "command", "status", closeID); r.State != "unknown" || r.ExitCode != nil || !strings.Contains(r.Message, "会话已关闭") {
		t.Fatal(r)
	}
	if r := info(7, "command", "wait", id); r.State != "completed" || r.ElapsedMS != got.ElapsedMS || !strings.Contains(r.Message, "会话已关闭") {
		t.Fatal(r)
	}
	disconnectID := submit(b.SessionID)
	run(0, link.SSH, "-F", link.Config, "-S", link.Socket, "-O", "exit", link.Target)
	if r := info(1, "command", "wait", disconnectID, "--timeout", "8s"); r.State != "unknown" || r.ExitCode != nil || r.WaitTimeout {
		t.Fatal(r)
	}
	if msg := cli(1, "command", "status", "invalid"); !strings.Contains(msg, "已失效") {
		t.Fatal(msg)
	}
	t.Log("异步受理、会话关闭、已完成记录保留、断线、失效 ID 通过")
}
