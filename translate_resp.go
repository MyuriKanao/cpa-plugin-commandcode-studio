package main

import (
	"errors"
	"io"
	"sort"
	"strings"
)

// errCutShort is a reply Command Code stopped sending before it finished.
var errCutShort = errors.New("Command Code closed the stream before the reply finished")

// ---- host stream ----------------------------------------------------------------

type emitter struct {
	s  *requestScope
	id string
}

func (e *emitter) emit(payload []byte) error {
	return e.s.call("host.stream.emit", map[string]any{"stream_id": e.id, "payload": payload}, nil)
}

func (e *emitter) close(err error) {
	fields := map[string]any{"stream_id": e.id}
	if err != nil {
		fields["error"] = err.Error()
	}
	_ = e.s.call("host.stream.close", fields, nil)
}

// ---- chat completion chunks -------------------------------------------------------

// chatOut takes the chunks of a chat completion stream.
type chatOut interface {
	put(chunk map[string]any) error
	end() error
}

type chunker struct {
	id      string
	model   string
	created int64
}

func (c *chunker) chunk(delta map[string]any, finish any, usage map[string]any) map[string]any {
	out := map[string]any{
		"id":      c.id,
		"object":  "chat.completion.chunk",
		"created": c.created,
		"model":   c.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	if usage != nil {
		out["usage"] = usage
	}
	return out
}

// openaiOut hands chat chunks to a chat completion client: bare JSON, one
// chunk per emit, as CPA frames them itself.
type openaiOut struct {
	em *emitter
}

func (o *openaiOut) put(chunk map[string]any) error { return o.em.emit(encodeJSON(chunk)) }
func (o *openaiOut) end() error                     { return nil }

// chatAggregator gathers chat chunks into one chat completion.
type chatAggregator struct {
	id      string
	model   string
	created int64
	text    strings.Builder
	thought strings.Builder
	calls   map[int]map[string]any
	args    map[int]*strings.Builder
	finish  string
	usage   map[string]any
}

func newChatAggregator(model string, created int64) *chatAggregator {
	return &chatAggregator{model: model, created: created, calls: map[int]map[string]any{}, args: map[int]*strings.Builder{}}
}

func (a *chatAggregator) put(chunk map[string]any) error {
	if a.id == "" {
		a.id = str(chunk["id"])
	}
	if u := object(chunk["usage"]); u != nil {
		a.usage = u
	}
	for _, cv := range array(chunk["choices"]) {
		c := object(cv)
		d := object(c["delta"])
		a.text.WriteString(str(d["content"]))
		a.thought.WriteString(firstString(str(d["reasoning_content"]), str(d["reasoning"])))
		for _, tv := range array(d["tool_calls"]) {
			t := object(tv)
			i := int(intOf(t["index"]))
			call, ok := a.calls[i]
			if !ok {
				call = map[string]any{"id": "", "type": "function", "name": ""}
				a.calls[i] = call
				a.args[i] = &strings.Builder{}
			}
			if id := str(t["id"]); id != "" {
				call["id"] = id
			}
			fn := object(t["function"])
			if name := str(fn["name"]); name != "" {
				call["name"] = name
			}
			a.args[i].WriteString(str(fn["arguments"]))
		}
		if f := str(c["finish_reason"]); f != "" {
			a.finish = f
		}
	}
	return nil
}

func (a *chatAggregator) end() error { return nil }

func (a *chatAggregator) result() map[string]any {
	msg := map[string]any{"role": "assistant", "content": a.text.String()}
	if a.thought.Len() > 0 {
		msg["reasoning_content"] = a.thought.String()
	}
	if len(a.calls) > 0 {
		idx := make([]int, 0, len(a.calls))
		for i := range a.calls {
			idx = append(idx, i)
		}
		sort.Ints(idx)
		calls := make([]any, 0, len(idx))
		for _, i := range idx {
			c := a.calls[i]
			id := str(c["id"])
			if id == "" {
				id = "call_" + randomHex(24)
			}
			args := a.args[i].String()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			calls = append(calls, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": str(c["name"]), "arguments": args}})
		}
		msg["tool_calls"] = calls
		if a.text.Len() == 0 {
			msg["content"] = nil
		}
	}
	finish := a.finish
	if finish == "" {
		finish = "stop"
		if len(a.calls) > 0 {
			finish = "tool_calls"
		}
	}
	id := a.id
	if id == "" {
		id = "chatcmpl-" + randomHex(24)
	}
	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": a.created,
		"model":   a.model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
	}
	if a.usage != nil {
		out["usage"] = a.usage
	}
	return out
}

// ---- chat chunks → Anthropic events (a Claude client on another model) ----------------

type claudeOut struct {
	em       *emitter
	model    string
	id       string
	started  bool
	stopped  bool
	index    int
	open     string
	openTool int
	tools    map[int]bool
	sawTool  bool
	finish   string
	usage    map[string]any
}

func newClaudeOut(em *emitter, model string) *claudeOut {
	return &claudeOut{em: em, model: model, id: "msg_" + randomHex(24), tools: map[int]bool{}}
}

func (c *claudeOut) send(event string, v map[string]any) error {
	return c.em.emit(sseFrame(event, encodeJSON(v)))
}

func (c *claudeOut) start() error {
	if c.started {
		return nil
	}
	c.started = true
	return c.send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": c.id, "type": "message", "role": "assistant", "model": c.model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
	}})
}

