package main

import (
	"strings"
)

// ---- chat completions → Anthropic messages (a chat client on a Claude model) ---

// chatToMessages makes a chat completion request into an Anthropic Messages
// request for model. Signed thinking the plugin gave out earlier goes back in
// with its tool calls; without it a tool loop runs without thinking, as
// Anthropic refuses thinking that drops its own signed blocks.
func (p *pluginRuntime) chatToMessages(body map[string]any, model string, stream bool) map[string]any {
	out := map[string]any{"model": model}
	var system []any
	var msgs []map[string]any
	push := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1]["role"] == role {
			msgs[n-1]["content"] = append(msgs[n-1]["content"].([]any), blocks...)
			return
		}
		msgs = append(msgs, map[string]any{"role": role, "content": blocks})
	}
	for _, mv := range array(body["messages"]) {
		m := object(mv)
		if m == nil {
			continue
		}
		switch str(m["role"]) {
		case "system", "developer":
			system = append(system, contentBlocks(m["content"], false)...)
		case "tool", "function":
			push("user", []any{toolResultBlock(m)})
		case "assistant":
			push("assistant", p.assistantBlocks(m))
		default:
			push("user", contentBlocks(m["content"], true))
		}
	}
	messages := make([]any, 0, len(msgs))
	for _, m := range msgs {
		if m["role"] == "user" {
			m["content"] = toolResultsFirst(m["content"].([]any))
		}
		messages = append(messages, m)
	}
	out["messages"] = messages
	if len(system) > 0 {
		out["system"] = system
	}

	spec, known := claudeSpecs[model]
	maxTokens := intOf(body["max_completion_tokens"])
	if maxTokens <= 0 {
		maxTokens = intOf(body["max_tokens"])
	}
	if maxTokens <= 0 {
		maxTokens = 32000
		if !stream {
			maxTokens = 16384
		}
	}
	if known && spec.maxOut > 0 && maxTokens > spec.maxOut {
		maxTokens = spec.maxOut
	}
	if maxTokens > maxOutputTokens {
		maxTokens = maxOutputTokens
	}

	if tools := chatToolsToClaude(body["tools"]); len(tools) > 0 {
		out["tools"] = tools
	}
	choice := chatToolChoiceToClaude(body["tool_choice"])
	if b, ok := body["parallel_tool_calls"].(bool); ok && !b && out["tools"] != nil {
		if choice == nil {
			choice = map[string]any{"type": "auto"}
		}
		if choice["type"] != "none" {
			choice["disable_parallel_tool_use"] = true
		}
	}
	if choice != nil && (out["tools"] != nil || choice["type"] == "none") {
		out["tool_choice"] = choice
	}
	switch stop := body["stop"].(type) {
	case string:
		if stop != "" {
			out["stop_sequences"] = []any{stop}
		}
	case []any:
		if len(stop) > 0 {
			out["stop_sequences"] = stop
		}
	}
	for _, k := range []string{"temperature", "top_p", "top_k"} {
		if v, ok := body[k]; ok && v != nil {
			out[k] = v
		}
	}
	if stream {
		out["stream"] = true
	}
	if user := str(body["user"]); user != "" {
		out["metadata"] = map[string]any{"user_id": user}
	}

	thinking, effort := claudeThinkingFor(model, str(body["reasoning_effort"]), &maxTokens)
	forced := choice != nil && (choice["type"] == "any" || choice["type"] == "tool")
	on := thinking != nil && thinking["type"] != "disabled"
	if on && (forced || !loopHasThinking(messages)) {
		thinking, effort, on = nil, "", false
	}
	if !on {
		stripThinking(messages)
	}
	if thinking != nil {
		out["thinking"] = thinking
		if on {
			delete(out, "temperature")
			delete(out, "top_p")
			delete(out, "top_k")
		}
	}
	if effort != "" {
		out["output_config"] = map[string]any{"effort": effort}
	}
	out["max_tokens"] = maxTokens
	return out
}

