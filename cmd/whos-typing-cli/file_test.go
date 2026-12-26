package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"whos-typing/internal/control"
)

func TestParseFileTransferArgs(t *testing.T) {
	origWD := cliGetwd
	cliGetwd = func() (string, error) { return "/work/demo", nil }
	t.Cleanup(func() { cliGetwd = origWD })

	t.Run("upload relative local and absolute remote", func(t *testing.T) {
		o, err := parseArgs([]string{"--session", "session_01", "--expect-host", "app-01", "file", "upload", "--overwrite", "--json", "./build/app.bin", "/srv/app.new"})
		if err != nil {
			t.Fatalf("解析失败: %v", err)
		}
		if o.action != "file.upload" || !o.json || !o.overwrite {
			t.Fatalf("选项错误: %+v", o)
		}
		wantLocal := filepath.Join("/work/demo", "build/app.bin")
		if o.transfer.SessionID != "session_01" || o.transfer.ExpectHost != "app-01" || o.transfer.LocalPath != wantLocal || o.transfer.RemotePath != "/srv/app.new" || !o.transfer.Overwrite {
			t.Fatalf("请求字段错误: %+v", o.transfer)
		}
	})

	t.Run("download with flags after subcommand", func(t *testing.T) {
		o, err := parseArgs([]string{"--session", "session_02", "file", "download", "--expect-host", "192.0.2.10", "/srv/app.new", "./out.bin"})
		if err != nil {
			t.Fatalf("解析失败: %v", err)
		}
		if o.action != "file.download" || o.transfer.RemotePath != "/srv/app.new" || o.transfer.LocalPath != "/work/demo/out.bin" || o.transfer.ExpectHost != "192.0.2.10" {
			t.Fatalf("请求字段错误: %+v", o.transfer)
		}
	})

	t.Run("copy between two sessions", func(t *testing.T) {
		o, err := parseArgs([]string{"file", "copy", "--from", "session_01", "/srv/src.bin", "--to", "session_02", "/srv/dst.bin", "--expect-from-host", "src-01", "--expect-to-host", "10.0.0.2", "--overwrite", "--json"})
		if err != nil {
			t.Fatalf("解析失败: %v", err)
		}
		if o.action != "file.copy" || !o.json || o.transfer.FromSessionID != "session_01" || o.transfer.ToSessionID != "session_02" || o.transfer.SourcePath != "/srv/src.bin" || o.transfer.DestPath != "/srv/dst.bin" || o.transfer.ExpectFromHost != "src-01" || o.transfer.ExpectToHost != "10.0.0.2" || !o.transfer.Overwrite {
			t.Fatalf("请求字段错误: %+v", o.transfer)
		}
	})

	invalidCases := [][]string{
		{"file", "upload", "./a", "/srv/a"},                                                   // 缺少 --session
		{"--session", "session_01", "file", "upload", "./a", "relative/remote"},               // 远端非绝对路径
		{"--session", "session_01", "file", "upload", "./a", "/srv/dir/"},                     // 远端以 / 结尾
		{"--session", "session_01", "file", "upload", "./a", "/srv/../etc/passwd"},            // 远端包含 ..
		{"--session", "session_01", "file", "upload", "./a\x00b", "/srv/a"},                   // NUL 字节
		{"--session", "session_01", "file", "upload", "./a", "/srv/a\nb"},                     // 控制字符
		{"--session", "session_01", "file", "download", "/srv/a", "./dir/"},                   // 本地指向目录
		{"file", "copy", "--from", "session_01", "/a", "--to", "session_01", "/b"},            // 相同会话 ID
		{"--session", "session_01", "file", "copy", "--from", "s1", "/a", "--to", "s2", "/b"}, // copy 不接受 --session
		{"file", "copy", "--from", "s1", "rel", "--to", "s2", "/b"},                           // 源相对路径
		{"file", "copy", "--from", "s1", "/a", "--to", "s2", "rel"},                           // 目标相对路径
		{"file", "copy", "--from", "s1", "/a", "--to", "s2", "/b", "--expect-from-host", "bad host!"},
		{"--session", "s1", "--timeout", "10s", "file", "upload", "./a", "/srv/a"}, // 不接受 --timeout
		{"--session", "s1", "--async", "file", "upload", "./a", "/srv/a"},          // 不接受 --async
		{"--session", "s1", "file", "unknown", "./a", "/srv/a"},
	}
	for _, args := range invalidCases {
		var out, errOut bytes.Buffer
		code := run(args, &out, &errOut)
		if code != 2 {
			t.Errorf("非法参数 %v 退出码 = %d，期望 2；stderr=%q", args, code, errOut.String())
		}
	}
}