func (c *claudeOut) closeBlock() error {
	if c.open == "" {
		return nil
	}
	err := c.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": c.index})
	c.open = ""
	c.index++
	return err
}

func (c *claudeOut) openBlock(kind string, block map[string]any) error {
	if err := c.closeBlock(); err != nil {
		return err
	}
	c.open = kind
	return c.send("content_block_start", map[string]any{"type": "content_block_start", "index": c.index, "content_block": block})
}

func (c *claudeOut) delta(d map[string]any) error {
	return c.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": c.index, "delta": d})
}

func (c *claudeOut) put(chunk map[string]any) error {
	if err := c.start(); err != nil {
		return err
	}
	if u := object(chunk["usage"]); u != nil {
		c.usage = u
	}
	for _, chv := range array(chunk["choices"]) {
		ch := object(chv)
		d := object(ch["delta"])
		if r := firstString(str(d["reasoning_content"]), str(d["reasoning"])); r != "" {
			if c.open != "thinking" {
				if err := c.openBlock("thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""}); err != nil {
					return err
				}
			}
			if err := c.delta(map[string]any{"type": "thinking_delta", "thinking": r}); err != nil {
				return err
			}
		}
		if t := str(d["content"]); t != "" {
			if c.open != "text" {
				if err := c.openBlock("text", map[string]any{"type": "text", "text": ""}); err != nil {
					return err
				}
			}
			if err := c.delta(map[string]any{"type": "text_delta", "text": t}); err != nil {
				return err
			}
		}
		for _, tv := range array(d["tool_calls"]) {
			t := object(tv)
			i := int(intOf(t["index"]))
			fn := object(t["function"])
			if c.open != "tool" || c.openTool != i {
				if c.tools[i] {
					continue // a late piece of a call already closed
				}
				id := str(t["id"])
				if id == "" {
					id = "toolu_" + randomHex(24)
				}
				if err := c.openBlock("tool", map[string]any{"type": "tool_use", "id": id, "name": str(fn["name"]), "input": map[string]any{}}); err != nil {
					return err
				}
				c.tools[i], c.openTool, c.sawTool = true, i, true
			}
			if args := str(fn["arguments"]); args != "" {
				if err := c.delta(map[string]any{"type": "input_json_delta", "partial_json": args}); err != nil {
					return err
				}
			}
		}
		if f := str(ch["finish_reason"]); f != "" {
			c.finish = f
		}
	}
	return nil
}

func (c *claudeOut) end() error {
	if c.stopped {
		return nil
	}
	c.stopped = true
	if err := c.start(); err != nil {
		return err
	}
	if err := c.closeBlock(); err != nil {
		return err
	}
	if err := c.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": claudeStop(c.finish, c.sawTool), "stop_sequence": nil},
		"usage": claudeUsage(c.usage),
	}); err != nil {
		return err
	}
	return c.send("message_stop", map[string]any{"type": "message_stop"})
}