// claudeThinkingFor is the thinking an OpenAI reasoning effort asks of a
// Claude model, as CPA's own Claude translator makes it: adaptive with an
// effort on the models with levels, a budget on the others.
func claudeThinkingFor(model, effort string, maxTokens *int64) (map[string]any, string) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		return nil, ""
	}
	spec, known := claudeSpecs[model]
	budget := known && len(spec.levels) == 0
	levels := spec.levels
	if !known {
		levels = eff5
	}
	switch effort {
	case "none", "off", "disabled":
		if known && !spec.zero {
			return nil, ""
		}
		return map[string]any{"type": "disabled"}, ""
	case "auto", "dynamic":
		if budget {
			return budgetThinking(spec, 8192, maxTokens), ""
		}
		return map[string]any{"type": "adaptive"}, ""
	}
	if budget {
		n := map[string]int64{"minimal": 1024, "low": 1024, "medium": 8192, "high": 24576, "xhigh": 32768, "max": 64000, "ultra": 64000}[effort]
		if n == 0 {
			n = 8192
		}
		return budgetThinking(spec, n, maxTokens), ""
	}
	level := effort
	switch effort {
	case "minimal":
		level = "low"
	case "ultra":
		level = "max"
	}
	if !hasLevel(levels, level) {
		switch level {
		case "xhigh":
			if hasLevel(levels, "max") {
				level = "max"
			} else {
				level = "high"
			}
		case "max":
			level = "high"
		default:
			level = fitEffort(level, levels)
		}
	}
	return map[string]any{"type": "adaptive"}, level
}

func budgetThinking(spec claudeSpec, n int64, maxTokens *int64) map[string]any {
	if spec.min > 0 && n < int64(spec.min) {
		n = int64(spec.min)
	}
	if spec.max > 0 && n > int64(spec.max) {
		n = int64(spec.max)
	}
	if *maxTokens <= n {
		grown := n + 4096
		if spec.maxOut > 0 && grown > spec.maxOut {
			grown = spec.maxOut
		}
		*maxTokens = grown
	}
	if *maxTokens <= n {
		n = *maxTokens - 1024
		if n < 1024 {
			n = 1024
		}
	}
	return map[string]any{"type": "enabled", "budget_tokens": n}
}

// loopHasThinking says every assistant turn since the last user turn that
// is not only tool results starts with (signed) thinking, as Anthropic wants
// with thinking on.
func loopHasThinking(messages []any) bool {
	start := 0
	for i := len(messages) - 1; i >= 0; i-- {
		m := object(messages[i])
		if str(m["role"]) != "user" {
			continue
		}
		onlyResults := true
		for _, b := range array(m["content"]) {
			if str(object(b)["type"]) != "tool_result" {
				onlyResults = false
				break
			}
		}
		if !onlyResults {
			start = i + 1
			break
		}
	}
	for _, mv := range messages[start:] {
		m := object(mv)
		if str(m["role"]) != "assistant" {
			continue
		}
		blocks := array(m["content"])
		usesTools := false
		for _, b := range blocks {
			if str(object(b)["type"]) == "tool_use" {
				usesTools = true
			}
		}
		if !usesTools {
			continue
		}
		first := ""
		if len(blocks) > 0 {
			first = str(object(blocks[0])["type"])
		}
		if first != "thinking" && first != "redacted_thinking" {
			return false
		}
	}
	return true
}

func stripThinking(messages []any) {
	for _, mv := range messages {
		m := object(mv)
		if str(m["role"]) != "assistant" {
			continue
		}
		blocks := array(m["content"])
		kept := blocks[:0]
		for _, b := range blocks {
			t := str(object(b)["type"])
			if t == "thinking" || t == "redacted_thinking" {
				continue
			}
			kept = append(kept, b)
		}
		if len(kept) == 0 {
			kept = append(kept, map[string]any{"type": "text", "text": "."})
		}
		m["content"] = kept
	}
}

