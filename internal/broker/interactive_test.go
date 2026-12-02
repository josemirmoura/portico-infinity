package broker

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/jobs"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/state"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/wire"
	"testing"
	"time"
)

type m5InputRunner struct {
	jobs.Runner
	calls int
	fail  bool
}

func (r *m5InputRunner) Input(_ context.Context, _ jobs.Job, data string) (int, error) {
	r.calls++
	if r.fail {
		return 1, errors.New("uncertain")
	}
	return len(data), nil
}
func TestM5InteractiveInputAuthorityAndReplay(t *testing.T) {
	b, _, store, root := testBroker(t)
	b.Policy.Shell.Enabled = true
	b.Policy.Shell.InteractiveEnabled = true
	b.Policy.Shell.CWDRoots = []string{root}
	b.Policy.Network.Mode = "blocked"
	r := &m5InputRunner{}
	b.Jobs = &jobs.Manager{State: store, Runner: r}
	ctx := context.Background()
	id := "vps-agent-job-0123456789abcdef"
	if err := store.CreateJob(ctx, state.JobRecord{ID: id, UnitName: id, Subject: "alice", Tool: "job.start", Resource: root, State: "running", Deadline: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	call := func(subject, inv, data string) wire.Response {
		raw, _ := json.Marshal(map[string]string{"data": data})
		return b.Handle(ctx, wire.Request{ID: inv, InvocationID: inv, Subject: subject, Tool: "job.input", Resource: id, Args: raw})
	}
	if call("bob", "other", "a").OK || r.calls != 0 {
		t.Fatal("foreign owner accepted")
	}
	b.Policy.Shell.InteractiveEnabled = false
	if call("alice", "off", "a").OK || r.calls != 0 {
		t.Fatal("disabled input accepted")
	}
	b.Policy.Shell.InteractiveEnabled = true
	if !call("alice", "one", "a").OK || r.calls != 1 {
		t.Fatal("input not accepted")
	}
	if !call("alice", "one", "a").OK || r.calls != 1 {
		t.Fatal("input replayed")
	}
	if call("alice", "one", "b").OK || r.calls != 1 {
		t.Fatal("invocation conflict accepted")
	}
	r.fail = true
	if call("alice", "partial", "abc").OK || r.calls != 2 {
		t.Fatal("partial delivery reported successful")
	}
	if call("alice", "partial", "abc").OK || r.calls != 2 {
		t.Fatal("uncertain delivery replayed")
	}
}