func TestFileTransferOutputAndExitCodes(t *testing.T) {
	origWD := cliGetwd
	origTransfer := cliTransferFile
	cliGetwd = func() (string, error) { return "/work", nil }
	t.Cleanup(func() {
		cliGetwd = origWD
		cliTransferFile = origTransfer
	})

	cases := []struct {
		name     string
		result   control.TransferResult
		wantCode int
	}{
		{
			name: "published and cleaned",
			result: control.TransferResult{
				RequestID:     "req-ok",
				Direction:     control.TransferUpload,
				Channel:       "zmodem",
				Relay:         "local_sz -> remote_rz",
				Phase:         "done",
				Success:       true,
				Source:        control.TransferEndpoint{Role: "local", Path: "/work/a.bin"},
				Target:        control.TransferEndpoint{Role: "remote_attach", SessionID: "session_01", Path: "/srv/a.bin"},
				FileBytes:     42,
				SourceSHA256:  strings.Repeat("1", 64),
				TargetSHA256:  strings.Repeat("1", 64),
				PublishStatus: control.PublishPublished,
				CleanupStatus: control.CleanupCleaned,
			},
			wantCode: 0,
		},
		{
			name: "published but cleanup failed returns nonzero and keeps credentials",
			result: control.TransferResult{
				RequestID:     "req-clean-fail",
				Direction:     control.TransferUpload,
				Channel:       "zmodem",
				Relay:         "local_sz -> remote_rz",
				Phase:         "cleaning",
				Success:       true,
				Source:        control.TransferEndpoint{Role: "local", Path: "/work/a.bin"},
				Target:        control.TransferEndpoint{Role: "remote_attach", SessionID: "session_01", Path: "/srv/a.bin"},
				FileBytes:     42,
				SourceSHA256:  strings.Repeat("2", 64),
				TargetSHA256:  strings.Repeat("2", 64),
				PublishStatus: control.PublishPublished,
				CleanupStatus: control.CleanupFailed,
				Cleanup: &control.TransferCleanup{
					Status:          control.CleanupFailed,
					Endpoint:        "remote_attach:session_01",
					TempPath:        "/srv/.wt-zmodem-abc",
					RequestID:       "req-clean-fail",
					Message:         "目录删除权限不足",
					SuggestedAction: "请仅核查并移除残留临时目录",
				},
			},
			wantCode: 1,
		},
		{
			name: "not published failure",
			result: control.TransferResult{
				RequestID:      "req-fail",
				Direction:      control.TransferUpload,
				Channel:        "zmodem",
				Relay:          "local_sz -> remote_rz",
				Phase:          "verifying",
				Success:        false,
				PublishStatus:  control.PublishNotPublished,
				CleanupStatus:  control.CleanupCleaned,
				FailedEndpoint: "target",
				Reason:         "checksum_mismatch",
				Message:        "目标临时文件 SHA-256 与源文件不一致",
			},
			wantCode: 1,
		},
		{
			name: "unknown publish outcome",
			result: control.TransferResult{
				RequestID:       "req-unk",
				Direction:       control.TransferUpload,
				Channel:         "zmodem",
				Relay:           "local_sz -> remote_rz",
				Phase:           "publishing",
				Success:         false,
				PublishStatus:   control.PublishUnknown,
				CleanupStatus:   control.CleanupUnknown,
				Reason:          "publish_receipt_lost",
				Message:         "未收到发布回执，结果未知",
				SuggestedAction: "请人工核对目标文件哈希，不要自动重试",
			},
			wantCode: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cliTransferFile = func(ctx context.Context, req control.TransferRequest, onEvent func(control.TransferEvent)) (control.TransferResult, error) {
				if onEvent != nil {
					src := tc.result.Source
					src.Permissions = "读取本地源文件"
					dst := tc.result.Target
					dst.Permissions = "目标目录可进入可写、创建 0700 临时目录并原子发布"
					onEvent(control.TransferEvent{
						Phase:     "plan",
						RequestID: tc.result.RequestID,
						Direction: req.Direction,
						Channel:   "zmodem",
						Relay:     "local_sz -> remote_rz",
						Source:    &src,
						Target:    &dst,
					})
					onEvent(control.TransferEvent{Phase: "transferring", TotalBytes: 42, TransferredBytes: 21})
				}
				return tc.result, nil
			}
			var out, errOut bytes.Buffer
			code := run([]string{"--session", "session_01", "file", "upload", "--json", "./a.bin", "/srv/a.bin"}, &out, &errOut)
			if code != tc.wantCode {
				t.Fatalf("JSON 退出码 = %d，期望 %d; stdout=%q stderr=%q", code, tc.wantCode, out.String(), errOut.String())
			}
			if !strings.Contains(errOut.String(), "传输计划") || !strings.Contains(errOut.String(), "源端权限") || !strings.Contains(errOut.String(), "目标权限") || !strings.Contains(errOut.String(), "21/42") {
				t.Fatalf("进度或权限未写入 stderr: %q", errOut.String())
			}
			// stdout 必须仅含单个 JSON 对象。
			dec := json.NewDecoder(&out)
			var got control.TransferResult
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("stdout JSON 解析失败: %v", err)
			}
			if dec.More() {
				t.Fatalf("stdout 含多余 JSON 内容")
			}
			if got.PublishStatus != tc.result.PublishStatus || got.CleanupStatus != tc.result.CleanupStatus || got.SourceSHA256 != tc.result.SourceSHA256 {
				t.Fatalf("JSON 字段不一致: got=%+v want=%+v", got, tc.result)
			}
			// 确认不包含凭据或原始内容泄漏。
			if strings.Contains(out.String()+errOut.String(), "password") || strings.Contains(out.String()+errOut.String(), "ZDLE") {
				t.Fatalf("输出不应含敏感或原始协议内容")
			}

			// 文本模式也应返回相同退出码。
			out.Reset()
			errOut.Reset()
			textCode := run([]string{"--session", "session_01", "file", "upload", "./a.bin", "/srv/a.bin"}, &out, &errOut)
			if textCode != tc.wantCode {
				t.Fatalf("文本模式退出码 = %d，期望 %d", textCode, tc.wantCode)
			}
			if tc.result.PublishStatus == control.PublishPublished && !strings.Contains(out.String(), tc.result.SourceSHA256) {
				t.Fatalf("已发布结果应保留摘要凭据: %q", out.String())
			}
		})
	}
}

func TestHelpMentionsFileTransfer(t *testing.T) {
	var out bytes.Buffer
	if !handleLocalOption([]string{"--help"}, &out) {
		t.Fatal("--help 未处理")
	}
	for _, want := range []string{"file upload", "file download", "file copy", "--expect-from-host", "--expect-to-host", "--overwrite"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("帮助输出缺少 %q", want)
		}
	}
}
