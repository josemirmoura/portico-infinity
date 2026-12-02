package jobs

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestM5PrivateSessionInputOutput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	s := &interactiveSession{input: w, deadline: time.Now().Add(time.Minute)}
	n, err := s.send(context.Background(), "hello\n")
	if err != nil || n != 6 {
		t.Fatalf("send: %v %d", err, n)
	}
	buf := make([]byte, n)
	if _, err = io.ReadFull(r, buf); err != nil || string(buf) != "hello\n" {
		t.Fatal("input lost", err)
	}
	if _, err = s.send(context.Background(), strings.Repeat("a", 4097)); err == nil {
		t.Fatal("oversized accepted")
	}
	s.Write([]byte(strings.Repeat("x", sessionOutputLimit+1)))
	s.Write([]byte("end"))
	if len(s.output) != sessionOutputLimit || !strings.HasSuffix(string(s.output), "end") {
		t.Fatal("unbounded output")
	}
	s.deadline = time.Now().Add(-time.Second)
	if _, err = s.send(context.Background(), "denied"); err == nil {
		t.Fatal("expired input accepted")
	}
}
