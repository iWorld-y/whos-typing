// 本文件验证接入选项、退出码和 JSON 输出格式。
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"whos-typing/internal/control"
)

func TestParseAttachWaitStableAndJSON(t *testing.T) {
	for _, tc := range []struct {
		wait string
		want time.Duration
	}{
		{"5s", 5 * time.Second},
		{"550ms", 550 * time.Millisecond},
		{"0", 0},
		{"0s", 0},
	} {
		o, err := parseArgs([]string{"--session", "session_a", "attach", "--json", "--wait-stable", tc.wait, "--auto", "--remote", "--shell", "bash"})
		if err != nil || !o.auto || !o.json || o.session != "session_a" || o.waitStable == nil || *o.waitStable != tc.want {
			t.Fatalf("解析 --wait-stable %s: %+v %v", tc.wait, o, err)
		}
	}
	for _, tail := range [][]string{
		{"--wait-stable", "5s"},
		{"--auto", "--wait-stable", "-1s"},
		{"--auto", "--wait-stable", "bad"},
		{"--auto", "--wait-stable"},
		{"--auto", "--wait-stable", "0s", "--wait-stable", "5s"},
		{"--json", "--json"},
	} {
		args := append([]string{"attach", "--remote", "--shell", "bash"}, tail...)
		if _, err := parseArgs(args); err == nil {
			t.Fatalf("未拒绝参数 %v", args)
		}
	}
}

func TestAttachResultOutput(t *testing.T) {
	failure := control.AttachResult{AttachDiagnostic: control.AttachDiagnostic{
		SessionID: "session_a", Reason: control.AttachHumanInput, Message: "目标有人工输入", SuggestedAction: "请先完成输入",
	}}
	for _, result := range []control.AttachResult{
		{Success: true, AttachDiagnostic: control.AttachDiagnostic{SessionID: "session_a", Message: "远端 Bash 已接入。"}},
		failure,
	} {
		var stdout, stderr bytes.Buffer
		if err := printAttach(&stdout, &stderr, true, result); err != nil {
			t.Fatal(err)
		}
		var got control.AttachResult
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || got != result || stderr.Len() != 0 {
			t.Fatalf("结果输出不符: stdout=%q stderr=%q err=%v", &stdout, &stderr, err)
		}
	}
	var stderr bytes.Buffer
	if err := printAttach(io.Discard, &stderr, false, failure); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"session_a", failure.Message, failure.SuggestedAction} {
		if !strings.Contains(stderr.String(), part) {
			t.Fatalf("文本失败结果缺少 %q: %q", part, &stderr)
		}
	}
}

func TestAttachInvalidArgumentsReturnJSONAndNonZero(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--session", "session_a", "attach", "--remote", "--shell", "bash", "--auto", "--wait-stable", "-1s", "--json"}, &stdout, &stderr)
	var result control.AttachResult
	if err := json.Unmarshal(stdout.Bytes(), &result); code != 2 || err != nil || result.Success ||
		result.SessionID != "session_a" || result.Reason != control.AttachUnknown || stderr.Len() != 0 {
		t.Fatalf("退出码 %d，stdout=%q stderr=%q，解析错误 %v", code, &stdout, &stderr, err)
	}
}
