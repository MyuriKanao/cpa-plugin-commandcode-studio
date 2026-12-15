package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type recordedReq struct {
	method  string
	path    string
	headers http.Header
	body    []byte
}

// recordingHost records method, URL path, headers and body of every
// host.http.do_stream call made by the plugin.
type recordingHost struct {
	mu      sync.Mutex
	reqs    []recordedReq
	streams map[string]string
	handle  func(r recordedReq) (int, string)
}

func (r *recordingHost) call(method string, raw []byte) ([]byte, error) {
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	switch method {
	case "host.http.operation_open":
		return ok(map[string]any{"operation_id": "op"})
	case "host.http.do_stream":
		u, _ := url.Parse(str(in["url"]))
		var hdrs http.Header
		if hb, err := json.Marshal(in["headers"]); err == nil {
			hdrs = headerOf(hb)
		}
		var rawStruct struct {
			Body []byte `json:"body"`
		}
		_ = json.Unmarshal(raw, &rawStruct)
		rec := recordedReq{method: str(in["method"]), path: u.Path, headers: hdrs, body: rawStruct.Body}
		r.mu.Lock()
		r.reqs = append(r.reqs, rec)
		r.mu.Unlock()
		status, respBody := r.handle(rec)
		r.mu.Lock()
		if r.streams == nil {
			r.streams = map[string]string{}
		}
		id := "s" + strconv.Itoa(len(r.streams)+1)
		r.streams[id] = respBody
		r.mu.Unlock()
		return ok(map[string]any{"status_code": status, "headers": map[string][]string{"Content-Type": {"application/json"}}, "stream_id": id})
	case "host.http.stream_read":
		r.mu.Lock()
		body := r.streams[str(in["stream_id"])]
		r.streams[str(in["stream_id"])] = ""
		r.mu.Unlock()
		return ok(map[string]any{"payload": []byte(body), "done": true})
	case "host.http.cancel", "host.http.stream_close":
		return ok(map[string]any{})
	}
	return ok(map[string]any{})
}

func assertSupportedCLIHeaders(t *testing.T, h http.Header) {
	t.Helper()
	ver := h.Get("x-command-code-version")
	parts := strings.Split(ver, ".")
	if len(parts) != 3 {
		t.Fatalf("unexpected x-command-code-version %q", ver)
	}
	major, _ := strconv.Atoi(parts[0])
	minor, _ := strconv.Atoi(parts[1])
	if !(major > 1 || (major == 1 && minor >= 96)) {
		t.Fatalf("x-command-code-version %q must be >= 1.96.0", ver)
	}
	if got := h.Get("x-cli-surface"); got != "cli" {
		t.Fatalf("x-cli-surface = %q, want %q", got, "cli")
	}
	if got := h.Get("x-cli-environment"); got != "production" {
		t.Fatalf("x-cli-environment = %q, want %q", got, "production")
	}
	if got := h.Get("User-Agent"); got != "cli" {
		t.Fatalf("User-Agent = %q, want %q", got, "cli")
	}
}

func TestGoRequestsUseV1GenerateAndSupportedCLIVersion(t *testing.T) {
	finish := `{"type":"text-delta","text":"hi"}` + "\n" + `{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":3,"outputTokens":1}}` + "\n"
	rh := &recordingHost{
		handle: func(r recordedReq) (int, string) {
			if r.path == "/v1/generate" {
				return 200, finish
			}
			return 404, `{"error":"not found"}`
		},
	}
	p := newRuntime()
	s := p.newScope(rh.call, "cb")
	defer s.close()

	stored := map[string]any{"type": providerID, "api_key": testKey, "plan": "Go"}
	payload := encodeJSON(map[string]any{
		"model":    "deepseek/deepseek-v4.1-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	_, err := p.execute(s, rpcRequest{
		StorageJSON:  encodeJSON(stored),
		Model:        "deepseek/deepseek-v4.1-flash",
		SourceFormat: "openai",
		Format:       "openai",
		Payload:      payload,
	})
	if err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	var goReq *recordedReq
	for i := range rh.reqs {
		if strings.HasPrefix(rh.reqs[i].path, "/alpha/") {
			t.Fatalf("unexpected legacy /alpha/ request: %s", rh.reqs[i].path)
		}
		if rh.reqs[i].path == "/v1/generate" {
			goReq = &rh.reqs[i]
		}
	}
	if goReq == nil {
		t.Fatalf("expected request to /v1/generate, got %+v", rh.reqs)
	}
	assertSupportedCLIHeaders(t, goReq.headers)
}