func claudeStop(finish string, tools bool) string {
	switch finish {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	}
	if tools {
		return "tool_use"
	}
	return "end_turn"
}

func chatFinish(stop string, tools bool) string {
	switch stop {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	}
	if tools {
		return "tool_calls"
	}
	return "stop"
}

// claudeUsage is a chat usage in Anthropic's terms.
func claudeUsage(u map[string]any) map[string]any {
	d := object(u["prompt_tokens_details"])
	cached := intOf(d["cached_tokens"])
	written := intOf(d["cache_write_tokens"])
	input := intOf(u["prompt_tokens"]) - cached - written
	if input < 0 {
		input = 0
	}
	out := map[string]any{"input_tokens": input, "output_tokens": intOf(u["completion_tokens"])}
	if cached > 0 {
		out["cache_read_input_tokens"] = cached
	}
	if written > 0 {
		out["cache_creation_input_tokens"] = written
	}
	return out
}

// chatUsage is an Anthropic usage in chat completion terms.
func chatUsage(u map[string]any) map[string]any {
	read := intOf(u["cache_read_input_tokens"])
	write := intOf(u["cache_creation_input_tokens"])
	prompt := intOf(u["input_tokens"]) + read + write
	out := intOf(u["output_tokens"])
	res := map[string]any{"prompt_tokens": prompt, "completion_tokens": out, "total_tokens": prompt + out}
	if read > 0 || write > 0 {
		res["prompt_tokens_details"] = map[string]any{"cached_tokens": read, "cache_write_tokens": write}
	}
	return res
}

func mergeUsage(dst, src map[string]any) {
	for k, v := range src {
		if n, ok := v.(map[string]any); ok {
			dst[k] = n
			continue
		}
		if intOf(v) > 0 || dst[k] == nil {
			dst[k] = v
		}
	}
}

// ---- upstream streams -----------------------------------------------------------

func hasFinish(chunk map[string]any) bool {
	for _, cv := range array(chunk["choices"]) {
		if str(object(cv)["finish_reason"]) != "" {
			return true
		}
	}
	return false
}