// assistantBlocks is an assistant message's text and tool calls, with the
// signed thinking given with those tool calls in front.
func (p *pluginRuntime) assistantBlocks(m map[string]any) []any {
	var blocks []any
	calls := array(m["tool_calls"])
	for _, cv := range calls {
		if id := str(object(cv)["id"]); id != "" {
			if signed := p.sigs.get(id); len(signed) > 0 {
				blocks = append(blocks, signed...)
				break
			}
		}
	}
	if text := textOf(m["content"]); strings.TrimSpace(text) != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for _, cv := range calls {
		c := object(cv)
		fn := object(c["function"])
		if fn == nil || str(fn["name"]) == "" {
			continue
		}
		id := str(c["id"])
		if id == "" {
			id = "toolu_" + randomHex(24)
		}
		blocks = append(blocks, map[string]any{"type": "tool_use", "id": id, "name": str(fn["name"]), "input": parseArgs(fn["arguments"])})
	}
	return blocks
}

// contentBlocks makes chat message content into Anthropic content blocks;
// media only where the role takes it.
func contentBlocks(content any, media bool) []any {
	var out []any
	switch t := content.(type) {
	case string:
		if strings.TrimSpace(t) != "" {
			out = append(out, map[string]any{"type": "text", "text": t})
		}
	case []any:
		for _, pv := range t {
			part := object(pv)
			if part == nil {
				if s, ok := pv.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, map[string]any{"type": "text", "text": s})
				}
				continue
			}
			switch str(part["type"]) {
			case "text", "input_text", "output_text", "":
				text := str(part["text"])
				if strings.TrimSpace(text) == "" {
					continue
				}
				block := map[string]any{"type": "text", "text": text}
				if cc := part["cache_control"]; cc != nil {
					block["cache_control"] = cc
				}
				out = append(out, block)
			case "image_url", "input_image":
				if !media {
					continue
				}
				if img := imageBlock(imageURLOf(part)); img != nil {
					if cc := part["cache_control"]; cc != nil {
						img["cache_control"] = cc
					}
					out = append(out, img)
				}
			case "file", "input_file":
				if !media {
					continue
				}
				f := object(part["file"])
				if f == nil {
					f = part
				}
				if mime, data, ok := dataURL(str(f["file_data"])); ok && mime == "application/pdf" {
					out = append(out, map[string]any{"type": "document", "source": map[string]any{"type": "base64", "media_type": mime, "data": data}})
				}
			}
		}
	}
	return out
}

func imageBlock(u string) map[string]any {
	if u == "" {
		return nil
	}
	if mime, data, ok := dataURL(u); ok {
		return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": mime, "data": data}}
	}
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": u}}
	}
	return nil
}

func toolResultBlock(m map[string]any) map[string]any {
	block := map[string]any{"type": "tool_result", "tool_use_id": firstNonEmpty(str(m["tool_call_id"]), str(m["name"]))}
	switch t := m["content"].(type) {
	case string:
		if t != "" {
			block["content"] = t
		}
	case []any:
		if parts := contentBlocks(t, true); len(parts) > 0 {
			block["content"] = parts
		}
	}
	return block
}

// toolResultsFirst puts a user turn's tool results before its other content,
// as Anthropic wants them.
func toolResultsFirst(blocks []any) []any {
	var results, rest []any
	for _, b := range blocks {
		if str(object(b)["type"]) == "tool_result" {
			results = append(results, b)
		} else {
			rest = append(rest, b)
		}
	}
	if len(results) == 0 {
		return blocks
	}
	return append(results, rest...)
}

