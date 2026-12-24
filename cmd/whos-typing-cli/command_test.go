// 验证追踪参数不会被当作待执行命令，状态输出保持机器可读。
package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"whos-typing/internal/control"
)

func TestCommandArgs(t *testing.T) {
	o, err := parseArgs([]string{"--session", "a", "--async", "--json", "--", "--help"})
	if err != nil || !o.async || !o.json || o.command != "--help" || o.session != "a" {
		t.Fatalf("%+v %v", o, err)
	}
	o, err = parseArgs([]string{"command", "wait", "id", "--json", "--timeout", "250ms"})
	if err != nil || !o.json || o.action != "command.wait" || o.commandID != "id" || o.timeout != 250*time.Millisecond {
		t.Fatalf("%+v %v", o, err)
	}
	for _, args := range [][]string{{"command", "wait"}, {"command", "status", "id", "--timeout", "1s"}, {"command", "wait", "id", "--session", "a"}, {"command", "wait", "id", "--timeout", "0s"}, {"--async", "--timeout", "1s", "pwd"}, {"--async", "session", "read"}, {"--async", "--async", "pwd"}, {"command", "status", "id", "--json", "--json"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("未拒绝 %v", args)
		}
	}
}

func TestCommandOutput(t *testing.T) {
	var out bytes.Buffer
	exit := 7
	info := control.CommandInfo{SessionID: "a", CommandID: "id", State: "completed", ExitCode: &exit}
	code, err := printCommand(&out, options{action: "command.wait", json: true}, info)
	var data map[string]any
	if code != 7 || err != nil || json.Unmarshal(out.Bytes(), &data) != nil || data["exit_code"] != float64(7) || data["wait_timeout"] != false || len(data) != 6 {
		t.Fatalf("%d %s %v", code, out.String(), err)
	}
	out.Reset()
	code, err = printCommand(&out, options{action: "command.status"}, info)
	if code != 0 || err != nil || !strings.Contains(out.String(), "state=completed") || !strings.Contains(out.String(), "exit_code=7") {
		t.Fatalf("%d %s %v", code, out.String(), err)
	}
}

func TestCommandOptionOrder(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		timeout time.Duration
		json    bool
	}{
		{[]string{"status", "--json", "id"}, 0, true},
		{[]string{"wait", "--timeout", "5s", "id"}, 5 * time.Second, false},
		{[]string{"wait", "--json", "id", "--timeout", "5s"}, 5 * time.Second, true},
		{[]string{"wait", "--timeout", "5s", "--json", "id"}, 5 * time.Second, true},
	} {
		o, err := parseArgs(append([]string{"command"}, tc.args...))
		if err != nil || o.action != "command."+tc.args[0] || o.commandID != "id" || o.timeout != tc.timeout || o.json != tc.json {
			t.Errorf("%v: %+v %v", tc.args, o, err)
		}
	}
	for _, args := range [][]string{
		{"wait", "--json"}, {"wait", "--timeout", "1s", "id", "--timeout", "2s"},
		{"status", "--json", "id", "--json"}, {"status", "--timeout", "1s", "id"},
		{"wait", "--session", "a", "id"}, {"wait", "--async", "id"}, {"status", "id", "extra"},
		{"wait", "--json", "--unknown", "id"}, {"status", "", "id"},
	} {
		if _, err := parseArgs(append([]string{"command"}, args...)); err == nil {
			t.Errorf("未拒绝 %v", args)
		}
	}
}
