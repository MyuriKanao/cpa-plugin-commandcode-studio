package main

import (
	"net/http"
	"strings"
	"testing"
)

const testSessionHeader = "CommandCode-Session-Id"

func TestProviderSessionHeaders(t *testing.T) {
	names := []string{
		"CommandCode-Session-Id", "X-Claude-Code-Session-Id", "session-id", "session_id",
		"x-session-affinity", "x-deepseek-harness-session-id", "agent-session-id",
		"x-client-session-id", "x-session-id",
	}
	p := newRuntime()
	host := &recordingHost{handle: func(r recordedReq) (int, string) {
		if r.headers.Get(testSessionHeader) == "" {
			return 400, `{"error":{"message":"Missing session ID","code":"session_id_required"}}`
		}
		return 200, `{}`
	}}
	s := p.newScope(host.call, "cb")
	defer s.close()
	for _, name := range names {
		for _, model := range []string{"deepseek/deepseek-v4.1-flash", "claude-sonnet-5-5"} {
			req := rpcRequest{
				StorageJSON: encodeJSON(map[string]any{"api_key": testKey, "plan": "Pro"}),
				Model:       model, SourceFormat: "openai",
				Headers: encodeJSON(map[string][]string{
					strings.ToLower(name): {"  client-thread  "},
					"Authorization":       {"Bearer downstream"}, "Cookie": {"private"},
				}),
				Payload: []byte(`{"session_id":"body-thread","messages":[{"role":"user","content":"hi"}]}`),
			}
			c, err := p.prepare(s, req, false)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := p.open(s, c)
			if err != nil {
				t.Fatalf("%s, %s: %v", model, name, err)
			}
			_ = resp.Body.Close()
			out := host.reqs[len(host.reqs)-1].headers
			if got := out.Values(testSessionHeader); len(got) != 1 || got[0] != "client-thread" {
				t.Errorf("%s, %s: session = %q", model, name, got)
			}
			if out.Get("Authorization") != "Bearer "+testKey || out.Get("Cookie") != "" {
				t.Fatal("client credentials forwarded to provider")
			}
		}
	}
}

func TestProviderSessionPriorityAndLimits(t *testing.T) {
	p := newRuntime()
	for _, tc := range []struct {
		first, want string
	}{
		{"preferred", "preferred"},
		{strings.Repeat("x", 256), strings.Repeat("x", 256)},
		{"  ", "second"},
		{strings.Repeat("x", 257), "second"},
		{"invalid\r\nOther: header", "second"},
		{"bad\x7f", "second"},
		{"会话", "second"},
	} {
		h := http.Header{}
		h.Set(testSessionHeader, tc.first)
		h.Set("X-Claude-Code-Session-Id", "second")
		h.Set("x-session-id", "last")
		_, out, _ := p.upstreamRequest(&execCall{headers: h, in: "openai", body: map[string]any{}}, false)
		if got := out.Get(testSessionHeader); got != tc.want {
			t.Errorf("first=%q: got %q, want %q", tc.first, got, tc.want)
		}
	}
}

