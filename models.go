package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ccModel is a model as the plugin lists it.
type ccModel struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Context   int64    `json:"context"`
	Images    bool     `json:"images"`
	Efforts   []string `json:"efforts,omitempty"`
	Endpoints []string `json:"endpoints,omitempty"`
	Created   int64    `json:"created,omitempty"`
	Free      bool     `json:"free,omitempty"`
}

type liveSeen struct {
	endpoints map[string][]string
	at        time.Time
}

// claudeSpec mirrors CPA's own registry for Command Code's Claude models,
// so CPA's thinking pipeline treats them exactly as its Claude provider.
type claudeSpec struct {
	levels      []string
	min, max    int
	zero        bool
	dynamic     bool
	disableType string
	ctx, maxOut int64
}

var claudeSpecs = map[string]claudeSpec{
	"claude-sonnet-5-5":         {levels: eff5, zero: true, dynamic: true, disableType: "between_tools", ctx: 1_000_000, maxOut: 128_000},
	"claude-sonnet-5":           {levels: eff5, zero: true, dynamic: true, ctx: 1_000_000, maxOut: 128_000},
	"claude-sonnet-4-6":         {levels: []string{"low", "medium", "high", "max"}, min: 1024, max: 128_000, zero: true, ctx: 200_000, maxOut: 64_000},
	"claude-fable-5-1":          {levels: eff5, zero: false, dynamic: true, ctx: 1_000_000, maxOut: 128_000},
	"claude-fable-5":            {levels: eff5, zero: false, dynamic: true, ctx: 1_000_000, maxOut: 128_000},
	"claude-opus-5-5":           {levels: eff5, zero: false, dynamic: true, ctx: 1_000_000, maxOut: 128_000},
	"claude-opus-5":             {levels: eff5, zero: true, dynamic: true, ctx: 1_000_000, maxOut: 128_000},
	"claude-opus-4-8":           {levels: eff5, zero: true, dynamic: true, ctx: 1_000_000, maxOut: 128_000},
	"claude-opus-4-7":           {levels: eff5, zero: true, dynamic: true, ctx: 1_000_000, maxOut: 128_000},
	"claude-haiku-4-5-20251001": {min: 1024, max: 128_000, zero: true, ctx: 200_000, maxOut: 64_000},
}

var googleRE = regexp.MustCompile(`(?i)^google/|(?:^|/)gemini`)

func isClaude(id string) bool {
	return strings.HasPrefix(strings.ToLower(id), "claude-") || strings.HasPrefix(id, "anthropic/")
}

func isGoogle(id string) bool { return googleRE.MatchString(id) }

func providerHeaders(key string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+key)
	h.Set("x-api-key", key)
	h.Set("Accept", "application/json")
	h.Set("User-Agent", "node")
	return h
}

func endpointsOf(v any) []string {
	var out []string
	for _, e := range array(v) {
		s := strings.TrimSuffix(strings.TrimSpace(str(e)), "/")
		s = strings.TrimPrefix(s, "/v1")
		switch s {
		case "/chat/completions":
			out = append(out, "chat")
		case "/messages":
			out = append(out, "messages")
		case "/responses":
			out = append(out, "responses")
		}
	}
	return out
}

func hasEndpoint(list []string, e string) bool {
	for _, x := range list {
		if x == e {
			return true
		}
	}
	return false
}

// rememberEndpoints keeps the APIs each model is served on, for routing.
func (p *pluginRuntime) rememberEndpoints(models []ccModel) {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	seen := p.live[""]
	if seen.endpoints == nil {
		seen.endpoints = make(map[string][]string)
	}
	for _, m := range models {
		if len(m.Endpoints) > 0 {
			seen.endpoints[m.ID] = m.Endpoints
		}
	}
	seen.at = p.now()
	p.live[""] = seen
}

// endpointsFor is the APIs a model is served on: as the list said, else its
// Claude models on /messages and the rest on chat completions.
func (p *pluginRuntime) endpointsFor(model string) []string {
	p.cmu.Lock()
	eps := p.live[""].endpoints[model]
	p.cmu.Unlock()
	if len(eps) > 0 {
		return eps
	}
	if isClaude(model) {
		return []string{"messages"}
	}
	return []string{"chat"}
}

