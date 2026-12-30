package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"softwares.drimotta.dev/code-reviewer/review"
	"softwares.drimotta.dev/llm-connector/meter"
)

type fakeBackend struct {
	name      string
	model     string
	localOnly bool
	res       review.Result
	err       error
	lastInv   review.Invocation
}

func (f *fakeBackend) Name() string    { return f.name }
func (f *fakeBackend) Model() string   { return f.model }
func (f *fakeBackend) LocalOnly() bool { return f.localOnly }
func (f *fakeBackend) Invoke(_ context.Context, inv review.Invocation) (review.Result, error) {
	f.lastInv = inv
	if f.err != nil {
		return review.Result{}, f.err
	}
	return f.res, nil
}

func validApproveJSON() string {
	return `{"verdict":"APPROVE","summary":"clean change","criteria":[{"id":"c1","description":"works","status":"PASS","evidence":"ok"}],"findings":[],"feedback":""}`
}

func sendRPC(t *testing.T, srv *Server, lines ...string) []map[string]any {
	t.Helper()
	input := strings.Join(lines, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	raw := strings.TrimSpace(out.String())
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\n")
	res := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		var obj map[string]any
		if err := json.Unmarshal([]byte(p), &obj); err != nil {
			t.Fatalf("invalid response JSON %q: %v", p, err)
		}
		res = append(res, obj)
	}
	return res
}

func TestInitializeNotificationAndToolsList(t *testing.T) {
	srv := NewServer(Options{})
	resps := sendRPC(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2 (notification must be silent): %+v", len(resps), resps)
	}

	initResult, ok := resps[0]["result"].(map[string]any)
	if !ok {
		t.Fatalf("initialize missing result: %+v", resps[0])
	}
	if initResult["protocolVersion"] != "2024-11-05" {
		t.Errorf("protocolVersion = %v, want 2024-11-05", initResult["protocolVersion"])
	}

	listResult, ok := resps[1]["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/list missing result: %+v", resps[1])
	}
	tools, ok := listResult["tools"].([]any)
	if !ok || len(tools) != 3 {
		t.Fatalf("tools = %v, want 3 tools", listResult["tools"])
	}
	names := make(map[string]bool)
	for _, item := range tools {
		tm := item.(map[string]any)
		names[tm["name"].(string)] = true
	}
	for _, want := range []string{"review_diff", "review_repo", "review_doctor"} {
		if !names[want] {
			t.Errorf("tools/list missing %q: %v", want, names)
		}
	}
}

func TestParseAndUnknownMethodErrors(t *testing.T) {
	srv := NewServer(Options{})
	resps := sendRPC(t, srv,
		`{not-valid-json`,
		`{"jsonrpc":"2.0","id":9,"method":"unknown/method"}`,
	)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2", len(resps))
	}

	parseErr := resps[0]["error"].(map[string]any)
	if int(parseErr["code"].(float64)) != -32700 {
		t.Errorf("parse error code = %v, want -32700", parseErr["code"])
	}
	methodErr := resps[1]["error"].(map[string]any)
	if int(methodErr["code"].(float64)) != -32601 {
		t.Errorf("unknown method code = %v, want -32601", methodErr["code"])
	}
}

