package shell

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

type checkedShell interface {
	SessionIdentity() hostidentity.Identity
	StartCheckedCommand(context.Context, string, string, bool, func() *control.Command) (control.WaitResult, error)
}

func checkIdentityCommand(t *testing.T, s checkedShell, command, expected string, async, want bool) {
	t.Helper()
	log := &control.CommandLog{}
	var record *control.Command
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	wait, err := s.StartCheckedCommand(ctx, command, expected, async, func() *control.Command {
		record = log.Start("test")
		return record
	})
	if !want {
		if err == nil || record != nil || !strings.Contains(err.Error(), expected) {
			t.Fatalf("期望拒绝且不登记，record=%v err=%v", record, err)
		}
		return
	}
	if err != nil || record == nil {
		t.Fatalf("命令未受理: %v", err)
	}
	result := wait(ctx)
	if result.Output != nil {
		out, err := io.ReadAll(result.Output)
		_ = result.Output.Close()
		_ = os.Remove(result.Output.Name())
		if err != nil || len(out) != 0 {
			t.Fatalf("协议或命令有意外输出: %q %v", out, err)
		}
	}
	if result.Err != nil || record.Status().State != "completed" || record.Status().ExitCode == nil || *record.Status().ExitCode != 0 {
		t.Fatalf("命令未完成: %v %+v", result.Err, record.Status())
	}
}

func TestRemoteHostIdentity(t *testing.T) {
	f := remoteFixture(t)
	if i := f.s.SessionIdentity(); i.Channel != "local" || i.Status != "unknown" || i.Hostname != "" {
		t.Fatal(i)
	}
	checkIdentityCommand(t, f.s, "echo nope", "local-host", false, false)
	attachFixture(t, f)
	i := f.s.SessionIdentity()
	if i.Channel != "remote_attach" || i.Status != "cached" || i.Hostname == "" || i.User == "" || i.CWD == "" || len(i.IPs) == 0 {
		t.Fatal(i)
	}
	counter := filepath.Join(t.TempDir(), "executions")
	command := "printf x >> " + remoteQuote(counter)
	checkIdentityCommand(t, f.s, command, "wrong.invalid", true, false)
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Fatalf("不匹配命令被执行: %v", err)
	}
	checkIdentityCommand(t, f.s, command, strings.ToUpper(i.Hostname), false, true)
	checkIdentityCommand(t, f.s, command, i.IPs[0], true, true)
	if _, code, err := f.run(t, "false"); err != nil || code != 1 {
		t.Fatalf("准备退出码失败: %d %v", code, err)
	}
	checkIdentityCommand(t, f.s, `test "$?" -eq 1`, i.Hostname, false, true)
	if got := f.s.SessionIdentity(); got.Status != "verified" || got.Cached().Status != "cached" {
		t.Fatal(got)
	}
	if data, err := os.ReadFile(counter); err != nil || string(data) != "xx" {
		t.Fatalf("执行次数错误: %q %v", data, err)
	}
	f.s.mu.Lock()
	token := f.s.remote.token
	f.s.mu.Unlock()
	if _, _, err := f.run(t, "unset -f __wt_ident_"+token); err != nil {
		t.Fatal(err)
	}
	checkIdentityCommand(t, f.s, command, i.Hostname, true, false)
	if got := f.s.SessionIdentity(); got.Status != "unknown" || got.Hostname != "" || len(got.IPs) != 0 {
		t.Fatal(got)
	}
	f.s.TakeOver()
	if _, err := f.s.Write([]byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && f.s.SessionIdentity().Channel != "local" {
		time.Sleep(10 * time.Millisecond)
	}
	if got := f.s.SessionIdentity(); got.Channel != "local" || got.Status != "unknown" {
		t.Fatal(got)
	}
	if strings.Contains(f.screen(), "__wt_report") || strings.Contains(f.screen(), "\x1eWT:") {
		t.Fatal("远端核验标记泄漏到终端")
	}
}

// TestRemoteIdentitySwitch 验证切换目标和重新接入时不会沿用旧身份。
func TestRemoteIdentitySwitch(t *testing.T) {
	f := remoteFixture(t)
	attachFixture(t, f)
	first := f.s.SessionIdentity()
	checkIdentityCommand(t, f.s, ":", first.Hostname, false, true)
	f.s.TakeOver()
	const cmd = "PATH=./other-bin:$PATH PS1='WT_OTHER_PROMPT> ' /bin/bash --noprofile --norc -i"
	dir := filepath.Join(f.s.command.Dir, "other-bin")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hostname"), []byte("#!/bin/sh\nprintf other.example\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Write([]byte(cmd + "\r")); err != nil {
		t.Fatal(err)
	}
	waitText(t, f, "WT_OTHER_PROMPT> ")
	if got := f.s.SessionIdentity(); got.Status != "unknown" || got.Hostname != "" || len(got.IPs) != 0 {
		t.Fatal(got)
	}
	checkIdentityCommand(t, f.s, ":", first.Hostname, true, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.s.RecoverRemote(ctx, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := f.s.SessionIdentity(); got.Status != "cached" || got.Hostname != "other.example" {
		t.Fatal(got)
	}
	checkIdentityCommand(t, f.s, ":", first.Hostname, true, false)
	checkIdentityCommand(t, f.s, ":", "OTHER", false, true)
}

func TestManagedHostIdentity(t *testing.T) {
	s := newManagedFixture(t)
	i := s.SessionIdentity()
	if i.Channel != "managed_ssh" || i.Status != "cached" || i.Hostname == "" || i.User == "" || i.CWD == "" || len(i.IPs) == 0 {
		t.Fatal(i)
	}
	counter := filepath.Join(t.TempDir(), "executions")
	command := "printf x >> " + remoteQuote(counter)
	checkIdentityCommand(t, s, command, "wrong.invalid", false, false)
	checkIdentityCommand(t, s, command, "wrong.invalid", true, false)
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Fatalf("不匹配命令被执行: %v", err)
	}
	short, _, _ := strings.Cut(i.Hostname, ".")
	checkIdentityCommand(t, s, command, strings.ToUpper(short), false, true)
	checkIdentityCommand(t, s, command, i.IPs[0], true, true)
	if got := s.SessionIdentity(); got.Status != "verified" || got.Cached().Status != "cached" {
		t.Fatal(got)
	}
	if data, err := os.ReadFile(counter); err != nil || string(data) != "xx" {
		t.Fatalf("执行次数错误: %q %v", data, err)
	}
	managedRun(t, s, "unset -f __wt_identity")
	checkIdentityCommand(t, s, command, i.Hostname, true, false)
	if got := s.SessionIdentity(); got.Status != "unknown" || got.Hostname != "" || len(got.IPs) != 0 {
		t.Fatal(got)
	}
	if data, err := os.ReadFile(counter); err != nil || string(data) != "xx" {
		t.Fatalf("身份不可用时执行了命令: %q %v", data, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(6 * time.Second):
		t.Fatal("受管通道未关闭")
	}
	if got := s.SessionIdentity(); got.Status != "unknown" || got.Hostname != "" || len(got.IPs) != 0 {
		t.Fatal(got)
	}
	checkIdentityCommand(t, s, command, i.Hostname, true, false)
}