func TestGoFallbackRetriesOnV1GenerateWithCLIHeaders(t *testing.T) {
	finish := `{"type":"text-delta","text":"ok"}` + "\n" + `{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":2,"outputTokens":1}}` + "\n"
	rh := &recordingHost{
		handle: func(r recordedReq) (int, string) {
			switch r.path {
			case "/provider/v1/chat/completions":
				return 403, `{"error":{"message":"Your Go plan doesn't include API access. Upgrade to Provider or higher"}}`
			case "/v1/generate":
				return 200, finish
			}
			return 500, `{"error":"unexpected"}`
		},
	}
	p := newRuntime()
	s := p.newScope(rh.call, "cb")
	defer s.close()

	stored := map[string]any{"type": providerID, "api_key": testKey, "plan": "Pro"}
	payload := encodeJSON(map[string]any{
		"model":    "deepseek/deepseek-v4.1-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if _, err := p.execute(s, rpcRequest{
		StorageJSON:  encodeJSON(stored),
		Model:        "deepseek/deepseek-v4.1-flash",
		SourceFormat: "openai",
		Format:       "openai",
		Payload:      payload,
	}); err != nil {
		t.Fatalf("execute fallback failed: %v", err)
	}
	if len(rh.reqs) != 2 || rh.reqs[0].path != "/provider/v1/chat/completions" || rh.reqs[1].path != "/v1/generate" {
		t.Fatalf("unexpected request sequence: %+v", rh.reqs)
	}
	assertSupportedCLIHeaders(t, rh.reqs[1].headers)
}

func TestAccountAndBillingUseV1Routes(t *testing.T) {
	rh := &recordingHost{
		handle: func(r recordedReq) (int, string) {
			switch r.path {
			case "/v1/whoami":
				return 200, `{"user":{"id":"u1","email":"a@b.c","userName":"alice"}}`
			case "/v1/billing/subscriptions":
				return 200, `{"data":{"planId":"individual-go","status":"active"}}`
			case "/v1/billing/credits":
				return 200, `{"credits":{"planId":"individual-go","monthlyCredits":8}}`
			case "/provider/v1/models":
				return 200, `{"data":[{"id":"deepseek/deepseek-v4.1-flash","context_length":1000000}]}`
			}
			return 404, `{"error":"unexpected path ` + r.path + `"}`
		},
	}
	p := newRuntime()
	s := p.newScope(rh.call, "cb")
	defer s.close()

	if _, err := s.whoami(testKey); err != nil {
		t.Fatalf("whoami failed: %v", err)
	}
	if _, err := s.whoamiOnce(testKey); err != nil {
		t.Fatalf("whoamiOnce failed: %v", err)
	}
	a := p.usage(s, testKey, nil)
	if a.Error != "" || a.Plan != "Go" {
		t.Fatalf("usage = %+v, want Go without error", a)
	}
	if _, plan, err := p.planModelsFor(s, map[string]any{"api_key": testKey}); err != nil || plan != "Go" {
		t.Fatalf("planModelsFor = (%q, %v), want Go", plan, err)
	}

	seen := map[string]bool{}
	for _, r := range rh.reqs {
		if strings.HasPrefix(r.path, "/alpha/") {
			t.Fatalf("legacy /alpha/ route still used: %s", r.path)
		}
		seen[r.path] = true
	}
	for _, want := range []string{"/v1/whoami", "/v1/billing/subscriptions", "/v1/billing/credits"} {
		if !seen[want] {
			t.Fatalf("expected request to %s, saw %v", want, seen)
		}
	}
	if strings.Contains(string(panelPage), "/alpha/generate") {
		t.Fatal("panel.html still mentions /alpha/generate")
	}
	if !strings.Contains(string(panelPage), "/v1/generate") {
		t.Fatal("panel.html should mention /v1/generate")
	}
}

