// 在真实 Shell 和本机受管组件上验证迟到通知、取消及失效，不连接用户会话。
package shell

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"whos-typing/internal/control"
)

func TestTrackedShellLateCompletion(t *testing.T) {
	for _, kind := range []string{"local", "remote"} {
		t.Run(kind, func(t *testing.T) {
			var log control.CommandLog
			record := log.Start(kind)
			var f *fixture
			if kind == "remote" {
				f = remoteFixture(t)
				attachFixture(t, f)
			} else {
				f = newFixture(t, "/bin/zsh")
			}
			path := filepath.Join(t.TempDir(), "count")
			wait, err := f.s.StartCommand("printf 1 >> '"+path+"'; sleep 0.45; (exit 7)", record, false)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			if result := wait(ctx); result.Err == nil || record.Status().State != "running" {
				t.Fatalf("首次超时: %+v %+v", result, record.Status())
			}
			info := waitTracked(record)
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "1" || info.State != "completed" || info.ExitCode == nil || *info.ExitCode != 7 || info.ElapsedMS < 400 {
				t.Fatalf("迟到的结果: %+v 执行计数 %q %v", info, data, err)
			}

			// 提示符恢复后，异步命令也能独立追踪且不保留输出。
			if kind == "remote" {
				waitRemoteReady(t, f)
			} else {
				f.waitReady(t)
			}
			record = log.Start(kind)
			if _, err := f.s.StartCommand("printf async-output; (exit 9)", record, true); err != nil {
				t.Fatal(err)
			}
			if info := waitTracked(record); info.State != "completed" || info.ExitCode == nil || *info.ExitCode != 9 {
				t.Fatal(info)
			}
			if files, err := filepath.Glob(filepath.Join(f.s.dir, "output-*")); err != nil || len(files) != 0 {
				t.Fatalf("异步输出残留 %v %v", files, err)
			}
		})
	}
}

func TestTrackedRemoteLostNotification(t *testing.T) {
	for _, event := range []string{"exit", "disconnect", "hook", "prompt", "recover"} {
		t.Run(event, func(t *testing.T) {
			var log control.CommandLog
			record := log.Start("remote")
			r := &request{tracking: record, started: true, sent: true, remote: true, abandoned: true}
			remote := &remoteSession{orphan: r}
			r.remoteBinding = remote
			s := &Session{remote: remote}
			s.markUnknown(r)
			switch event {
			case "exit":
				s.controlRemote(remote, "X:42:5")
			case "disconnect":
				s.control("P")
			case "hook":
				s.controlRemote(remote, "F")
			case "prompt":
				s.controlRemote(remote, "C:1")
				s.controlRemote(remote, "P:1")
			case "recover":
				s.abandonRemoteRequests(remote)
			}
			s.controlRemote(remote, "E:0")
			if info := record.Status(); info.State != "unknown" || info.ExitCode != nil {
				t.Fatal(info)
			}
		})
	}
}

func TestTrackedManagedInterrupted(t *testing.T) {
	var log control.CommandLog
	record := log.Start("managed")
	s := newManagedFixture(t)
	blocked := make(chan struct{})
	defer close(blocked)
	s.mu.Lock()
	s.beforeWrite = func() {
		select {
		case <-blocked:
		case <-time.After(3 * time.Second):
			t.Error("等待取消超时")
		}
	}
	s.mu.Unlock()
	if _, err := s.StartCommand("echo should-not-run", record, true); err != nil {
		t.Fatal(err)
	}
	s.TakeOver()
	if info := record.Status(); info.State != "interrupted" || info.ExitCode != nil {
		t.Fatal(info)
	}
}

func TestTrackedManagedLoss(t *testing.T) {
	t.Parallel()
	for _, event := range []string{"close", "disconnect"} {
		t.Run(event, func(t *testing.T) {
			s := newManagedFixture(t)
			var log control.CommandLog
			record := log.Start("managed")
			wait, err := s.StartCommand("sleep 6", record, false)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			if result := wait(ctx); result.Err == nil || record.Status().State != "running" {
				t.Fatal(result)
			}
			if event == "close" {
				_ = s.Close()
			} else if err := s.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-s.Done():
			case <-time.After(8 * time.Second):
				t.Fatal("等待受管通道退出超时")
			}
			if info := record.Status(); info.State != "unknown" || info.ExitCode != nil {
				t.Fatal(info)
			}
		})
	}
}

// waitTracked 最多等待六秒，调用方检查结束状态和原始退出码。
func waitTracked(record *control.Command) control.CommandInfo {
	deadline := time.Now().Add(6 * time.Second)
	for record.Status().State == "running" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return record.Status()
}

func TestRemoteCancelPendingInjection(t *testing.T) {
	var log control.CommandLog
	remote := &remoteSession{}
	output, err := os.CreateTemp(t.TempDir(), "output-")
	if err != nil {
		t.Fatal(err)
	}
	packet := []byte("\x00WT-INJECT:test:pending")
	r := &request{tracking: log.Start("remote"), remoteBinding: remote, remote: true, inject: packet, output: output}
	s := &Session{active: r, remote: remote, token: "test"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := s.waitCommand(ctx, r)
	if result.Err == nil || r.inject != nil || s.active != nil || remote.orphan != nil || r.tracking.Status().State != "interrupted" {
		t.Fatalf("取消后仍有待发送内容或状态错误: %q %+v", r.inject, r.tracking.Status())
	}
	if n, err := s.Write(packet); err != nil || n != len(packet) {
		t.Fatalf("迟到注入包未被丢弃: %d %v", n, err)
	}
}

func TestCloseTrackingActive(t *testing.T) {
	for _, sent := range []bool{false, true} {
		var log control.CommandLog
		r := &request{tracking: log.Start("remote"), sent: sent, remote: true}
		s := &Session{active: r}
		s.closeTracking()
		want := "interrupted"
		if sent {
			want = "unknown"
		}
		if info := r.tracking.Status(); info.State != want || info.ExitCode != nil {
			t.Errorf("sent=%t: %+v", sent, info)
		}
	}
}
