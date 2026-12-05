package broker

import (
	"errors"
	"os/exec"
	"testing"
)

func TestKnownInactiveStatus(t *testing.T) {
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	exit4 := exec.Command("sh", "-c", "exit 4").Run()
	for _, tc := range []struct {
		status string
		err error
		want bool
	}{
		{"inactive", exit3, true},
		{"failed", exit3, true},
		{"activating", exit3, true},
		{"unknown", exit4, false},
		{"inactive", exit4, false},
		{"unexpected", exit3, false},
		{"inactive", errors.New("transport failure"), false},
		{"inactive", nil, false},
	} {
		if got := knownInactiveStatus(tc.status, tc.err); got != tc.want {
			t.Errorf("knownInactiveStatus(%q, %v) = %v, want %v", tc.status, tc.err, got, tc.want)
		}
	}
}
