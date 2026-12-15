package main

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// The Go plan has no provider API: its chats go to /v1/generate as the
// Command Code CLI sends them, and come back as NDJSON events.

const (
	generateURL = apiBase + "/v1/generate"
	// goWorkingDir is the working directory the CLI would report: CPA runs
	// as root in its container, with no project behind a request.
	goWorkingDir = "/root"
	cutShortNote = "(The reply was cut short: Command Code closed the stream before it finished. Ask again to go on.)"
)

var finishOf = map[string]string{"tool-calls": "tool_calls", "length": "length", "content-filter": "content_filter"}

func imagePart(part map[string]any) map[string]any {
	u := imageURLOf(part)
	if u == "" {
		return nil
	}
	out := map[string]any{"type": "image", "image": u}
	if mime, _, ok := dataURL(u); ok {
		out["mimeType"] = mime
	}
	return out
}

func isJSONNumber(v any) bool {
	switch v.(type) {
	case json.Number, float64, float32, int, int64:
		return true
	}
	return false
}

// generateBody is the CLI's /v1/generate request for a chat completion
// request (index.mjs generateBody).
func generateBody(chat map[string]any, model string, now time.Time) map[string]any {
	var system []string
	messages := []any{}
	names := map[string]string{}
	var results []any
	flush := func() {
		if len(results) > 0 {
			messages = append(messages, map[string]any{"role": "tool", "content": results})
		}
		results = nil
	}
	for _, mv := range array(chat["messages"]) {
		m := object(mv)
		if m == nil {
			continue
		}
		role := str(m["role"])
		switch role {
		case "system", "developer":
			system = append(system, textOf(m["content"]))
			continue
		case "tool":
			id := str(m["tool_call_id"])
			name := names[id]
			if name == "" {
				name = "unknown"
			}
			results = append(results, map[string]any{
				"type": "tool-result", "toolCallId": id, "toolName": name,
				"output": map[string]any{"type": "text", "value": textOf(m["content"])},
			})
			continue
		}
		flush()
		if role == "assistant" {
			parts := []any{}
			thought := m["reasoning_content"]
			if thought == nil {
				thought = m["reasoning"]
			}
			if t, ok := thought.(string); ok && t != "" {
				parts = append(parts, map[string]any{"type": "reasoning", "text": t})
			}
			if t := textOf(m["content"]); t != "" {
				parts = append(parts, map[string]any{"type": "text", "text": t})
			}
			for _, cv := range array(m["tool_calls"]) {
				c := object(cv)
				fn := object(c["function"])
				id := str(c["id"])
				names[id] = str(fn["name"])
				parts = append(parts, map[string]any{"type": "tool-call", "toolCallId": id, "toolName": str(fn["name"]), "input": parseArgs(fn["arguments"])})
			}
			if len(parts) > 0 {
				messages = append(messages, map[string]any{"role": "assistant", "content": parts})
			}
			continue
		}
		parts := []any{}
		if s, ok := m["content"].(string); ok {
			if s != "" {
				parts = append(parts, map[string]any{"type": "text", "text": s})
			}
		} else {
			for _, pv := range array(m["content"]) {
				part := object(pv)
				switch str(part["type"]) {
				case "text", "input_text":
					if t := str(part["text"]); t != "" {
						parts = append(parts, map[string]any{"type": "text", "text": t})
					}
				case "image_url", "input_image":
					if im := imagePart(part); im != nil {
						parts = append(parts, im)
					}
				}
			}
		}
		if len(parts) > 0 {
			messages = append(messages, map[string]any{"role": "user", "content": parts})
		}
	}
	flush()

	google := isGoogle(model)
	tools := []any{}
	for _, tv := range array(chat["tools"]) {
		t := object(tv)
		fn := object(t["function"])
		if str(t["type"]) != "function" || str(fn["name"]) == "" {
			continue
		}
		var schema any = fn["parameters"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		if google {
			schema = googleSchema(schema)
		}
		schema = noSurrogatePatterns(schema)
		tools = append(tools, map[string]any{"name": str(fn["name"]), "description": str(fn["description"]), "input_schema": schema})
	}
	maxTokens := intOf(chat["max_completion_tokens"])
	if maxTokens <= 0 {
		maxTokens = intOf(chat["max_tokens"])
	}
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	if maxTokens > maxOutputTokens {
		maxTokens = maxOutputTokens
	}
	joined := ""
	for i, s := range system {
		if i > 0 {
			joined += "\n\n"
		}
		joined += s
	}
	params := map[string]any{
		"model":      model,
		"messages":   messages,
		"tools":      tools,
		"system":     joined,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	if t := chat["temperature"]; isJSONNumber(t) {
		params["temperature"] = t
	}
	// Off is not known to be taken here: it is sent as nothing, the model's
	// own default.
	if effort := str(chat["reasoning_effort"]); effort != "" && effort != "none" && effort != "off" {
		var levels []string
		if spec, ok := goModelSpec(model); ok {
			levels = spec.Efforts
		}
		params["reasoning_effort"] = fitEffort(effort, levels)
	}
	return map[string]any{
		"config": map[string]any{
			"workingDir":    goWorkingDir,
			"date":          now.Format("2006-01-02"),
			"environment":   "linux",
			"structure":     []any{},
			"isGitRepo":     false,
			"currentBranch": "",
			"mainBranch":    "",
			"gitStatus":     "",
			"recentCommits": []any{},
		},
		"memory":         nil,
		"taste":          nil,
		"skills":         nil,
		"permissionMode": "standard",
		"params":         params,
	}
}

// generateHeaders are the CLI's own (buildCommandAuthHeaders).
func generateHeaders(key, session string, zdr bool) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "cli")
	h.Set("x-command-code-version", cliVersion)
	h.Set("x-cli-environment", "production")
	h.Set("x-cli-surface", "cli")
	h.Set("x-project-slug", "root")
	h.Set("x-taste-learning", "false")
	h.Set("x-session-id", session)
	h.Set("Authorization", "Bearer "+key)
	if zdr {
		h.Set("x-cmd-zdr", "1")
	}
	return h
}

