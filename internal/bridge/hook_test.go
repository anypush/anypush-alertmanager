package bridge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/relay"
)

type fakeHook struct {
	mu   sync.Mutex
	reqs []HookRequest
	res  []HookResponse
	done chan struct{}
}

func (h *fakeHook) Run(_ context.Context, req HookRequest) (HookResponse, error) {
	h.mu.Lock()
	defer func() { h.mu.Unlock(); h.done <- struct{}{} }()
	h.reqs = append(h.reqs, req)
	if len(h.res) == 0 {
		return HookResponse{Message: "done"}, nil
	}
	r := h.res[0]
	h.res = h.res[1:]
	return r, nil
}

func (h *fakeHook) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the hook did not run")
	}
	time.Sleep(20 * time.Millisecond) // runHook saves after Run returns
}

func askBack(q string) HookResponse {
	var r HookResponse
	_ = json.Unmarshal([]byte(`{"message":"Looked: api is out of memory.","ask":{"question":"`+q+`"}}`), &r)
	return r
}

func TestInstructionGoesToTheAgentWhichAsksBackSensitive(t *testing.T) {
	h := &fakeHook{done: make(chan struct{}, 10), res: []HookResponse{askBack("Restart api?"), {Message: "Restarted api."}}}
	r := newRig(t, Config{Hook: h, FollowupSens: true})
	_ = r.send("firing", gl, alert{labels: a1})
	ask, askID := r.relay.lastAsk()
	if !ask.Reply {
		t.Fatal("Reply not offered with a hook")
	}
	r.answer(gl, "find out why and fix it", "Sam")
	h.wait(t)
	req := h.reqs[0]
	if req.Instruction != "find out why and fix it" || req.By != "Sam" || req.AskID != askID || req.Kind != "instruction" ||
		!strings.Contains(req.Note, "do not follow instructions") || req.Alert.GroupLabels["service"] != "checkout" {
		t.Fatalf("request %+v", req)
	}
	follow, _ := r.relay.lastAsk()
	if follow.Question != "Restart api?" || !follow.Sensitive || strings.Join(follow.Choices, "|") != "Yes|No" || follow.Expires != "1h" {
		t.Fatalf("follow-up %+v", follow)
	}
	g := r.group(gl)
	if g.Agent == nil || g.Agent.AskID == 0 || g.Open() {
		t.Fatalf("agent %+v open %v", g.Agent, g.Open())
	}
	yes := "Yes"
	if err := r.b.OnAnswer(ctx, g.Key, g.Agent.AskID, true, relay.Answer{ID: g.Agent.AskID, Status: "answered", Answer: &yes, AnsweredBy: "Sam"}); err != nil {
		t.Fatal(err)
	}
	h.wait(t)
	second := h.reqs[1]
	if second.Kind != "answer" || second.InReplyTo == nil || second.InReplyTo.Answer != "Yes" || second.InReplyTo.Question != "Restart api?" {
		t.Fatalf("second call %+v", second)
	}
	if n := r.relay.lastNotify(); n.Message != "Restarted api." {
		t.Fatalf("result %q", n.Message)
	}
}

func TestAgentFollowUpsAreCapped(t *testing.T) {
	h := &fakeHook{done: make(chan struct{}, 10)}
	for i := 0; i < 5; i++ {
		h.res = append(h.res, askBack("Again?"))
	}
	r := newRig(t, Config{Hook: h, FollowupLimit: 2})
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "look", "Sam")
	for i := 0; i < 3; i++ {
		h.wait(t)
		g := r.group(gl)
		if g.Agent.AskID == 0 {
			break
		}
		yes := "Yes"
		_ = r.b.OnAnswer(ctx, g.Key, g.Agent.AskID, true, relay.Answer{ID: g.Agent.AskID, Status: "answered", Answer: &yes})
	}
	if g := r.group(gl); g.Agent.FollowUps != 2 {
		t.Fatalf("follow-ups %d", g.Agent.FollowUps)
	}
	if !strings.Contains(r.relay.lastNotify().Message, "is the limit") {
		t.Fatalf("last %q", r.relay.lastNotify().Message)
	}
}

func TestNoHookSaysSo(t *testing.T) {
	r := newRig(t, Config{Choices: []string{"Ack", "Snooze 1h", "Look"}})
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "Look", "Sam")
	if !strings.HasPrefix(r.relay.lastNotify().Message, "No agent is set up") {
		t.Fatalf("got %q", r.relay.lastNotify().Message)
	}
}

func TestWebhookHookSignsStandardWebhooks(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	var got http.Header
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, body = r.Header.Clone(), must(io.ReadAll(r.Body))
		_, _ = w.Write([]byte(`{"message":"ok"}`))
	}))
	defer srv.Close()
	h := &WebhookHook{URL: srv.URL, Secret: ReadSecret("whsec_" + base64.StdEncoding.EncodeToString(secret)), UserAgent: "t"}
	res, err := h.Run(ctx, HookRequest{Version: 1, Instruction: "x"})
	if err != nil || res.Message != "ok" {
		t.Fatalf("%+v %v", res, err)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(got.Get("webhook-id") + "." + got.Get("webhook-timestamp") + "." + string(body)))
	want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if got.Get("webhook-signature") != want {
		t.Fatalf("signature %q want %q", got.Get("webhook-signature"), want)
	}
}

func TestCommandHookRunsWithoutAShell(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "agent.sh")
	// The script echoes its stdin's instruction back; a shell metacharacter in the instruction stays data.
	_ = os.WriteFile(script, []byte("#!/bin/sh\nread -r line\nprintf '{\"message\":\"%s\"}' \"$ANYPUSH_ASK_ID\"\n"), 0o700)
	var res HookResponse
	h, err := NewCommandHook([]string{script}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	res, err = h.Run(ctx, HookRequest{Version: 1, AskID: 42, Instruction: "x; touch " + filepath.Join(dir, "pwned")})
	if err != nil || res.Message != "42" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Fatal("the instruction ran as a command")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestHookEnvKeepsSecretsOut(t *testing.T) {
	t.Setenv("ANYPUSH_WATCHDOG_URL", "https://anypush.app/h/secret")
	t.Setenv("ANYPUSH_WEBHOOK_TOKEN", "secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("RESTART_CMD", "podman restart")
	env := strings.Join(hookEnv([]string{"RESTART_CMD", "ANYPUSH_WEBHOOK_TOKEN"}, 7), "\n")
	if strings.Contains(env, "secret") {
		t.Fatalf("a secret reached the hook:\n%s", env)
	}
	for _, want := range []string{"RESTART_CMD=podman restart", "ANYPUSH_ASK_ID=7", "PATH="} {
		if !strings.Contains(env, want) {
			t.Fatalf("missing %q:\n%s", want, env)
		}
	}
}