// fetchLiveModels is the Provider API's list with the key.
func (s *requestScope) fetchLiveModels(key string) ([]ccModel, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	status, _, raw, err := s.send(ctx, http.MethodGet, providerBase+"/models", providerHeaders(key), nil, 16<<20)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		msg := fmt.Sprintf("models: %d %s", status, http.StatusText(status))
		if detail := listError(raw); detail != "" {
			msg += " (" + detail + ")"
		}
		return nil, &statusError{status: status, msg: msg}
	}
	body, err := jsonObject(raw)
	if err != nil {
		return nil, failure(502, "models: not a model list")
	}
	var out []ccModel
	for _, row := range array(body["data"]) {
		r := object(row)
		id := str(r["id"])
		if id == "" {
			continue
		}
		m := ccModel{ID: id, Endpoints: endpointsOf(r["supported_endpoints"]), Created: intOf(r["created"])}
		known, okKnown := defaultModelSpec(id)
		table, okTable := goModelSpec(id)
		if in := array(object(r["modalities"])["input"]); in != nil {
			for _, x := range in {
				if str(x) == "image" {
					m.Images = true
				}
			}
		} else if okKnown {
			m.Images = known.Images
		} else if okTable {
			m.Images = table.Images
		} else {
			m.Images = isClaude(id)
		}
		name := str(r["name"])
		switch {
		case name != "" && name != id:
			m.Name = name
		case str(r["display_name"]) != "":
			m.Name = str(r["display_name"])
		case okKnown:
			m.Name = known.Name
		case okTable:
			m.Name = table.Name
		default:
			m.Name = id
		}
		m.Context = intOf(r["context_length"])
		if m.Context <= 0 {
			switch {
			case okKnown:
				m.Context = known.Context
			case okTable:
				m.Context = table.Context
			}
		}
		if inSet(thinkOff, id) {
			m.Efforts = offEfforts
		} else if okTable {
			m.Efforts = table.Efforts
		}
		m.Free = inSet(freeModels, id)
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, failure(502, "models: an empty list")
	}
	return out, nil
}

var (
	drawsWords = []string{"image", "imagen", "imagine", "dall-e", "flux", "seedream", "cogview", "stable-diffusion", "sdxl", "wanx", "kolors", "hidream"}
	notText    = []string{"embed", "-tts", "image", "audio", "-live", "robotics", "computer-use", "deep-research", "transcribe", "realtime", "moderation", "whisper", "dall-e", "sora"}
)

// fetchGoModels is the Go plan's list: the Provider API's list asked
// without a key, less what Go is refused, decorated from the CLI's table.
// An account with credits beyond the plan's (open) is let every model.
func (s *requestScope) fetchGoModels(open bool) ([]ccModel, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("User-Agent", "node")
	status, _, raw, err := s.send(ctx, http.MethodGet, providerBase+"/models", h, nil, 16<<20)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		msg := fmt.Sprintf("%s/models: %d %s", providerBase, status, http.StatusText(status))
		if detail := listError(raw); detail != "" {
			msg += " (" + detail + ")"
		}
		return nil, &statusError{status: 502, msg: msg}
	}
	body, err := jsonObject(raw)
	if err != nil {
		return nil, failure(502, "%s/models: not a model list", providerBase)
	}
	rows := array(body["data"])
	if len(rows) == 0 {
		rows = array(body["models"])
	}
	var listed []ccModel
	for _, row := range rows {
		r := object(row)
		id := firstNonEmpty(str(r["id"]), str(r["name"]))
		low := strings.ToLower(id)
		if id == "" || containsAny(low, drawsWords...) || containsAny(id, notText...) {
			continue
		}
		var input *bool
		if in := array(object(r["modalities"])["input"]); in != nil {
			v := false
			for _, x := range in {
				if str(x) == "image" {
					v = true
				}
			}
			input = &v
		}
		ctxLen := intOf(r["context_length"])
		if ctxLen < 0 {
			ctxLen = 0
		}
		m := ccModel{ID: id, Name: firstNonEmpty(str(r["display_name"]), id), Context: ctxLen, Endpoints: endpointsOf(r["supported_endpoints"]), Created: intOf(r["created"])}
		if input != nil {
			m.Images = *input
		}
		k, ok := goModelSpec(id)
		if !ok {
			if i := strings.LastIndex(id, "/"); i >= 0 {
				k, ok = goModelSpec(id[i+1:])
			}
		}
		if ok {
			if m.Name == id {
				m.Name = k.Name
			}
			m.Efforts = k.Efforts
			if input == nil {
				m.Images = k.Images
			}
			if m.Context == 0 {
				m.Context = k.Context
			}
		}
		m.Free = inSet(freeModels, id)
		listed = append(listed, m)
	}
	if len(listed) == 0 {
		return nil, failure(502, "%s/models: no models listed", providerBase)
	}
	if open {
		return listed, nil
	}
	var out []ccModel
	for _, m := range listed {
		if !goRefused(m.ID) {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, failure(502, "Command Code listed no models for the Go plan")
	}
	return out, nil
}