func TestNoSurrogatePatterns(t *testing.T) {
	const guard = `^[^\uD800-\uDFFF]*$`
	pathSchema := func() map[string]any {
		return map[string]any{
			"type":      "string",
			"minLength": 1,
			"allOf": []any{
				map[string]any{"pattern": `^[^\x00]*$`},
				map[string]any{"pattern": guard},
				map[string]any{"pattern": `^(?:[\x5C\x2F]|[A-Za-z]:[\x5C\x2F])`},
			},
		}
	}
	rea := map[string]any{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type":    "object",
		"properties": map[string]any{
			"path":  pathSchema(),
			"paths": map[string]any{"type": "array", "items": map[string]any{"type": "string", "pattern": guard}},
			"mode":  map[string]any{"anyOf": []any{map[string]any{"type": "string", "enum": []any{"ro", "rw"}}, map[string]any{"type": "null"}}},
			"ref":   map[string]any{"$ref": "#/$defs/path"},
		},
		"required":             []any{"path"},
		"$defs":                map[string]any{"path": pathSchema()},
		"additionalProperties": false,
	}
	before := string(encodeJSON(rea))
	cleaned := noSurrogatePatterns(rea)
	if after := string(encodeJSON(rea)); after != before {
		t.Fatalf("noSurrogatePatterns mutated caller schema:\nbefore: %s\nafter:  %s", before, after)
	}
	cleanedJSON := string(encodeJSON(cleaned))
	if strings.Contains(cleanedJSON, `\uD800`) {
		t.Fatalf("surrogate pattern survived: %s", cleanedJSON)
	}
	if !strings.Contains(cleanedJSON, `\x00`) || !strings.Contains(cleanedJSON, "http://json-schema.org/draft-07/schema#") {
		t.Fatalf("other keywords were dropped: %s", cleanedJSON)
	}

	grep := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "description": "regex"},
			"glob":    map[string]any{"type": "string", "pattern": `^[^\0]*$`},
		},
		"required": []any{"pattern"},
	}
	grepOut := noSurrogatePatterns(grep)
	if !reflect.DeepEqual(grepOut, grep) {
		t.Fatalf("Grep schema changed: got %v, want %v", grepOut, grep)
	}

	for _, pat := range []string{
		guard,
		`^[^\u0000\uD800-\uDFFF]*$`,
		`[\ud83d][\ude00-\ude4f]`,
		`^[^\u{D800}-\u{DFFF}]*$`,
		`\x{DBFF}`,
		"a" + string([]byte{0xed, 0xa0, 0x80}) + "b",
	} {
		out := noSurrogatePatterns(map[string]any{"type": "string", "pattern": pat}).(map[string]any)
		if _, exists := out["pattern"]; exists {
			t.Errorf("pattern %q was not removed", pat)
		}
	}
	for _, pat := range []string{
		`^[a-z]+$`,
		`^[^\\uD800]*$`,
		`^[\uE000-\uF8FF]+$`,
		`\u{1F600}`,
		`^😀+$`,
		`\uD7FF`,
		`^[^\0]*$`,
	} {
		out := noSurrogatePatterns(map[string]any{"type": "string", "pattern": pat}).(map[string]any)
		if out["pattern"] != pat {
			t.Errorf("safe pattern %q was altered: %v", pat, out)
		}
	}
	data := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"x": map[string]any{
				"type":     "string",
				"enum":     []any{guard},
				"default":  guard,
				"examples": []any{map[string]any{"pattern": guard}},
			},
		},
	}
	if out := noSurrogatePatterns(data); !reflect.DeepEqual(out, data) {
		t.Fatalf("non-schema data was modified: %v", out)
	}

	p := newRuntime()
	tool := map[string]any{"type": "function", "function": map[string]any{"name": "close_binary", "description": "d", "parameters": rea}}
	chatReq := map[string]any{"model": "deepseek/deepseek-v4.1-flash", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": []any{tool}}
	for _, via := range []route{viaChat, viaGenerate} {
		_, _, payload := p.upstreamRequest(&execCall{key: testKey, model: "deepseek/deepseek-v4.1-flash", in: "openai", out: "openai", via: via, body: chatReq}, false)
		if strings.Contains(string(payload), `uD800`) {
			t.Fatalf("via=%d sent surrogate pattern upstream: %s", via, payload)
		}
	}
}

