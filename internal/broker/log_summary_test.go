package broker

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/policy"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/wire"
	"strings"
	"testing"
)

func TestOperationalLogSummaryNoRawContent(t *testing.T) {
	got := summarizeOperationalLogs("ERROR token=synthetic-secret\nWARN password=secret2\ninfo user@fake.invalid\n")
	if got.Lines != 3 || got.Error != 1 || got.Warn != 1 || got.Other != 1 {
		t.Fatalf("bad counters: %+v", got)
	}
	raw, _ := json.Marshal(got)
	for _, secret := range []string{"synthetic-secret", "secret2", "fake.invalid", "token", "password"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("raw content escaped")
		}
	}
	if got := summarizeOperationalLogs(strings.Repeat("ERROR synthetic\n", 60)); got.Lines != 30 || got.Error != 30 {
		t.Fatal("unbounded result")
	}
}

type summaryDocker struct {
	DockerManager
	calls int
	fail  bool
}

func (d *summaryDocker) Logs(_ context.Context, _ string, lines int) (string, error) {
	d.calls++
	if lines != 30 {
		return "", errors.New("unexpected limit")
	}
	if d.fail {
		return "", errors.New("synthetic-sensitive-error")
	}
	return "ERROR token=synthetic-secret\nWARN password=synthetic-password", nil
}
func TestM5BrokerLogSummaryPolicy(t *testing.T) {
	b, _, _, _ := testBroker(t)
	d := &summaryDocker{}
	b.Docker = d
	b.Policy.Docker = policy.ResourcePolicy{Inspect: []string{"n8n"}, Actions: []string{"log_summary"}}
	ctx := context.Background()
	call := func(tool, resource string) wire.Response {
		return b.Handle(ctx, wire.Request{ID: tool + resource, Subject: "qa", Tool: tool, Resource: resource})
	}
	if r := call("docker.logs", "n8n"); r.OK || d.calls != 0 {
		t.Fatal("raw logs allowed")
	}
	if r := call("docker.log_summary", "other"); r.OK || d.calls != 0 {
		t.Fatal("foreign resource allowed")
	}
	r := call("docker.log_summary", "n8n")
	if !r.OK || d.calls != 1 || strings.Contains(string(r.Result), "synthetic") || !strings.Contains(string(r.Result), `"error":1`) {
		t.Fatalf("bad summary: %+v", r)
	}
	d.fail = true
	r = call("docker.log_summary", "n8n")
	raw, _ := json.Marshal(r)
	if r.OK || strings.Contains(string(raw), "synthetic-sensitive-error") {
		t.Fatal("raw error escaped")
	}
}