func chatToolsToClaude(v any) []any {
	var out []any
	for _, tv := range array(v) {
		t := object(tv)
		if t == nil {
			continue
		}
		if typ := str(t["type"]); typ != "" && typ != "function" {
			continue
		}
		fn := object(t["function"])
		if fn == nil || str(fn["name"]) == "" {
			continue
		}
		schema := object(fn["parameters"])
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		} else if str(schema["type"]) == "" {
			schema = clone(schema).(map[string]any)
			schema["type"] = "object"
		}
		tool := map[string]any{"name": str(fn["name"]), "input_schema": schema}
		if d := str(fn["description"]); d != "" {
			tool["description"] = d
		}
		if cc := t["cache_control"]; cc != nil {
			tool["cache_control"] = cc
		}
		out = append(out, tool)
	}
	return out
}

func chatToolChoiceToClaude(v any) map[string]any {
	switch t := v.(type) {
	case string:
		switch t {
		case "auto":
			return map[string]any{"type": "auto"}
		case "none":
			return map[string]any{"type": "none"}
		case "required", "any":
			return map[string]any{"type": "any"}
		}
	case map[string]any:
		if name := str(object(t["function"])["name"]); name != "" {
			return map[string]any{"type": "tool", "name": name}
		}
		if name := str(t["name"]); name != "" {
			return map[string]any{"type": "tool", "name": name}
		}
	}
	return nil
}

// ---- Anthropic messages → chat completions (a Claude client on another model) ---

