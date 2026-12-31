package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	chatURL          = providerBase + "/chat/completions"
	messagesURL      = providerBase + "/messages"
	anthropicVersion = "2023-06-01"
)

// route is where a request goes upstream.
type route int

const (
	viaChat route = iota
	viaMessages
	viaGenerate
)

// execCall is one request to Command Code as the executor prepared it.
type execCall struct {
	key      string
	stored   map[string]any
	model    string // Command Code's model id
	shown    string // the model as the client named it
	in, out  string // payload and reply formats: "openai" or "claude"
	stream   bool
	body     map[string]any
	headers  http.Header
	zdr      bool
	via      route
	ownUsage bool // the usage chunk was asked for by the plugin, not the client

	original  []byte // before CPA translated the client request
	metadata  map[string]any
	sessionID string // fixed for every Provider API attempt of this call
}

func normFormat(f string) string {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "openai", "chat-completions", "chat_completions", "openai-chat":
		return "openai"
	case "claude", "anthropic", "messages":
		return "claude"
	}
	return ""
}

func (p *pluginRuntime) prepare(s *requestScope, req rpcRequest, stream bool) (*execCall, error) {
	stored := storedOf(req)
	key := keyOf(stored)
	if key == "" {
		return nil, coded(401, "unauthorized", "This Command Code account has no API key; add it again on the Command Code page of the CPA panel")
	}
	in, out := normFormat(req.SourceFormat), normFormat(req.Format)
	if in == "" {
		in = out
	}
	if out == "" {
		out = in
	}
	if in == "" {
		return nil, coded(400, "invalid_request", "Command Code takes chat completion or Anthropic messages requests, not "+firstNonEmpty(req.SourceFormat, req.Format, "this kind"))
	}
	body, err := jsonObject(req.Payload)
	if err != nil || body == nil {
		return nil, coded(400, "invalid_request", "The request body is not a JSON object")
	}
	model := strings.TrimSpace(firstNonEmpty(req.Model, str(body["model"])))
	shown := model
	if pre := strings.Trim(str(stored["prefix"]), "/ "); pre != "" {
		model = strings.TrimPrefix(model, pre+"/")
	}
	if model == "" {
		return nil, coded(400, "invalid_request", "The request names no model")
	}
	if !modelEnabled(stored, model) {
		// The wording matters: CPA reads "not available for your account" as
		// a model-support error, moves on to another account and cools down
		// only this model on this one.
		return nil, coded(400, "model_not_enabled", "model is not available for your account: "+shown+" is turned off in this Command Code account's model list")
	}
	c := &execCall{
		key: key, stored: stored, model: model, shown: shown, in: in, out: out, stream: stream,
		body: body, headers: headerOf(req.Headers), metadata: req.Metadata, zdr: boolOf(stored["zdr"]),
	}
	saved := ""
	if sub := savedSub(stored); sub != nil {
		saved = sub.Plan
	}
	plan := p.knownPlan(key, saved)
	if plan == "" {
		if sub := p.subscriptionNow(s, key, 3*time.Second); sub != nil {
			plan = sub.Plan
		}
	}
	eps := p.endpointsFor(model)
	switch {
	case p.isGo(key, plan):
		c.via = viaGenerate
	case in == "claude" && hasEndpoint(eps, "messages"):
		c.via = viaMessages
	case hasEndpoint(eps, "chat"):
		c.via = viaChat
	default:
		c.via = viaMessages
	}
	if c.via != viaGenerate && !bytes.Equal(req.OriginalRequest, req.Payload) {
		c.original = req.OriginalRequest
	}
	return c, nil
}

// forwardBetas are the client's Anthropic betas Command Code may take:
// none tied to Claude's own sign-in or client.
func forwardBetas(values []string) string {
	var keep []string
	for _, v := range values {
		for _, b := range strings.Split(v, ",") {
			b = strings.TrimSpace(b)
			if b == "" || strings.HasPrefix(b, "oauth-") || strings.HasPrefix(b, "claude-code-") {
				continue
			}
			keep = append(keep, b)
		}
	}
	return strings.Join(keep, ",")
}