// pumpChatSSE passes a chat completion stream on. With ownUsage the plugin
// asked for the usage chunk the client did not: it joins the finish chunk.
func pumpChatSSE(body io.Reader, out chatOut, ownUsage bool) error {
	r := newSSEReader(body)
	var held map[string]any
	var lateUsage any
	finished := false
	for {
		ev, err := r.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		data := strings.TrimSpace(ev.data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		chunk, err := jsonObject([]byte(data))
		if err != nil {
			continue
		}
		if e := chunk["error"]; e != nil && len(array(chunk["choices"])) == 0 {
			return streamError(e)
		}
		if ownUsage && len(array(chunk["choices"])) == 0 && chunk["usage"] != nil {
			if held != nil {
				held["usage"] = chunk["usage"]
			} else {
				lateUsage = chunk["usage"]
			}
			continue
		}
		if hasFinish(chunk) {
			finished = true
			if ownUsage {
				if held != nil {
					if err := out.put(held); err != nil {
						return err
					}
				}
				if chunk["usage"] == nil && lateUsage != nil {
					chunk["usage"] = lateUsage
				}
				held = chunk
				continue
			}
		}
		if held != nil {
			if err := out.put(held); err != nil {
				return err
			}
			held = nil
		}
		if err := out.put(chunk); err != nil {
			return err
		}
	}
	if held != nil {
		if err := out.put(held); err != nil {
			return err
		}
	}
	if !finished {
		return errCutShort
	}
	return out.end()
}

// pumpRawSSE passes an Anthropic event stream on as it came.
func pumpRawSSE(body io.Reader, em *emitter) error {
	r := newSSEReader(body)
	stopped := false
	for {
		ev, err := r.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if ev.name == "" && strings.TrimSpace(ev.data) == "" {
			continue
		}
		if err := em.emit(sseFrame(ev.name, []byte(ev.data))); err != nil {
			return err
		}
		if ev.name == "message_stop" || ev.name == "error" || strings.Contains(ev.data, `"type":"message_stop"`) {
			stopped = true
		}
	}
	if !stopped {
		return errCutShort
	}
	return nil
}

type claudeBlock struct {
	kind      string
	tool      int
	thinking  strings.Builder
	signature strings.Builder
	data      string
}

// pumpClaudeSSE makes an Anthropic event stream into chat chunks, keeping
// the signed thinking the tool calls of the reply came with.
func (p *pluginRuntime) pumpClaudeSSE(body io.Reader, out chatOut, model string) error {
	r := newSSEReader(body)
	ck := &chunker{id: "chatcmpl-" + randomHex(24), model: model, created: p.now().Unix()}
	blocks := map[int64]*claudeBlock{}
	var signed []any
	var toolIDs []string
	tools := 0
	usage := map[string]any{}
	stop := ""
	started, done := false, false
	put := func(delta map[string]any) error {
		if !started {
			started = true
			if err := out.put(ck.chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)); err != nil {
				return err
			}
		}
		if delta == nil {
			return nil
		}
		return out.put(ck.chunk(delta, nil, nil))
	}
	for !done {
		ev, err := r.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(ev.data) == "" {
			continue
		}
		m, err := jsonObject([]byte(ev.data))
		if err != nil {
			continue
		}
		switch firstNonEmpty(str(m["type"]), ev.name) {
		case "message_start":
			msg := object(m["message"])
			if u := object(msg["usage"]); u != nil {
				mergeUsage(usage, u)
			}
			if err := put(nil); err != nil {
				return err
			}
		case "content_block_start":
			idx := intOf(m["index"])
			cb := object(m["content_block"])
			b := &claudeBlock{kind: str(cb["type"])}
			blocks[idx] = b
			switch b.kind {
			case "text":
				if t := str(cb["text"]); t != "" {
					if err := put(map[string]any{"content": t}); err != nil {
						return err
					}
				}
			case "thinking":
				if t := str(cb["thinking"]); t != "" {
					b.thinking.WriteString(t)
					if err := put(map[string]any{"reasoning_content": t}); err != nil {
						return err
					}
				}
			case "redacted_thinking":
				b.data = str(cb["data"])
			case "tool_use":
				id := str(cb["id"])
				if id == "" {
					id = "toolu_" + randomHex(24)
				}
				toolIDs = append(toolIDs, id)
				if len(signed) > 0 {
					p.sigs.put(id, append([]any(nil), signed...))
				}
				b.tool = tools
				tools++
				if err := put(map[string]any{"tool_calls": []any{map[string]any{
					"index": b.tool, "id": id, "type": "function",
					"function": map[string]any{"name": str(cb["name"]), "arguments": ""},
				}}}); err != nil {
					return err
				}
			}
		case "content_block_delta":
			b := blocks[intOf(m["index"])]
			if b == nil {
				continue
			}
			d := object(m["delta"])
			switch str(d["type"]) {
			case "text_delta":
				if t := str(d["text"]); t != "" {
					if err := put(map[string]any{"content": t}); err != nil {
						return err
					}
				}
			case "thinking_delta":
				if t := str(d["thinking"]); t != "" {
					b.thinking.WriteString(t)
					if err := put(map[string]any{"reasoning_content": t}); err != nil {
						return err
					}
				}
			case "signature_delta":
				b.signature.WriteString(str(d["signature"]))
			case "input_json_delta":
				if b.kind == "tool_use" {
					if j := str(d["partial_json"]); j != "" {
						if err := put(map[string]any{"tool_calls": []any{map[string]any{"index": b.tool, "function": map[string]any{"arguments": j}}}}); err != nil {
							return err
						}
					}
				}
			}
		case "content_block_stop":
			b := blocks[intOf(m["index"])]
			if b == nil {
				continue
			}
			switch b.kind {
			case "thinking":
				signed = append(signed, map[string]any{"type": "thinking", "thinking": b.thinking.String(), "signature": b.signature.String()})
			case "redacted_thinking":
				signed = append(signed, map[string]any{"type": "redacted_thinking", "data": b.data})
			}
		case "message_delta":
			if s := str(object(m["delta"])["stop_reason"]); s != "" {
				stop = s
			}
			if u := object(m["usage"]); u != nil {
				mergeUsage(usage, u)
			}
		case "message_stop":
			done = true
		case "error":
			return claudeStreamError(m)
		}
	}
	if len(signed) > 0 {
		for _, id := range toolIDs {
			p.sigs.put(id, append([]any(nil), signed...))
		}
	}
	if !done && stop == "" {
		return errCutShort
	}
	if err := put(nil); err != nil {
		return err
	}
	if err := out.put(ck.chunk(map[string]any{}, chatFinish(stop, tools > 0), chatUsage(usage))); err != nil {
		return err
	}
	return out.end()
}