// messagesToChat makes an Anthropic Messages request into a chat completion
// request for model.
func messagesToChat(body map[string]any, model string, stream bool) map[string]any {
	out := map[string]any{"model": model}
	var msgs []any
	if sys := systemText(body["system"]); strings.TrimSpace(sys) != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sys})
	}
	for _, mv := range array(body["messages"]) {
		m := object(mv)
		if m == nil {
			continue
		}
		role := str(m["role"])
		if s, ok := m["content"].(string); ok {
			if role == "assistant" {
				msgs = append(msgs, map[string]any{"role": "assistant", "content": s})
			} else {
				msgs = append(msgs, map[string]any{"role": "user", "content": s})
			}
			continue
		}
		blocks := array(m["content"])
		if role == "assistant" {
			var text, thought strings.Builder
			var calls []any
			for _, bv := range blocks {
				b := object(bv)
				switch str(b["type"]) {
				case "text":
					text.WriteString(str(b["text"]))
				case "thinking":
					thought.WriteString(str(b["thinking"]))
				case "tool_use":
					input := b["input"]
					if input == nil {
						input = map[string]any{}
					}
					calls = append(calls, map[string]any{"id": str(b["id"]), "type": "function", "function": map[string]any{"name": str(b["name"]), "arguments": string(encodeJSON(input))}})
				}
			}
			msg := map[string]any{"role": "assistant"}
			if text.Len() > 0 {
				msg["content"] = text.String()
			} else if len(calls) > 0 {
				msg["content"] = nil
			} else {
				msg["content"] = ""
			}
			if thought.Len() > 0 {
				msg["reasoning_content"] = thought.String()
			}
			if len(calls) > 0 {
				msg["tool_calls"] = calls
			}
			msgs = append(msgs, msg)
			continue
		}
		var parts, late []any
		for _, bv := range blocks {
			b := object(bv)
			switch str(b["type"]) {
			case "tool_result":
				text, images := toolResultContent(b["content"])
				if boolOf(b["is_error"]) && text == "" {
					text = "Error"
				}
				msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": str(b["tool_use_id"]), "content": text})
				late = append(late, images...)
			case "text":
				if t := str(b["text"]); t != "" {
					parts = append(parts, map[string]any{"type": "text", "text": t})
				}
			case "image":
				if u := claudeImageURL(b); u != "" {
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
				}
			case "document":
				src := object(b["source"])
				if str(src["type"]) == "text" && str(src["data"]) != "" {
					parts = append(parts, map[string]any{"type": "text", "text": str(src["data"])})
				} else if str(src["type"]) == "base64" {
					parts = append(parts, map[string]any{"type": "file", "file": map[string]any{"filename": firstNonEmpty(str(b["title"]), "document.pdf"), "file_data": "data:" + str(src["media_type"]) + ";base64," + str(src["data"])}})
				}
			}
		}
		parts = append(late, parts...)
		if len(parts) == 0 {
			continue
		}
		if allText(parts) {
			var sb strings.Builder
			for i, pv := range parts {
				if i > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(str(object(pv)["text"]))
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": sb.String()})
		} else {
			msgs = append(msgs, map[string]any{"role": "user", "content": parts})
		}
	}
	out["messages"] = msgs

	var tools []any
	for _, tv := range array(body["tools"]) {
		t := object(tv)
		schema := object(t["input_schema"])
		if t == nil || str(t["name"]) == "" || schema == nil {
			continue
		}
		fn := map[string]any{"name": str(t["name"]), "parameters": schema}
		if d := str(t["description"]); d != "" {
			fn["description"] = d
		}
		tools = append(tools, map[string]any{"type": "function", "function": fn})
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	if tc := object(body["tool_choice"]); tc != nil {
		switch str(tc["type"]) {
		case "auto":
			out["tool_choice"] = "auto"
		case "any":
			out["tool_choice"] = "required"
		case "none":
			out["tool_choice"] = "none"
		case "tool":
			out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": str(tc["name"])}}
		}
		if boolOf(tc["disable_parallel_tool_use"]) && len(tools) > 0 {
			out["parallel_tool_calls"] = false
		}
		if len(tools) == 0 {
			delete(out, "tool_choice")
		}
	}
	if n := intOf(body["max_tokens"]); n > 0 {
		out["max_tokens"] = n
	}
	for _, k := range []string{"temperature", "top_p"} {
		if v, ok := body[k]; ok && v != nil {
			out[k] = v
		}
	}
	if stops := array(body["stop_sequences"]); len(stops) > 0 {
		out["stop"] = stops
	}
	if stream {
		out["stream"] = true
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	if effort := effortOfThinking(body); effort != "" {
		out["reasoning_effort"] = effort
	}
	if uid := str(object(body["metadata"])["user_id"]); uid != "" {
		out["user"] = truncateRunes(uid, 64)
	}
	return out
}

// effortOfThinking is the reasoning effort an Anthropic thinking setting
// stands for.
func effortOfThinking(body map[string]any) string {
	th := object(body["thinking"])
	effort := strings.ToLower(str(object(body["output_config"])["effort"]))
	switch str(th["type"]) {
	case "disabled":
		return "none"
	case "enabled":
		n := intOf(th["budget_tokens"])
		switch {
		case n <= 0:
			return effort
		case n <= 512:
			return "minimal"
		case n <= 1024:
			return "low"
		case n <= 8192:
			return "medium"
		case n <= 24576:
			return "high"
		case n <= 32768:
			return "xhigh"
		default:
			return "max"
		}
	}
	return effort
}

func systemText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, bv := range t {
			if s := str(object(bv)["text"]); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func toolResultContent(v any) (string, []any) {
	switch t := v.(type) {
	case string:
		return t, nil
	case []any:
		var texts []string
		var images []any
		for _, bv := range t {
			b := object(bv)
			switch str(b["type"]) {
			case "text":
				texts = append(texts, str(b["text"]))
			case "image":
				if u := claudeImageURL(b); u != "" {
					images = append(images, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
				}
			}
		}
		return strings.Join(texts, "\n"), images
	}
	return "", nil
}

func claudeImageURL(b map[string]any) string {
	src := object(b["source"])
	switch str(src["type"]) {
	case "base64":
		return "data:" + str(src["media_type"]) + ";base64," + str(src["data"])
	case "url":
		return str(src["url"])
	}
	return ""
}

func allText(parts []any) bool {
	for _, pv := range parts {
		if str(object(pv)["type"]) != "text" {
			return false
		}
	}
	return true
}