func usageOfGenerate(t map[string]any, cacheWrite int64) map[string]any {
	in := object(t["inputTokenDetails"])
	out := object(t["outputTokenDetails"])
	prompt, completion := intOf(t["inputTokens"]), intOf(t["outputTokens"])
	total := intOf(t["totalTokens"])
	if total <= 0 {
		total = prompt + completion
	}
	if w := intOf(in["cacheWriteTokens"]); w > cacheWrite {
		cacheWrite = w
	}
	return map[string]any{
		"prompt_tokens":             prompt,
		"completion_tokens":         completion,
		"total_tokens":              total,
		"prompt_tokens_details":     map[string]any{"cached_tokens": intOf(in["cacheReadTokens"]), "cache_write_tokens": cacheWrite},
		"completion_tokens_details": map[string]any{"reasoning_tokens": intOf(out["reasoningTokens"])},
	}
}

// pumpGenerate makes /v1/generate events into chat chunks (index.mjs
// events and generate). pending are the events already read.
func (p *pluginRuntime) pumpGenerate(r *ndjsonReader, pending []map[string]any, out chatOut, model string) error {
	ck := &chunker{id: "chatcmpl-" + randomHex(24), model: model, created: p.now().Unix()}
	started, said, wrote := false, false, false
	tools := 0
	var cacheWrite int64
	put := func(delta map[string]any, finish any, usage map[string]any) error {
		if !started {
			started = true
			if err := out.put(ck.chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)); err != nil {
				return err
			}
		}
		if delta == nil {
			return nil
		}
		return out.put(ck.chunk(delta, finish, usage))
	}
	finish := func(stop string, usage map[string]any) error {
		if tools > 0 && stop == "stop" {
			stop = "tool_calls"
		}
		if err := put(map[string]any{}, stop, usage); err != nil {
			return err
		}
		return out.end()
	}
	next := func() (map[string]any, error) {
		if len(pending) > 0 {
			l := pending[0]
			pending = pending[1:]
			return l, nil
		}
		if r == nil {
			return nil, io.EOF
		}
		return r.next()
	}
	for {
		l, err := next()
		if err != nil {
			if err != io.EOF && !said {
				return err
			}
			break
		}
		switch str(l["type"]) {
		case "text-delta":
			t := firstString(str(l["text"]), str(l["delta"]), str(l["textDelta"]))
			if t == "" {
				continue
			}
			said, wrote = true, true
			if err := put(map[string]any{"content": t}, nil, nil); err != nil {
				return err
			}
		case "reasoning-delta":
			t := firstString(str(l["text"]), str(l["delta"]), str(l["textDelta"]))
			if t == "" {
				continue
			}
			said = true
			if err := put(map[string]any{"reasoning_content": t}, nil, nil); err != nil {
				return err
			}
		case "tool-call":
			if boolOf(l["providerExecuted"]) {
				continue
			}
			input := l["input"]
			if input == nil {
				input = l["args"]
			}
			if s, ok := input.(string); ok {
				input = parseArgs(s)
			}
			if input == nil {
				input = map[string]any{}
			}
			id := str(l["toolCallId"])
			if id == "" {
				id = "call_" + randomHex(24)
			}
			said = true
			call := map[string]any{"index": tools, "id": id, "type": "function", "function": map[string]any{"name": str(l["toolName"]), "arguments": string(encodeJSON(input))}}
			tools++
			if err := put(map[string]any{"tool_calls": []any{call}}, nil, nil); err != nil {
				return err
			}
		case "cache-write-tokens":
			if n := intOf(l["cacheWriteTokens"]); n > cacheWrite {
				cacheWrite = n
			}
		case "finish":
			stop := finishOf[str(l["finishReason"])]
			if stop == "" {
				stop = "stop"
			}
			var usage map[string]any
			if t := object(l["totalUsage"]); t != nil {
				usage = usageOfGenerate(t, cacheWrite)
			} else if t := object(l["usage"]); t != nil {
				usage = usageOfGenerate(t, cacheWrite)
			}
			return finish(stop, usage)
		case "abort":
			return finish("stop", nil)
		case "error":
			return streamError(firstPresent(l["error"], l["message"], l))
		}
	}
	if !said {
		return failure(502, "Command Code's reply ended before it was complete")
	}
	// Cut short: say so where the client reads, and end the reply.
	note := cutShortNote
	if wrote {
		note = "\n\n" + note
	}
	if err := put(map[string]any{"content": note}, nil, nil); err != nil {
		return err
	}
	stop := "stop"
	if tools > 0 {
		stop = "tool_calls"
	}
	return finish(stop, nil)
}

func firstPresent(values ...any) any {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}