func TestToolsCallReviewDiffLargePayloadAndCleanup(t *testing.T) {
	fb := &fakeBackend{
		name:      "ollama",
		model:     "qwen2.5-coder:7b",
		localOnly: true,
		res: review.Result{
			Content: validApproveJSON(),
			Usage:   meter.Usage{InputTokens: 100, OutputTokens: 20},
		},
	}
	cleaned := false
	srv := NewServer(Options{
		BackendFactory: func(context.Context, ProviderOptions) (review.Backend, func() error, error) {
			return fb, func() error {
				cleaned = true
				return nil
			}, nil
		},
	})

	// Exceed bufio.Scanner's default 64 KiB token limit.
	largePatch := "+ " + strings.Repeat("x", 90*1024) + "\n"
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "review_diff",
			"arguments": map[string]any{
				"patch": largePatch,
				"files": []string{"big.go"},
				"criteria": []map[string]any{
					{"id": "c1", "description": "works"},
				},
			},
		},
	}
	line, err := json.Marshal(reqObj)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	resps := sendRPC(t, srv, string(line))
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	result := resps[0]["result"].(map[string]any)
	if isErr, _ := result["isError"].(bool); isErr {
		t.Fatalf("unexpected tool error: %+v", result)
	}
	content := result["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)

	var verdict review.Verdict
	if err := json.Unmarshal([]byte(text), &verdict); err != nil {
		t.Fatalf("failed to decode verdict JSON %q: %v", text, err)
	}
	if verdict.Verdict != review.VerdictApprove {
		t.Errorf("Verdict = %q, want APPROVE", verdict.Verdict)
	}
	if verdict.Provider != "ollama" || verdict.Usage.TotalTokens != 120 {
		t.Errorf("unexpected verdict metadata: %+v", verdict)
	}
	if !cleaned {
		t.Errorf("expected backend cleanup function to be called")
	}
}

func TestToolsCallReviewRepoAndDoctor(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nvar V = 1\n"), 0o644); err != nil {
		t.Fatalf("write change: %v", err)
	}

	fb := &fakeBackend{
		name:  "local",
		model: "m",
		res:   review.Result{Content: validApproveJSON()},
	}
	srv := NewServer(Options{
		BackendFactory: func(context.Context, ProviderOptions) (review.Backend, func() error, error) {
			return fb, func() error { return nil }, nil
		},
		DoctorFunc: func(context.Context, ProviderOptions) (any, error) {
			return map[string]any{"provider": "local", "healthy": true}, nil
		},
	})

	repoReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "review_repo",
			"arguments": map[string]any{"repo": repo},
		},
	})
	doctorReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "review_doctor",
			"arguments": map[string]any{},
		},
	})

	resps := sendRPC(t, srv, string(repoReq), string(doctorReq))
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2", len(resps))
	}
	repoRes := resps[0]["result"].(map[string]any)
	if isErr, _ := repoRes["isError"].(bool); isErr {
		t.Fatalf("review_repo returned error: %+v", repoRes)
	}
	if !strings.Contains(fb.lastInv.UserPrompt, "var V = 1") {
		t.Errorf("expected collected diff in prompt, got:\n%s", fb.lastInv.UserPrompt)
	}

	docRes := resps[1]["result"].(map[string]any)
	docText := docRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(docText, `"healthy":true`) {
		t.Errorf("unexpected doctor output: %s", docText)
	}
}

func TestToolsCallErrorsReturnIsErrorTrue(t *testing.T) {
	srv := NewServer(Options{
		BackendFactory: func(context.Context, ProviderOptions) (review.Backend, func() error, error) {
			return nil, nil, errors.New("backend unavailable")
		},
	})

	resps := sendRPC(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"review_diff","arguments":{"patch":"+hi"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"review_repo","arguments":{"repo":"/nonexistent-git-dir-xyz"}}}`,
	)
	if len(resps) != 3 {
		t.Fatalf("got %d responses, want 3", len(resps))
	}
	for i, r := range resps {
		res := r["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); !isErr {
			t.Errorf("resp[%d]: expected isError=true, got %+v", i, res)
		}
	}
}

func TestToolsCallCannotEscalateAllowRemote(t *testing.T) {
	var seenAllowRemote bool
	fb := &fakeBackend{name: "local", res: review.Result{Content: validApproveJSON()}}
	srv := NewServer(Options{
		AllowRemote: false,
		BackendFactory: func(_ context.Context, opts ProviderOptions) (review.Backend, func() error, error) {
			seenAllowRemote = opts.AllowRemote
			return fb, func() error { return nil }, nil
		},
	})

	sendRPC(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"review_diff","arguments":{"patch":"+x","allow_remote":true}}}`,
	)
	if seenAllowRemote {
		t.Fatal("MCP tool arguments must not escalate AllowRemote above server configuration")
	}
}