func specModels(list []modelSpec, keep func(string) bool) []ccModel {
	var out []ccModel
	for _, m := range list {
		if keep != nil && !keep(m.ID) {
			continue
		}
		eps := []string{"chat"}
		if isClaude(m.ID) {
			eps = []string{"messages"}
		}
		out = append(out, ccModel{ID: m.ID, Name: m.Name, Context: m.Context, Images: m.Images, Efforts: m.Efforts, Endpoints: eps, Free: inSet(freeModels, m.ID)})
	}
	return out
}

// planModelsFor is the account's model list, as the plugin's provider.models
// hook has it: Go's list on Go, else the Provider API's list less what the
// plan refuses (every model when the account has credits beyond the plan's).
func (p *pluginRuntime) planModelsFor(s *requestScope, stored map[string]any) ([]ccModel, string, error) {
	key := keyOf(stored)
	if key == "" {
		return specModels(defaultModels, nil), "", nil
	}
	plan := p.knownPlan(key, str(stored["plan"]))
	if plan == "" {
		if sub := p.subscriptionNow(s, key, 9*time.Second); sub != nil {
			plan = sub.Plan
		}
	}
	extra, okExtra := p.knownExtra(key)
	if !okExtra {
		if c, err := s.accountJSON("/alpha/billing/credits", key, 5*time.Second); err == nil {
			extra = hasExtra(c)
			p.rememberExtra(key, extra)
		}
	}
	keep := func(id string) bool { return extra || !refuses(plan, id) }
	if plan == "Go" || p.isGo(key, plan) {
		list, err := s.fetchGoModels(extra)
		if err != nil {
			list = specModels(goModels, func(id string) bool { return extra || !goRefused(id) })
		}
		p.rememberEndpoints(list)
		return list, "Go", err
	}
	list, err := s.fetchLiveModels(key)
	if err != nil && goNoAPI.MatchString(err.Error()) {
		p.markGo(key)
		goList, goErr := s.fetchGoModels(extra)
		if goErr != nil {
			goList = specModels(goModels, func(id string) bool { return extra || !goRefused(id) })
		}
		p.rememberEndpoints(goList)
		return goList, "Go", goErr
	}
	if err != nil {
		return specModels(defaultModels, keep), plan, err
	}
	p.rememberEndpoints(list)
	var out []ccModel
	for _, m := range list {
		if keep(m.ID) && (hasEndpoint(m.Endpoints, "chat") || hasEndpoint(m.Endpoints, "messages") || len(m.Endpoints) == 0) {
			out = append(out, m)
		}
	}
	return out, plan, nil
}