// sanitizeClaude drops thinking without a signature (another model's,
// given back by the client), which Anthropic refuses; thinking is left off
// when the tool loop under way has none left.
func sanitizeClaude(body map[string]any) {
	messages := array(body["messages"])
	dropped := false
	for _, mv := range messages {
		m := object(mv)
		if str(m["role"]) != "assistant" {
			continue
		}
		blocks, ok := m["content"].([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(blocks))
		for _, b := range blocks {
			o := object(b)
			if str(o["type"]) == "thinking" && strings.TrimSpace(str(o["signature"])) == "" {
				dropped = true
				continue
			}
			kept = append(kept, b)
		}
		if len(kept) == 0 {
			kept = append(kept, map[string]any{"type": "text", "text": "."})
		}
		m["content"] = kept
	}
	if dropped {
		if th := object(body["thinking"]); th != nil && str(th["type"]) != "disabled" && !loopHasThinking(messages) {
			delete(body, "thinking")
		}
	}
}

// upstreamRequest is the request for the call's route.
func (p *pluginRuntime) upstreamRequest(c *execCall, noBeta bool) (string, http.Header, []byte) {
	srcBody := withoutBillingLine(c.body)
	if c.via == viaGenerate {
		chat := srcBody
		if c.in == "claude" {
			chat = messagesToChat(srcBody, c.model, true)
		}
		return generateURL, generateHeaders(c.key, p.session, c.zdr), encodeJSON(generateBody(chat, c.model, p.now()))
	}
	if c.sessionID == "" {
		c.sessionID = c.providerSessionID()
		c.original = nil
	}
	h := providerHeaders(c.key)
	h.Set(providerSessionHeader, c.sessionID)
	h.Set("Content-Type", "application/json")
	if c.stream {
		h.Set("Accept", "text/event-stream")
	}
	if c.zdr {
		h.Set("x-cmd-zdr", "1")
	}
	if c.via == viaMessages {
		var body map[string]any
		if c.in == "claude" {
			body, _ = clone(srcBody).(map[string]any)
			body["model"] = c.model
			sanitizeClaude(body)
			if c.stream {
				body["stream"] = true
			} else {
				delete(body, "stream")
			}
		} else {
			src, _ := clone(srcBody).(map[string]any)
			body = p.chatToMessages(src, c.model, c.stream)
		}
		h.Set("anthropic-version", firstNonEmpty(c.headers.Get("anthropic-version"), anthropicVersion))
		if !noBeta {
			if beta := forwardBetas(c.headers.Values("anthropic-beta")); beta != "" {
				h.Set("anthropic-beta", beta)
			}
		}
		return messagesURL, h, encodeJSON(body)
	}
	var body map[string]any
	if c.in == "openai" {
		body, _ = clone(srcBody).(map[string]any)
		body["model"] = c.model
	} else {
		body = messagesToChat(srcBody, c.model, c.stream)
	}
	p.providerBody(body, c.model)
	c.ownUsage = false
	if c.stream {
		body["stream"] = true
		so := object(body["stream_options"])
		if so == nil {
			so = map[string]any{}
			body["stream_options"] = so
		}
		if !boolOf(so["include_usage"]) {
			so["include_usage"] = true
			c.ownUsage = c.out == "openai"
		}
	} else {
		delete(body, "stream")
		delete(body, "stream_options")
	}
	return chatURL, h, encodeJSON(body)
}

// open sends the call upstream until Command Code takes it: once more with
// reasoning given back when a model asks for it, through /v1/generate
// when the Provider API turns a Go plan away, and without betas when they
// are refused.
func (p *pluginRuntime) open(s *requestScope, c *execCall) (*http.Response, error) {
	noBeta, askedOnce, goOnce := false, false, false
	for attempt := 0; attempt < 4; attempt++ {
		target, h, payload := p.upstreamRequest(c, noBeta)
		resp, err := s.do(s.ctx, http.MethodPost, target, h, payload)
		if err != nil {
			if s.ctx.Err() != nil {
				return nil, s.ctx.Err()
			}
			return nil, failure(502, "Command Code could not be reached: %v", err)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		_ = resp.Body.Close()
		text, status := string(raw), resp.StatusCode
		switch {
		case c.via == viaChat && status == 400 && !askedOnce && reasoningAskedRE.MatchString(text) && !p.wantsReasoning(c.model):
			askedOnce = true
			p.markAsked(c.model)
			continue
		case c.via != viaGenerate && !goOnce && goNoAPI.MatchString(text):
			goOnce = true
			p.markGo(c.key)
			c.via = viaGenerate
			continue
		case c.via == viaMessages && status == 400 && !noBeta && h.Get("anthropic-beta") != "" && strings.Contains(strings.ToLower(text), "beta"):
			noBeta = true
			continue
		case status == 401 && s.keyRefused(c.key):
			return nil, coded(401, "unauthorized", signedOut)
		}
		return nil, ccFailure(status, text)
	}
	return nil, failure(502, "Command Code refused the request")
}

// generateEvents are the events a /v1/generate reply starts with, read
// up to its first output so a refusal is still an HTTP error.
func generateEvents(body io.Reader) (*ndjsonReader, []map[string]any, error) {
	r := newNDJSONReader(body)
	var pending []map[string]any
	for len(pending) < 64 {
		l, err := r.next()
		if err == io.EOF {
			if len(pending) == 0 {
				return nil, nil, failure(502, "Command Code's reply ended before it began")
			}
			return r, pending, nil
		}
		if err != nil {
			return nil, nil, failure(502, "Command Code's reply broke off: %v", err)
		}
		switch str(l["type"]) {
		case "error":
			return nil, nil, streamError(firstPresent(l["error"], l["message"], l))
		case "text-delta", "reasoning-delta", "tool-call", "finish", "abort":
			return r, append(pending, l), nil
		}
		pending = append(pending, l)
	}
	return r, pending, nil
}

func (p *pluginRuntime) execute(s *requestScope, req rpcRequest) (any, error) {
	c, err := p.prepare(s, req, false)
	if err != nil {
		return nil, err
	}
	resp, err := p.open(s, c)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var payload []byte
	if c.via == viaGenerate {
		r, pending, err := generateEvents(resp.Body)
		if err != nil {
			return nil, err
		}
		agg := newChatAggregator(c.shown, p.now().Unix())
		if err := p.pumpGenerate(r, pending, agg, c.shown); err != nil {
			return nil, err
		}
		reply := agg.result()
		if c.out == "claude" {
			payload = encodeJSON(chatToMessage(reply, c.shown))
		} else {
			payload = encodeJSON(reply)
		}
	} else {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWireBytes))
		if err != nil {
			return nil, failure(502, "Command Code's reply broke off: %v", err)
		}
		obj, jerr := jsonObject(raw)
		if jerr != nil || obj == nil {
			return nil, failure(502, "Command Code sent a reply that is not JSON: %s", truncateRunes(string(raw), 200))
		}
		if obj["error"] != nil && obj["choices"] == nil && obj["content"] == nil {
			return nil, ccFailure(502, string(raw))
		}
		switch {
		case c.via == viaChat && c.out == "claude":
			payload = encodeJSON(chatToMessage(obj, c.shown))
		case c.via == viaMessages && c.out == "openai":
			payload = encodeJSON(p.messageToChat(obj, c.shown))
		default:
			payload = raw
		}
	}
	return map[string]any{"Payload": payload, "Headers": map[string][]string{"Content-Type": {"application/json"}}}, nil
}