func TestProviderSessionSurvivesTranslation(t *testing.T) {
	p := newRuntime()
	s := p.newScope(nil, "")
	defer s.close()
	const flash = "deepseek/deepseek-v4.1-flash"
	const claude = "claude-sonnet-5-5"
	for _, tc := range []struct {
		in, model, body, original, wantURL, wantID string
	}{
		{"openai", claude, `{"prompt_cache_key":"pi"}`, "", messagesURL, "pi"},
		{"openai", claude, `{"metadata":{"session_id":"thread"}}`, "", messagesURL, "thread"},
		{"claude", flash, `{"metadata":{"user_id":"{\"session_id\":\"claude\"}"}}`, "", chatURL, "claude"},
		{"claude", flash, `{"metadata":{"user_id":"user_abc_account_def_session_1234"}}`, "", chatURL, "1234"},
		{"claude", flash, `{"session_id":"from-body"}`, "", chatURL, "from-body"},
		{"openai", flash, `{"messages":[]}`, `{"input":"hi","prompt_cache_key":"responses"}`, chatURL, "responses"},
		{"openai", flash, `{"messages":[]}`, `{"conversation":{"id":"conv-id"}}`, chatURL, "conv-id"},
	} {
		req, err := parseRequest(encodeJSON(map[string]any{
			"SourceFormat": tc.in, "Format": tc.in, "Model": tc.model,
			"StorageJSON": encodeJSON(map[string]any{"api_key": testKey, "plan": "Pro"}),
			"Payload":     []byte(tc.body), "OriginalRequest": []byte(tc.original),
			"Metadata": map[string]any{"derived_session_id": "inferred"},
		}))
		if err != nil {
			t.Fatal(err)
		}
		c, err := p.prepare(s, req, true)
		if err != nil {
			t.Fatal(err)
		}
		url, h, _ := p.upstreamRequest(c, false)
		if url != tc.wantURL || h.Get(testSessionHeader) != tc.wantID || h.Get("Accept") != "text/event-stream" {
			t.Errorf("%s -> %s: session = %q, want %q", tc.in, url, h.Get(testSessionHeader), tc.wantID)
		}
	}
}

func TestProviderSessionFallback(t *testing.T) {
	p := newRuntime()
	s := p.newScope(nil, "")
	defer s.close()
	session := func(messages string, meta map[string]any) string {
		t.Helper()
		c, err := p.prepare(s, rpcRequest{
			StorageJSON:  encodeJSON(map[string]any{"api_key": testKey, "plan": "GOAT"}),
			SourceFormat: "openai", Model: "deepseek/deepseek-v4.1-flash", Metadata: meta,
			Payload: []byte(`{"messages":[` + messages + `]}`),
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		_, h, _ := p.upstreamRequest(c, false)
		_, retry, _ := p.upstreamRequest(c, true)
		id := h.Get(testSessionHeader)
		if id == "" || id == p.session || retry.Get(testSessionHeader) != id || strings.Contains(id, "hello") {
			t.Fatalf("invalid or unstable session %q", id)
		}
		return id
	}
	const first = `{"role":"user","content":"hello"}`
	const next = first + `,{"role":"assistant","content":"hi"},{"role":"user","content":"more"}`
	const other = `{"role":"user","content":"another"}`
	id := session(first, nil)
	if session(next, nil) != id || session(other, nil) == id || session("", nil) == session("", nil) {
		t.Fatal("conversation roots are not stable and isolated")
	}
	if session(first, map[string]any{"caller_scope": "one"}) == session(first, map[string]any{"caller_scope": "two"}) {
		t.Fatal("different downstream callers share a fallback session")
	}
	for _, key := range []string{"execution_session_id", "derived_session_id", "canonical_session_id"} {
		meta := map[string]any{key: "one"}
		if session(first, meta) != session(other, meta) || session(first, meta) == session(first, map[string]any{key: "two"}) {
			t.Errorf("did not respect CPA %s", key)
		}
	}
	for _, nonSession := range []string{"user:alex", "lcp:shared", "clientreq:req1", "msg:partial"} {
		if session(first, map[string]any{"canonical_session_id": nonSession}) != id {
			t.Errorf("used non-conversation identity %q", nonSession)
		}
	}
}

func TestProviderSessionDoesNotAffectGenerateOrModels(t *testing.T) {
	p := newRuntime()
	h := http.Header{}
	h.Set(testSessionHeader, "client-thread")
	c := &execCall{key: testKey, in: "openai", headers: h, body: map[string]any{}, via: viaGenerate}
	_, out, _ := p.upstreamRequest(c, false)
	if out.Get("x-session-id") != p.session || out.Get(testSessionHeader) != "" {
		t.Fatal("Go plan session changed")
	}
	if providerHeaders(testKey).Get(testSessionHeader) != "" {
		t.Fatal("model discovery should not open a conversation")
	}
}