func modelInfo(m ccModel) map[string]any {
	mods := []string{"text"}
	if m.Images {
		mods = append(mods, "image")
	}
	name := firstNonEmpty(m.Name, m.ID)
	info := map[string]any{
		"ID":                         m.ID,
		"Object":                     "model",
		"Created":                    m.Created,
		"OwnedBy":                    "command-code",
		"Type":                       providerID,
		"Name":                       m.ID,
		"DisplayName":                name,
		"Description":                "Command Code · " + name,
		"ContextLength":              m.Context,
		"InputTokenLimit":            m.Context,
		"SupportedGenerationMethods": []string{"chat"},
		"SupportedInputModalities":   mods,
		"SupportedOutputModalities":  []string{"text"},
		"SupportedParameters":        []string{"tools", "tool_choice", "temperature", "top_p", "max_tokens", "stop", "reasoning_effort"},
	}
	if spec, ok := claudeSpecs[m.ID]; ok {
		info["Thinking"] = map[string]any{
			"Min": spec.min, "Max": spec.max, "ZeroAllowed": spec.zero, "DynamicAllowed": spec.dynamic,
			"DisableType": spec.disableType, "Levels": spec.levels,
		}
		info["MaxCompletionTokens"] = spec.maxOut
		info["OutputTokenLimit"] = spec.maxOut
		if m.Context == 0 {
			info["ContextLength"] = spec.ctx
			info["InputTokenLimit"] = spec.ctx
		}
	} else {
		// CPA passes the client's reasoning settings through untouched for
		// user-defined models; the plugin fits them to the model itself.
		info["UserDefined"] = true
	}
	return info
}

// modelsForAuth is what CPA registers for an account: its plan's models, or
// only the ones picked in the panel when its file says model_mode "selected".
func (p *pluginRuntime) modelsForAuth(s *requestScope, req rpcRequest) (any, error) {
	stored := storedOf(req)
	list, _, _ := p.planModelsFor(s, stored)
	pick := modelChoice(stored)
	infos := make([]map[string]any, 0, len(list))
	for _, m := range list {
		if pick != nil && !pick[m.ID] {
			continue
		}
		infos = append(infos, modelInfo(m))
	}
	return map[string]any{"Provider": providerID, "Models": infos}, nil
}

// An account's model choice lives in its file: model_mode "selected" with
// enabled_models, or every model (no model_mode, or "all"). IDs are the
// plugin's own, before CPA adds the account's prefix.
const (
	modelModeAll      = "all"
	modelModeSelected = "selected"
	maxEnabledModels  = 1000
)

var modelIDShape = regexp.MustCompile(`^[\x21-\x7e]{1,200}$`)

func modelModeOf(stored map[string]any) string {
	if str(stored["model_mode"]) == modelModeSelected {
		return modelModeSelected
	}
	return modelModeAll
}

// modelChoice is the set of models an account offers; nil means all of them.
func modelChoice(stored map[string]any) map[string]bool {
	if modelModeOf(stored) != modelModeSelected {
		return nil
	}
	set := map[string]bool{}
	for _, id := range stringsOf(stored["enabled_models"]) {
		set[id] = true
	}
	return set
}

// modelEnabled is the executor's last check of an account's choice, for a
// request that reaches it before CPA's model list catches up. A reasoning
// suffix such as "(high)" belongs to the model it follows.
func modelEnabled(stored map[string]any, model string) bool {
	pick := modelChoice(stored)
	if pick == nil || pick[model] {
		return true
	}
	if i := strings.LastIndex(model, "("); i > 0 && strings.HasSuffix(model, ")") {
		return pick[strings.TrimSpace(model[:i])]
	}
	return false
}

// stringsOf reads a list of strings, as decoded JSON or as set in Go.
func stringsOf(v any) []string {
	out := []string{}
	switch t := v.(type) {
	case []string:
		for _, s := range t {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, x := range t {
			if s := strings.TrimSpace(str(x)); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// cleanModelIDs checks the panel's list of picked models.
func cleanModelIDs(v any) ([]string, error) {
	list, ok := v.([]any)
	if !ok && v != nil {
		return nil, coded(400, "bad_enabled_models", "enabled_models must be a list of model IDs")
	}
	seen := map[string]bool{}
	out := []string{}
	for _, x := range list {
		text, isText := x.(string)
		if !isText {
			return nil, coded(400, "bad_enabled_models", "enabled_models must be a list of model IDs")
		}
		id := strings.TrimSpace(text)
		if id == "" || seen[id] {
			continue
		}
		if !modelIDShape.MatchString(id) {
			return nil, coded(400, "bad_enabled_models", "That is not a model ID: "+truncateRunes(id, 60))
		}
		if len(out) == maxEnabledModels {
			return nil, coded(400, "bad_enabled_models", fmt.Sprintf("At most %d models can be picked", maxEnabledModels))
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}
