package sandbox

import (
	"strings"
	"testing"
	"time"
)

func TestM5InteractiveSandbox(t *testing.T) {
	s := Spec{Unit: "vps-agent-job-0123456789abcdef", User: "portico-p0-exec", Command: "cat", CWD: "/opt/work", IsolateFilesystem: true, NetworkMode: "blocked", Runtime: time.Minute, Interactive: true}
	a, err := BuildSystemdRunArgs(s)
	if err != nil {
		t.Fatal(err)
	}
	raw := strings.Join(a, " ")
	for _, v := range []string{"--pipe", "--wait", "Type=exec", "RuntimeMaxSec=60", "NoNewPrivileges=yes", "PrivateNetwork=yes", "TemporaryFileSystem=/:ro"} {
		if !strings.Contains(raw, v) {
			t.Fatal("missing", v)
		}
	}
	for _, v := range []string{"--no-block", "Type=oneshot", "RemainAfterExit=yes"} {
		if strings.Contains(raw, v) {
			t.Fatal("unsafe combination", v)
		}
	}
	s.Admin = true
	if _, err := BuildSystemdRunArgs(s); err == nil {
		t.Fatal("root session accepted")
	}
	s.Admin = false
	s.NetworkMode = "unrestricted"
	if _, err := BuildSystemdRunArgs(s); err == nil {
		t.Fatal("unrestricted session accepted")
	}
}
