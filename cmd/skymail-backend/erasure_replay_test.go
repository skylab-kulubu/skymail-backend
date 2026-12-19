package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
)

const replayRequest = "0193a1b2-0000-7000-8000-100000000001"
const replaySubject = "5f7c2a8e-0000-4000-8000-000000000001"
const replayLine = `{"request_id":"` + replayRequest + `","subject_id":"` + replaySubject + `"}`

type replayStub struct{ calls int }

func (s *replayStub) Erase(ctx context.Context, c erasure.Command) (erasure.Receipt, error) {
	s.calls++
	if c.Subject != replaySubject || c.RequestID.String() != replayRequest || c.Deadline.IsZero() || ctx.Err() != nil {
		return erasure.Receipt{}, errors.New("wrong command")
	}
	if s.calls == 3 {
		return erasure.Receipt{}, erasure.ErrInProgress
	}
	if s.calls == 4 {
		return erasure.Receipt{}, errors.New("private@example.invalid " + replaySubject)
	}
	m := map[string]int64{}
	for _, key := range erasure.CountKeys {
		m[key] = 0
	}
	if s.calls == 5 {
		m["private@example.invalid"] = 1
	}
	return erasure.Receipt{RequestID: c.RequestID, CompletedAt: time.Now(), Counts: m}, nil
}

func TestErasureReplay(t *testing.T) {
	s := &replayStub{}
	raw := replayLine[:len(replayLine)-1]
	in := strings.Join([]string{
		replayLine, raw + `,"emails":[]}`, raw + `,"emails":["private@example.invalid"]}`,
		raw + `,"emails":null}`, raw + `,"subject_id":"bad"}`, replayLine + ` {}`,
		replayLine, replayLine, replayLine,
		strings.Replace(replayLine, "subject_id", "sub", 1), strings.ToUpper(replayLine),
		strings.Repeat("x", 65537), replayLine,
	}, "\n")
	var out, diag bytes.Buffer
	if replayLines(context.Background(), s, 30*time.Second, strings.NewReader(in), &out, &diag) != 1 || s.calls != 6 {
		t.Fatal("wrong exit or replay count")
	}
	for _, private := range []string{"private@", replaySubject, replayRequest, "subject_id", "emails"} {
		if strings.Contains(out.String()+diag.String(), private) {
			t.Fatal("replay echoed the input")
		}
	}
	if strings.Count(out.String(), "\n") != 3 || strings.Count(diag.String(), "\n") != 10 {
		t.Fatal("expected one result per line")
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var result struct {
			Status string           `json:"status"`
			Counts map[string]int64 `json:"counts"`
		}
		if err := json.Unmarshal([]byte(line), &result); err != nil || result.Status != "completed" || len(result.Counts) != 14 {
			t.Fatal("missing counts")
		}
	}
	for _, want := range []string{`"line":3,"status":"invalid_command"`, `"line":7,"status":"in_progress"`, `"line":8,"status":"store_unavailable"`, `"line":12,"status":"invalid_command"`} {
		if !strings.Contains(diag.String(), want) {
			t.Fatal("unexpected replay diagnosis")
		}
	}
	if replayLines(context.Background(), &replayStub{}, 30*time.Second, strings.NewReader(replayLine), &out, &diag) != 0 {
		t.Fatal("valid final line without newline")
	}
	if runErasureReplay([]string{"private@example.invalid"}, func(string) string { t.Fatal("read configuration on bad arguments"); return "" }, nil, &out, &diag) != 2 || strings.Contains(diag.String(), "private@") {
		t.Fatal("arguments must be rejected without echo")
	}
}

func TestErasureReplayStdin(t *testing.T) {
	device, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	pipe, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*os.File{nil, device, writer} {
		var out, diag bytes.Buffer
		exit := runErasureReplay(nil, func(string) string {
			t.Fatal("configuration read before stdin validation")
			return ""
		}, f, &out, &diag)
		if exit != 2 || out.Len() != 0 || diag.String() != "erasure-replay: expected piped input\n" {
			t.Fatal("invalid input must stop with a fixed, private diagnostic")
		}
	}
	var out, diag bytes.Buffer
	read := false
	exit := runErasureReplay(nil, func(string) string { read = true; return "" }, pipe, &out, &diag)
	if exit != 2 || !read || out.Len() != 0 || diag.String() != "erasure-replay: invalid configuration\n" {
		t.Fatal("a pipe must reach configuration validation")
	}
}