// ---- whole replies ----------------------------------------------------------------

// messageToChat makes an Anthropic message into a chat completion.
func (p *pluginRuntime) messageToChat(msg map[string]any, model string) map[string]any {
	var text, thought strings.Builder
	var calls, signed []any
	var ids []string
	for _, bv := range array(msg["content"]) {
		b := object(bv)
		switch str(b["type"]) {
		case "text":
			text.WriteString(str(b["text"]))
		case "thinking":
			thought.WriteString(str(b["thinking"]))
			signed = append(signed, map[string]any{"type": "thinking", "thinking": str(b["thinking"]), "signature": str(b["signature"])})
		case "redacted_thinking":
			signed = append(signed, map[string]any{"type": "redacted_thinking", "data": str(b["data"])})
		case "tool_use":
			id := str(b["id"])
			if id == "" {
				id = "toolu_" + randomHex(24)
			}
			ids = append(ids, id)
			input := b["input"]
			if input == nil {
				input = map[string]any{}
			}
			calls = append(calls, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": str(b["name"]), "arguments": string(encodeJSON(input))}})
		}
	}
	if len(signed) > 0 {
		for _, id := range ids {
			p.sigs.put(id, append([]any(nil), signed...))
		}
	}
	message := map[string]any{"role": "assistant", "content": text.String()}
	if thought.Len() > 0 {
		message["reasoning_content"] = thought.String()
	}
	if len(calls) > 0 {
		message["tool_calls"] = calls
		if text.Len() == 0 {
			message["content"] = nil
		}
	}
	id := str(msg["id"])
	if id == "" {
		id = "chatcmpl-" + randomHex(24)
	}
	return map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": p.now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": chatFinish(str(msg["stop_reason"]), len(calls) > 0)}},
		"usage":   chatUsage(object(msg["usage"])),
	}
}

// chatToMessage makes a chat completion into an Anthropic message.
func chatToMessage(c map[string]any, model string) map[string]any {
	var ch map[string]any
	if choices := array(c["choices"]); len(choices) > 0 {
		ch = object(choices[0])
	}
	msg := object(ch["message"])
	content := []any{}
	if r := firstNonEmpty(str(msg["reasoning_content"]), str(msg["reasoning"])); r != "" {
		content = append(content, map[string]any{"type": "thinking", "thinking": r, "signature": ""})
	}
	if t := textOf(msg["content"]); t != "" {
		content = append(content, map[string]any{"type": "text", "text": t})
	}
	calls := array(msg["tool_calls"])
	for _, tv := range calls {
		t := object(tv)
		fn := object(t["function"])
		id := str(t["id"])
		if id == "" {
			id = "toolu_" + randomHex(24)
		}
		content = append(content, map[string]any{"type": "tool_use", "id": id, "name": str(fn["name"]), "input": parseArgs(fn["arguments"])})
	}
	return map[string]any{
		"id":            "msg_" + randomHex(24),
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   claudeStop(str(ch["finish_reason"]), len(calls) > 0),
		"stop_sequence": nil,
		"usage":         claudeUsage(object(c["usage"])),
	}
}