func (p *pluginRuntime) executeStream(s *requestScope, req rpcRequest) (any, error) {
	if req.StreamID == "" {
		return nil, coded(400, "invalid_request", "CPA gave no stream for the reply")
	}
	c, err := p.prepare(s, req, true)
	if err != nil {
		return nil, err
	}
	resp, err := p.open(s, c)
	if err != nil {
		return nil, err
	}
	var r *ndjsonReader
	var pending []map[string]any
	if c.via == viaGenerate {
		if r, pending, err = generateEvents(resp.Body); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
	}
	em := &emitter{s: s, id: req.StreamID}
	go func() {
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = failure(500, "Command Code plugin failed: %v", rec)
			}
			_ = resp.Body.Close()
			em.close(err)
			s.close()
		}()
		var out chatOut = &openaiOut{em: em}
		if c.out == "claude" {
			out = newClaudeOut(em, c.shown)
		}
		switch {
		case c.via == viaGenerate:
			err = p.pumpGenerate(r, pending, out, c.shown)
		case c.via == viaMessages && c.out == "claude":
			err = pumpRawSSE(resp.Body, em)
		case c.via == viaMessages:
			err = p.pumpClaudeSSE(resp.Body, out, c.shown)
		default:
			err = pumpChatSSE(resp.Body, out, c.ownUsage)
		}
	}()
	return map[string]any{"headers": map[string][]string{"Content-Type": {"text/event-stream"}, "Cache-Control": {"no-cache"}}}, nil
}
