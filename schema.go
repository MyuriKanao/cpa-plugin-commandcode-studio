package main

import (
	"net/url"
	"regexp"
	"strings"
)

// ---- Google tool schemas ------------------------------------------------------
// Google's models refuse a $ref that is not a "#/$defs/x" reference: such a
// $ref is written out in place, with the notes beside it kept. A ref already
// being written out above it (a loop) becomes its target's type alone, and so
// does one 32 deep. A ref that names nothing is left as it came.

var (
	defRef      = regexp.MustCompile(`^#/(?:\$defs|definitions)/[^/]+$`)
	schemaMaps  = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
	schemaOne   = []string{"items", "additionalProperties", "contains", "propertyNames", "not", "if", "then", "else", "unevaluatedProperties", "unevaluatedItems", "contentSchema", "additionalItems"}
	schemaLists = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
)

func pointerTarget(root any, ref string) (any, bool) {
	if ref != "#" && !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	cur := root
	if ref == "#" {
		return cur, true
	}
	for _, tok := range strings.Split(ref, "/")[1:] {
		if dec, err := url.PathUnescape(tok); err == nil {
			tok = dec
		}
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := m[tok]
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func googleSchema(schema any) any {
	if _, ok := schema.(map[string]any); !ok {
		if _, isList := schema.([]any); !isList {
			return schema
		}
	}
	if !strings.Contains(string(encodeJSON(schema)), `"$ref"`) {
		return schema
	}
	root := schema
	var walk func(s any, open []string, depth int) any
	walk = func(s any, open []string, depth int) any {
		switch t := s.(type) {
		case []any:
			out := make([]any, len(t))
			for i, v := range t {
				out[i] = walk(v, open, depth)
			}
			return out
		case map[string]any:
			if ref, ok := t["$ref"].(string); ok {
				_, exists := pointerTarget(root, ref)
				if !(defRef.MatchString(ref) && exists) {
					target, _ := pointerTarget(root, ref)
					if tm, isObj := target.(map[string]any); isObj {
						notes := make(map[string]any, len(t))
						for k, v := range t {
							if k != "$ref" {
								notes[k] = v
							}
						}
						loop := false
						for _, o := range open {
							if o == ref {
								loop = true
							}
						}
						if loop || depth >= 32 {
							if typ, isStr := tm["type"].(string); isStr {
								notes["type"] = typ
							}
							return notes
						}
						merged := make(map[string]any, len(tm)+len(notes))
						for k, v := range tm {
							merged[k] = v
						}
						for k, v := range notes {
							merged[k] = v
						}
						next := append(append([]string{}, open...), ref)
						return walk(merged, next, depth+1)
					}
				}
			}
			out := make(map[string]any, len(t))
			for k, v := range t {
				out[k] = v
			}
			for _, k := range schemaMaps {
				if m, ok := out[k].(map[string]any); ok {
					mm := make(map[string]any, len(m))
					for n, v := range m {
						mm[n] = walk(v, open, depth)
					}
					out[k] = mm
				}
			}
			for _, k := range schemaOne {
				switch out[k].(type) {
				case map[string]any, []any:
					out[k] = walk(out[k], open, depth)
				}
			}
			for _, k := range schemaLists {
				if l, ok := out[k].([]any); ok {
					out[k] = walk(l, open, depth)
				}
			}
			return out
		}
		return s
	}
	return walk(schema, nil, 0)
}

// ---- reasoning efforts --------------------------------------------------------

var effortRank = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}

func rankOf(e string) int {
	for i, r := range effortRank {
		if r == e {
			return i
		}
	}
	return -1
}

func hasLevel(levels []string, e string) bool {
	for _, l := range levels {
		if l == e {
			return true
		}
	}
	return false
}

// fitEffort is the level of levels nearest the one asked, the higher on a
// tie; ultra is max where the model has no ultra.
func fitEffort(want string, levels []string) string {
	if want == "ultra" && !hasLevel(levels, "ultra") {
		want = "max"
	}
	if len(levels) == 0 || hasLevel(levels, want) {
		return want
	}
	w := rankOf(want)
	if w < 0 {
		return want
	}
	best, bestDist := "", 1<<30
	for _, l := range levels {
		r := rankOf(l)
		if r <= 0 {
			continue
		}
		d := r - w
		if d < 0 {
			d = -d
		}
		if d < bestDist || (d == bestDist && r > rankOf(best)) {
			best, bestDist = l, d
		}
	}
	if best == "" {
		return want
	}
	return best
}

// ---- chat bodies for the Provider API -----------------------------------------

func (p *pluginRuntime) wantsReasoning(model string) bool {
	if reasoningBackRE.MatchString(model) {
		return true
	}
	p.cmu.Lock()
	defer p.cmu.Unlock()
	return p.asked[model]
}

func (p *pluginRuntime) markAsked(model string) {
	p.cmu.Lock()
	p.asked[model] = true
	p.cmu.Unlock()
}

// withReasoningBack gives every assistant message its reasoning back in
// reasoning_content, "." where it had none.
func withReasoningBack(body map[string]any) bool {
	changed := false
	for _, mv := range array(body["messages"]) {
		m := object(mv)
		if m == nil || str(m["role"]) != "assistant" {
			continue
		}
		if strings.TrimSpace(str(m["reasoning_content"])) != "" {
			continue
		}
		thought := str(m["reasoning"])
		if strings.TrimSpace(thought) == "" {
			thought = noThought
		}
		m["reasoning_content"] = thought
		delete(m, "reasoning")
		changed = true
	}
	return changed
}

// providerBody shapes a chat completion for the Provider API: reasoning back
// for the models that want it, off sent as the model takes it, and Google's
// tool schemas without the refs it refuses.
func (p *pluginRuntime) providerBody(body map[string]any, model string) {
	if p.wantsReasoning(model) {
		withReasoningBack(body)
	}
	effort := strings.ToLower(strings.TrimSpace(str(body["reasoning_effort"])))
	if effort == "none" || effort == "off" {
		if inSet(thinkOff, model) {
			body["reasoning_effort"] = "off"
		} else {
			delete(body, "reasoning_effort")
		}
	}
	if isGoogle(model) {
		for _, tv := range array(body["tools"]) {
			fn := object(object(tv)["function"])
			if fn != nil && fn["parameters"] != nil {
				fn["parameters"] = googleSchema(fn["parameters"])
			}
		}
	}
}

// ---- message helpers ----------------------------------------------------------

// textOf is a message content's text: the string, or its text parts joined.
func textOf(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var b strings.Builder
		for _, part := range t {
			pm := object(part)
			if pm == nil {
				if s, ok := part.(string); ok {
					b.WriteString(s)
				}
				continue
			}
			typ := str(pm["type"])
			if typ == "text" || typ == "input_text" || typ == "output_text" || (typ == "" && pm["text"] != nil) {
				b.WriteString(str(pm["text"]))
			}
		}
		return b.String()
	}
	return ""
}

// parseArgs is a tool call's arguments as an object.
func parseArgs(v any) map[string]any {
	switch t := v.(type) {
	case map[string]any:
		return t
	case string:
		if strings.TrimSpace(t) == "" {
			return map[string]any{}
		}
		if m, err := jsonObject([]byte(t)); err == nil {
			return m
		}
	}
	return map[string]any{}
}

func imageURLOf(part map[string]any) string {
	switch t := part["image_url"].(type) {
	case string:
		return t
	case map[string]any:
		return str(t["url"])
	}
	return ""
}

// dataURL splits "data:<mime>;base64,<data>".
func dataURL(u string) (mime, data string, ok bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	rest := u[5:]
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", false
	}
	meta := rest[:comma]
	if !strings.HasSuffix(meta, ";base64") {
		return "", "", false
	}
	return strings.TrimSuffix(meta, ";base64"), rest[comma+1:], true
}
