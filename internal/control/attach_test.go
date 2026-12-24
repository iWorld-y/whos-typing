// 本文件验证接入能力协商、目标绑定和诊断回执。
package control

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type attachWorkspaceStub struct{ *workspaceStub }

func (w attachWorkspaceStub) SupportsAttachDiagnostics() bool { return true }

type stableAttacherStub struct {
	attach func(time.Duration, func() error) error
}

func (s stableAttacherStub) Execute(context.Context, string) Result { return Result{} }

func (s stableAttacherStub) AttachAutoWithStableWait(_ context.Context, _ string, wait time.Duration, notify func() error) error {
	return s.attach(wait, notify)
}

func TestAttachDiagnosticsProtocol(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait *time.Duration
		want time.Duration
		err  error
	}{
		{name: "defaults", want: DefaultAttachWait},
		{name: "explicit", wait: new(5 * time.Second), want: 5 * time.Second},
		{name: "disabled", wait: new(time.Duration(0))},
		{name: "failure", want: DefaultAttachWait, err: &AttachDiagnostic{Reason: AttachTerminalOutput, Message: "目标仍有输出", SuggestedAction: "请等待输出结束"}},
		{name: "unknown", want: DefaultAttachWait, err: errors.New("窗口未能确认原因")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := make(chan time.Duration, 1)
			w := attachWorkspaceStub{&workspaceStub{sessions: map[string]Executor{"session_07": stableAttacherStub{
				attach: func(wait time.Duration, notify func() error) error {
					waits <- wait
					if tc.err != nil {
						return tc.err
					}
					return notify()
				},
			}}}}
			path := readTestServer(t, w)
			var progress bytes.Buffer
			result := requestAttach(path, "", "bash", AttachOptions{Auto: true, WaitStable: tc.wait}, &progress)
			if result.SessionID != "session_07" || result.Success != (tc.err == nil) {
				t.Fatalf("隐式会话绑定或接入结果错误: %+v", result)
			}
			if result.Success {
				if !strings.Contains(progress.String(), "窗口确认") {
					t.Fatalf("未收到确认提示: %q", &progress)
				}
			} else {
				want := AttachFailure("session_07", tc.err)
				if result.AttachDiagnostic != want || result.SuggestedAction == "" {
					t.Fatalf("诊断错误: %+v，期望 %+v", result, want)
				}
				if progress.Len() != 0 {
					t.Fatalf("等待失败时不应提示确认: %q", &progress)
				}
			}
			select {
			case got := <-waits:
				if got != tc.want {
					t.Fatalf("等待上限 = %s，期望 %s", got, tc.want)
				}
			default:
				t.Fatal("未将接入请求路由至目标")
			}
		})
	}
}

func TestAttachDiagnosticsOldWindow(t *testing.T) {
	target := &routedTarget{id: "a"}
	path := readTestServer(t, &workspaceStub{sessions: map[string]Executor{"a": target}})
	var progress bytes.Buffer
	result := requestAttach(path, "a", "bash", AttachOptions{Auto: true}, &progress)
	if !result.Success || !strings.Contains(progress.String(), "旧窗口不支持稳定等待") {
		t.Fatalf("旧窗口默认接入错误: %+v，提示 %q", result, &progress)
	}
	result = requestAttach(path, "a", "bash", AttachOptions{Auto: true, WaitStable: new(time.Second)}, io.Discard)
	if result.Success || result.Reason != AttachUnknown || !strings.Contains(result.SuggestedAction, "升级") {
		t.Fatalf("旧窗口应提示升级: %+v", result)
	}
	result = requestAttach(path, "a", "bash", AttachOptions{Auto: true, WaitStable: new(time.Duration(0))}, io.Discard)
	if !result.Success {
		t.Fatalf("显式关闭等待后接入失败: %+v", result)
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if target.auto != 2 {
		t.Fatalf("旧窗口收到 %d 次请求，期望 2 次", target.auto)
	}
}

func TestAttachDiagnosticsMissingSessionID(t *testing.T) {
	path := readTestServer(t, attachWorkspaceStub{&workspaceStub{sessions: map[string]Executor{}}})
	result := requestAttach(path, "session_missing", "bash", AttachOptions{Auto: true}, io.Discard)
	if result.Success || result.SessionID != "session_missing" || result.Reason != AttachUnknown || result.SuggestedAction == "" {
		t.Fatalf("会话解析错误缺少结构化诊断: %+v", result)
	}
}
