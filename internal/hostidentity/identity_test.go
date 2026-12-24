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
	business := `printf x >> "$WT_COUNT"; printf "user's output"; exit 7`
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
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "SHELL=/bin/sh", "WT_COUNT=" + counter}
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

func TestGuardedCommandPortableLoginShells(t *testing.T) {
	dir := t.TempDir()
	systemBase64, err := exec.LookPath("base64")
	if err != nil {
		t.Fatal(err)
	}
	// 只接受 BSD 解码选项，验证切换选项时会重新提供完整输入。
	decoder := "#!/bin/sh\n[ \"$1\" = -D ] || exit 1\nexec \"$WT_BASE64\" --decode\n"
	if err := os.WriteFile(filepath.Join(dir, "base64"), []byte(decoder), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hostname"), []byte("#!/bin/sh\nprintf fixture.example\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const command = `printf "%s" "user's 'quoted' output"; exit 7`
	for _, tc := range []struct {
		shell string
		flags []string
	}{
		{"sh", nil},
		{"bash", []string{"--noprofile", "--norc"}},
		{"zsh", []string{"-f"}},
		{"fish", []string{"--no-config"}},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			shell, err := exec.LookPath(tc.shell)
			if err != nil {
				t.Skipf("系统未安装 %s", tc.shell)
			}
			for _, expect := range []string{"fixture", "wrong.invalid"} {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				args := append(tc.flags, "-c", GuardedCommand(expect, command))
				cmd := exec.CommandContext(ctx, shell, args...)
				cmd.WaitDelay = time.Second
				cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir, "SHELL=" + shell, "WT_BASE64=" + systemBase64}
				out, err := cmd.CombinedOutput()
				cancel()
				if expect == "fixture" {
					if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 7 || string(out) != "user's 'quoted' output" {
						t.Fatalf("%s: %q %v", expect, out, err)
					}
				} else if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 125 || !strings.Contains(string(out), expect) || strings.Contains(string(out), "quoted") {
					t.Fatalf("%s: %q %v", expect, out, err)
				}
			}
		})
	}
}
