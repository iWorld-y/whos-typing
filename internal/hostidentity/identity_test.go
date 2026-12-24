package hostidentity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIdentityMatching(t *testing.T) {
	i := Observe("managed_ssh", "Example.Work", "192.0.2.4 192.0.2.4 2001:db8::1 :: 224.0.0.1 bad", "bad\x1buser", "/work")
	if len(i.IPs) != 2 || i.User != "" || i.CWD != "/work" {
		t.Fatal(i)
	}
	for _, expect := range []string{"eXamPlE.wOrK", "EXAMPLE", "192.0.2.4", "2001:0db8:0:0:0:0:0:1"} {
		if err := i.Check(expect); err != nil {
			t.Error(err)
		}
	}
	for _, expect := range []string{"exam", "example.other", "192.0.2.40", "192.0.2", "bad\nname", "fe80::1%en0"} {
		if err := i.Check(expect); err == nil {
			t.Errorf("误接受 %q", expect)
		}
	}
}

func TestGuardedCommandRunsOnlyOnMatch(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"hostname": "echo fixture.example",
		"ip":       "printf '1: lo inet 127.0.0.1/8\n1: lo inet6 2001:db8::1/64\n'",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+content+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	counter := filepath.Join(dir, "count")
	business := "printf x >> " + quote(counter) + "; printf \"user's output\"; exit 7"
	for _, tc := range []struct {
		expect string
		want   int
	}{
		{"fixture.other", 125}, {"2001:db8::10", 125},
		{"FIXTURE.EXAMPLE", 7}, {"fixture", 7}, {"127.0.0.1", 7}, {"2001:0db8:0:0::1", 7},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", GuardedCommand(tc.expect, business))
		cmd.WaitDelay = time.Second
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "SHELL=/bin/sh"}
		out, err := cmd.CombinedOutput()
		cancel()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.want {
			t.Fatalf("%s: %s %v", tc.expect, out, err)
		}
		if tc.want == 125 {
			if _, err := os.Stat(counter); !os.IsNotExist(err) || !strings.Contains(string(out), tc.expect) {
				t.Fatalf("拒绝之后计数文件或错误信息异常: %v %q", err, out)
			}
		} else if string(out) != "user's output" {
			t.Fatalf("输出改变: %q", out)
		}
	}
	if data, err := os.ReadFile(counter); err != nil || string(data) != "xxxx" {
		t.Fatalf("执行次数错误: %q %v", data, err)
	}
}