func TestGoogleSchemaBreaksVertexRefLoops(t *testing.T) {
	const zodJSONTool = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"request":{"type":"string"},"value":{"$ref":"#/$defs/__schema0"},"extra":{"$ref":"#/$defs/__schema1"}},"required":["request","value"],"additionalProperties":false,"$defs":{"__schema0":{"anyOf":[{"type":"string"},{"type":"number"},{"type":"boolean"},{"type":"null"},{"type":"array","items":{"$ref":"#/$defs/__schema0"}},{"type":"object","propertyNames":{"type":"string"},"additionalProperties":{"$ref":"#/$defs/__schema0"}}]},"__schema1":{"anyOf":[{"type":"string"},{"type":"number"},{"type":"boolean"},{"type":"null"},{"type":"array","items":{"$ref":"#/$defs/__schema1"}},{"type":"object","propertyNames":{"type":"string"},"additionalProperties":{"$ref":"#/$defs/__schema1"}}]}}}`

	given, err := jsonObject([]byte(zodJSONTool))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := jsonObject([]byte(zodJSONTool))
	delete(object(array(object(object(want["$defs"])["__schema0"])["anyOf"])[5]), "additionalProperties")
	delete(object(array(object(object(want["$defs"])["__schema1"])["anyOf"])[5]), "additionalProperties")

	before := string(encodeJSON(given))
	got := googleSchema(given)
	if string(encodeJSON(given)) != before {
		t.Fatal("googleSchema mutated caller schema")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("googleSchema(ZOD_JSON_TOOL) mismatch:\ngot:  %s\nwant: %s", encodeJSON(got), encodeJSON(want))
	}

	reqLoop := map[string]any{
		"type":       "object",
		"properties": map[string]any{"head": map[string]any{"$ref": "#/$defs/item"}},
		"$defs": map[string]any{
			"item": map[string]any{
				"type":       "object",
				"properties": map[string]any{"next": map[string]any{"$ref": "#/$defs/item"}},
				"required":   []any{"next"},
			},
		},
	}
	fixed := googleSchema(reqLoop).(map[string]any)
	item := object(object(fixed["$defs"])["item"])
	if _, hasReq := item["required"]; hasReq {
		t.Fatalf("expected required to be removed from loop: %v", item)
	}
	if str(object(object(item["properties"])["next"])["$ref"]) != "#/$defs/item" {
		t.Fatalf("expected $ref to be preserved: %v", item)
	}

	arrLoop := map[string]any{
		"type":       "object",
		"properties": map[string]any{"root": map[string]any{"$ref": "#/$defs/node"}},
		"$defs": map[string]any{
			"node": map[string]any{
				"type":     "array",
				"minItems": 1,
				"items":    map[string]any{"$ref": "#/$defs/node"},
			},
		},
	}
	arrFixed := googleSchema(arrLoop).(map[string]any)
	node := object(object(arrFixed["$defs"])["node"])
	if _, hasMin := node["minItems"]; hasMin {
		t.Fatalf("expected minItems to be removed from array loop: %v", node)
	}

	optionalLoop := map[string]any{
		"type":       "object",
		"properties": map[string]any{"head": map[string]any{"$ref": "#/$defs/item"}},
		"$defs": map[string]any{
			"item": map[string]any{
				"type":       "object",
				"properties": map[string]any{"next": map[string]any{"$ref": "#/$defs/item"}},
			},
		},
	}
	if out, changed := breakRefLoops(optionalLoop); changed || !reflect.DeepEqual(out, optionalLoop) {
		t.Fatalf("optional loop should stay untouched, changed=%v out=%v", changed, out)
	}

	p := newRuntime()
	tool := map[string]any{"type": "function", "function": map[string]any{"name": "req_env", "description": "d", "parameters": given}}
	for _, via := range []route{viaChat, viaGenerate} {
		_, _, gPayload := p.upstreamRequest(&execCall{
			key: testKey, model: "google/gemini-3.8-flash", in: "openai", out: "openai", via: via,
			body: map[string]any{"model": "google/gemini-3.8-flash", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": []any{tool}},
		}, false)
		if strings.Contains(string(gPayload), `"additionalProperties":{"$ref"`) {
			t.Fatalf("via=%d did not break ref loop for Gemini: %s", via, gPayload)
		}
		_, _, dsPayload := p.upstreamRequest(&execCall{
			key: testKey, model: "deepseek/deepseek-v4.1-flash", in: "openai", out: "openai", via: via,
			body: map[string]any{"model": "deepseek/deepseek-v4.1-flash", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": []any{tool}},
		}, false)
		if !strings.Contains(string(dsPayload), `"additionalProperties":{"$ref"`) {
			t.Fatalf("via=%d unexpectedly altered non-Google schema: %s", via, dsPayload)
		}
	}
}

func TestWithoutBillingLineAcrossRoutes(t *testing.T) {
	const (
		line1 = "x-anthropic-billing-header: cc_version=2.1.327.07e; cc_entrypoint=sdk-cli; cch=272b3; cc_turn_index=1;"
		line2 = "x-anthropic-billing-header: cc_version=2.1.327.07e; cc_entrypoint=sdk-cli; cch=5b041; cc_turn_index=2;"
	)
	eph := map[string]any{"type": "ephemeral"}
	makeMsgBody := func(line string) map[string]any {
		return map[string]any{
			"model":      "claude-sonnet-5-5",
			"max_tokens": 64000,
			"system": []any{
				map[string]any{"type": "text", "text": line},
				map[string]any{"type": "text", "text": "You are a Claude agent.", "cache_control": eph},
			},
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
	}

	p := newRuntime()
	_, _, m1 := p.upstreamRequest(&execCall{key: testKey, model: "claude-sonnet-5-5", in: "claude", out: "claude", via: viaMessages, body: makeMsgBody(line1)}, false)
	_, _, m2 := p.upstreamRequest(&execCall{key: testKey, model: "claude-sonnet-5-5", in: "claude", out: "claude", via: viaMessages, body: makeMsgBody(line2)}, false)
	if string(m1) != string(m2) {
		t.Fatalf("Anthropic Messages system differs across turns:\nturn1: %s\nturn2: %s", m1, m2)
	}
	if strings.Contains(string(m1), "x-anthropic-billing-header") {
		t.Fatalf("billing header leaked into Messages: %s", m1)
	}
	if !strings.Contains(string(m1), `"cache_control":{"type":"ephemeral"}`) {
		t.Fatalf("cache_control lost: %s", m1)
	}

	combined := withoutBillingLine(map[string]any{
		"system": []any{map[string]any{"type": "text", "text": line1 + "\nKeep it short.", "cache_control": eph}},
	})
	sysBlocks := array(combined["system"])
	if len(sysBlocks) != 1 || str(object(sysBlocks[0])["text"]) != "Keep it short." || object(sysBlocks[0])["cache_control"] == nil {
		t.Fatalf("unexpected combined system: %v", combined)
	}

	quoted := map[string]any{"system": "Explain this header:\n" + line1}
	if out := withoutBillingLine(quoted); str(out["system"]) != "Explain this header:\n"+line1 {
		t.Fatalf("quoted mention was stripped: %v", out)
	}

	chatIn := map[string]any{
		"model": "deepseek/deepseek-v4.1-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": line1 + "\nYou are a Claude agent."},
			map[string]any{"role": "developer", "content": []any{map[string]any{"type": "text", "text": line2}}},
			map[string]any{"role": "user", "content": "hi"},
		},
	}
	_, _, chatOut := p.upstreamRequest(&execCall{key: testKey, model: "deepseek/deepseek-v4.1-flash", in: "openai", out: "openai", via: viaChat, body: chatIn}, false)
	if strings.Contains(string(chatOut), "x-anthropic-billing-header") {
		t.Fatalf("billing header leaked into chat completions: %s", chatOut)
	}
	chatObj, _ := jsonObject(chatOut)
	if len(array(chatObj["messages"])) != 2 || str(object(array(chatObj["messages"])[0])["content"]) != "You are a Claude agent." {
		t.Fatalf("unexpected chat messages: %s", chatOut)
	}

	_, _, goClaudeOut := p.upstreamRequest(&execCall{key: testKey, model: "deepseek/deepseek-v4.1-flash", in: "claude", out: "claude", via: viaGenerate, body: makeMsgBody(line1)}, false)
	goObj, _ := jsonObject(goClaudeOut)
	if got := str(object(goObj["params"])["system"]); got != "You are a Claude agent." {
		t.Fatalf("Go /v1/generate system = %q, want %q", got, "You are a Claude agent.")
	}
}
