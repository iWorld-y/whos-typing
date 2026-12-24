// 本文件用隔离的 Bash 窗格验证自动接入的稳定等待和诊断。
package shell

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"whos-typing/internal/control"
)

func receiveAttach[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatalf("等待接入测试事件超时: %v", ctx.Err())
		var zero T
		return zero
	}
}

func requireAttachReason(t *testing.T, err error, reason control.AttachReason) {
	t.Helper()
	var diagnostic *control.AttachDiagnostic
	if !errors.As(err, &diagnostic) || diagnostic.Reason != reason || diagnostic.Message == "" || diagnostic.SuggestedAction == "" {
		t.Fatalf("期望诊断 %s，实际为 %#v (%v)", reason, diagnostic, err)
	}
}

func requireNoAttachWrite(t *testing.T, f *fixture) {
	t.Helper()
	if strings.Contains(f.screen(), "[CLI] 正在接入远端 Bash") {
		t.Fatal("接入失败后仍向目标发送了接入命令")
	}
}

func TestAttachStableIgnoresOtherPaneOutput(t *testing.T) {
	target, sibling := remoteFixture(t), remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 两个窗格各自使用独立的 Session，另一窗格持续重绘屏幕。
	if _, err := sibling.s.Write([]byte("for i in {1..40}; do printf '\\033[HWT_%s' REFRESH; sleep 0.035; done\r")); err != nil {
		t.Fatal(err)
	}
	waitText(t, sibling, "WT_REFRESH")
	sibling.s.mu.Lock()
	before := sibling.s.attachActivity.lastOutput
	sibling.s.mu.Unlock()

	calls := 0
	err := target.s.AttachAutoWithStableWait(ctx, "bash", 2*time.Second, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("另一窗格刷新期间目标接入结果错误: 调用 %d 次，%v", calls, err)
	}
	sibling.s.mu.Lock()
	after := sibling.s.attachActivity.lastOutput
	sibling.s.mu.Unlock()
	if !after.After(before) {
		t.Fatal("目标等待时另一窗格未产生新输出")
	}
	requireNoAttachWrite(t, sibling)
}

func TestAttachStableWaitsForTrailingOutput(t *testing.T) {
	f := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 从子进程异步输出构建收尾文本，当前 Bash 提示符已经可见。
	if _, err := f.s.Write([]byte("(sleep 0.2; printf 'WT_%s\\n' TRAILING) &\r")); err != nil {
		t.Fatal(err)
	}
	calls := 0
	var sawOutput bool
	err := f.s.AttachAutoWithStableWait(ctx, "bash", 2*time.Second, func(context.Context) error {
		calls++
		sawOutput = strings.Contains(f.screen(), "WT_TRAILING")
		return nil
	})
	if err != nil || calls != 1 || !sawOutput {
		t.Fatalf("未在收尾输出结束后接入一次: 调用 %d 次，看到收尾输出 %v，%v", calls, sawOutput, err)
	}
	waitText(t, f, "[CLI] 正在接入远端 Bash")
	if strings.Count(f.screen(), "[CLI] 正在接入远端 Bash") != 1 {
		t.Fatal("接入命令发送次数错误")
	}
}

func TestAttachStableTimesOutWithOutput(t *testing.T) {
	f := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := f.s.Write([]byte("(for i in {1..40}; do printf 'WT_%s\\n' STREAM; sleep 0.045; done) &\r")); err != nil {
		t.Fatal(err)
	}
	waitText(t, f, "WT_STREAM")
	called := false
	err := f.s.AttachAutoWithStableWait(ctx, "bash", 700*time.Millisecond, func(context.Context) error {
		called = true
		return nil
	})
	requireAttachReason(t, err, control.AttachTerminalOutput)
	if called {
		t.Fatal("目标持续输出时不应发起接入确认")
	}
	requireNoAttachWrite(t, f)
}

func TestAttachStablePreservesHumanInput(t *testing.T) {
	f := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typed := make(chan error, 1)
	go func() {
		timer := time.NewTimer(130 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			typed <- ctx.Err()
			return
		case <-timer.C:
		}
		if f.s.OnKey(0, ui.KeyP) {
			typed <- errors.New("稳定等待不应阻止人工按键")
			return
		}
		_, err := f.s.Write([]byte("printf 'WT_%s\\n' DRAFT"))
		typed <- err
	}()
	called := false
	err := f.s.AttachAutoWithStableWait(ctx, "bash", 2*time.Second, func(context.Context) error {
		called = true
		return nil
	})
	if err := receiveAttach(t, ctx, typed); err != nil {
		t.Fatal(err)
	}
	requireAttachReason(t, err, control.AttachHumanInput)
	if called || strings.Contains(f.screen(), "WT_DRAFT") {
		t.Fatal("人工输入未提交时不应确认接入或自动回车")
	}
	requireNoAttachWrite(t, f)

	// 再次发起接入时，已存在的草稿也应阻止写入。
	err = f.s.AttachAutoWithStableWait(ctx, "bash", 0, func(context.Context) error { return nil })
	requireAttachReason(t, err, control.AttachHumanInput)
	if _, err := f.s.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	waitText(t, f, "WT_DRAFT")
}

func TestAttachConfirmationDetectsForegroundChange(t *testing.T) {
	f := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := f.s.AttachAutoWithStableWait(ctx, "bash", 2*time.Second, func(wait context.Context) error {
		f.s.mu.Lock()
		// 模拟已经确认的进程组与本机现在报告的前台进程组不同。
		f.s.remote.activity.group++
		f.s.mu.Unlock()
		select {
		case <-wait.Done():
			return wait.Err()
		case <-time.After(time.Second):
			return errors.New("前台变化未使确认失效")
		}
	})
	requireAttachReason(t, err, control.AttachForegroundBusy)
	requireNoAttachWrite(t, f)
}

func TestAttachStableRejectsBusyForeground(t *testing.T) {
	f := newFixture(t, "/bin/zsh")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := f.s.AttachAutoWithStableWait(ctx, "bash", time.Second, func(context.Context) error {
		t.Error("外层本地 Shell 不应进入远端确认")
		return nil
	})
	requireAttachReason(t, err, control.AttachForegroundBusy)
	requireNoAttachWrite(t, f)
}

func TestAttachStableReportsUnknownForShortBudget(t *testing.T) {
	f := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := f.s.AttachAutoWithStableWait(ctx, "bash", time.Nanosecond, func(context.Context) error {
		t.Error("未达到静默时间不应进入确认")
		return nil
	})
	requireAttachReason(t, err, control.AttachUnknown)
	requireNoAttachWrite(t, f)
}

func TestAttachStableIgnoresOuterShellEditState(t *testing.T) {
	f := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	f.s.mu.Lock()
	f.s.dirty = true
	f.s.mu.Unlock()
	if err := f.s.AttachAutoWithStableWait(ctx, "bash", 2*time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("外层 Shell 的历史编辑状态不应被当成远端草稿: %v", err)
	}
}

func TestAttachStableRejectsHiddenInput(t *testing.T) {
	f := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := f.s.Write([]byte("stty -echo; printf 'WT_%s' HIDDEN; read -r secret; stty echo\r")); err != nil {
		t.Fatal(err)
	}
	waitText(t, f, "WT_HIDDEN")
	err := f.s.AttachAutoWithStableWait(ctx, "bash", 2*time.Second, func(context.Context) error {
		t.Error("目标正在等待隐藏输入时不应允许确认")
		return nil
	})
	requireAttachReason(t, err, control.AttachForegroundBusy)
	requireNoAttachWrite(t, f)
	if _, err := f.s.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
}
