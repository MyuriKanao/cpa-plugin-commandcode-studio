package main

import (
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ---- Google tool schemas ------------------------------------------------------
// Google's models refuse a $ref that is not a "#/$defs/x" reference: such a
// $ref is written out in place, with the notes beside it kept. A ref already
// being written out above it (a loop) becomes its target's type alone, and so
// does one 32 deep. A ref that names nothing is left as it came. Then a loop
// of "#/$defs/x" refs through required fields (Vertex 400 "ref loops are only
// supported if they include optional or nullable property values") is broken
// the least it can be.

var (
	defRef      = regexp.MustCompile(`^#/(?:\$defs|definitions)/[^/]+$`)
	schemaMaps  = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
	schemaOne   = []string{"items", "additionalProperties", "contains", "propertyNames", "not", "if", "then", "else", "unevaluatedProperties", "unevaluatedItems", "contentSchema", "additionalItems"}
	schemaLists = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
	schemaKind  = buildSchemaKind()

	maybeSurrogateRE = regexp.MustCompile(`\\[ux]`)
	surrogateRE      = regexp.MustCompile(`\\\\|\\u(?:[dD][89a-fA-F][0-9a-fA-F]{2}|\{0*[dD][89a-fA-F][0-9a-fA-F]{2}\})|\\x\{0*[dD][89a-fA-F][0-9a-fA-F]{2}\}`)

	billingLineRE = regexp.MustCompile(`^x-anthropic-billing-header:[^\n]*(?:\n|$)`)

	refUnions  = []string{"anyOf", "oneOf", "allOf"}
	refPassOne = []string{"not", "if", "then", "else", "contains", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "additionalItems", "contentSchema"}
	refPassMap = []string{"dependentSchemas"}
	refDefs    = []string{"$defs", "definitions"}
)

func buildSchemaKind() map[string]string {
	m := make(map[string]string, len(schemaMaps)+len(schemaOne)+len(schemaLists))
	for _, k := range schemaMaps {
		m[k] = "map"
	}
	for _, k := range schemaOne {
		m[k] = "one"
	}
	for _, k := range schemaLists {
		m[k] = "list"
	}
	return m
}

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
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[tok]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(node) || strconv.Itoa(idx) != tok {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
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
	res := walk(schema, nil, 0)
	if m, ok := res.(map[string]any); ok {
		fixed, _ := breakRefLoops(m)
		return fixed
	}
	return res
}

// ---- Vertex $ref loop breaking ------------------------------------------------

type refStepKind int

const (
	refStepPass       refStepKind = -1
	refStepRequired   refStepKind = 0
	refStepMinItems   refStepKind = 1
	refStepAdditional refStepKind = 2
	refStepRef        refStepKind = 3
)

type refLoopStep struct {
	to   map[string]any
	kind refStepKind
	fix  func()
}

func mapPtr(m map[string]any) uintptr {
	return reflect.ValueOf(m).Pointer()
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isNullType(s map[string]any) bool {
	if s == nil {
		return false
	}
	if str(s["type"]) == "null" {
		return true
	}
	switch t := s["type"].(type) {
	case []any:
		for _, v := range t {
			if str(v) == "null" {
				return true
			}
		}
	case []string:
		for _, v := range t {
			if v == "null" {
				return true
			}
		}
	}
	return false
}

func isNullableSchema(s map[string]any) bool {
	if s == nil {
		return false
	}
	if b, ok := s["nullable"].(bool); ok && b {
		return true
	}
	if isNullType(s) {
		return true
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		for _, v := range array(s[k]) {
			if isNullType(object(v)) {
				return true
			}
		}
	}
	return false
}

func requiredSet(v any) map[string]bool {
	out := map[string]bool{}
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok {
				out[s] = true
			}
		}
	case []string:
		for _, s := range t {
			out[s] = true
		}
	}
	return out
}

func removeRequired(s map[string]any, key string) {
	switch t := s["required"].(type) {
	case []any:
		rest := make([]any, 0, len(t))
		for _, x := range t {
			if rs, ok := x.(string); ok && rs == key {
				continue
			}
			rest = append(rest, x)
		}
		if len(rest) > 0 {
			s["required"] = rest
		} else {
			delete(s, "required")
		}
	case []string:
		rest := make([]string, 0, len(t))
		for _, rs := range t {
			if rs == key {
				continue
			}
			rest = append(rest, rs)
		}
		if len(rest) > 0 {
			s["required"] = rest
		} else {
			delete(s, "required")
		}
	}
}

func refLoopSteps(root, s map[string]any) []refLoopStep {
	var out []refLoopStep
	add := func(to map[string]any, kind refStepKind, fix func()) {
		if to != nil {
			out = append(out, refLoopStep{to: to, kind: kind, fix: fix})
		}
	}
	if ref, ok := s["$ref"].(string); ok {
		if t, exists := pointerTarget(root, ref); exists {
			add(object(t), refStepRef, func() { delete(s, "$ref") })
		}
	}
	if props := object(s["properties"]); props != nil {
		req := requiredSet(s["required"])
		for _, k := range sortedKeys(props) {
			v := object(props[k])
			if !req[k] || isNullableSchema(v) {
				continue
			}
			key := k
			add(v, refStepRequired, func() { removeRequired(s, key) })
		}
	}
	if isJSONNumber(s["minItems"]) {
		if minItems, ok := num(s["minItems"]); ok && minItems > 0 {
			drop := func() { delete(s, "minItems") }
			if it := object(s["items"]); it != nil {
				add(it, refStepMinItems, drop)
			}
			for _, key := range []string{"items", "prefixItems"} {
				for i, v := range array(s[key]) {
					if float64(i) < minItems {
						add(object(v), refStepMinItems, drop)
					}
				}
			}
		}
	}
	if ap := object(s["additionalProperties"]); ap != nil {
		add(ap, refStepAdditional, func() { delete(s, "additionalProperties") })
	}
	if pp := object(s["patternProperties"]); pp != nil {
		for _, k := range sortedKeys(pp) {
			pat := k
			add(object(pp[k]), refStepAdditional, func() {
				delete(pp, pat)
				if len(pp) == 0 {
					delete(s, "patternProperties")
				}
			})
		}
	}
	for _, k := range refUnions {
		for _, v := range array(s[k]) {
			add(object(v), refStepPass, nil)
		}
	}
	for _, k := range refPassOne {
		add(object(s[k]), refStepPass, nil)
	}
	for _, k := range refPassMap {
		if m := object(s[k]); m != nil {
			for _, nk := range sortedKeys(m) {
				add(object(m[nk]), refStepPass, nil)
			}
		}
	}
	return out
}

func allSchemas(root map[string]any) []map[string]any {
	var all []map[string]any
	seen := map[uintptr]bool{}
	mapKeys := append(append([]string{"properties", "patternProperties"}, refPassMap...), refDefs...)
	oneKeys := append([]string{"items", "additionalProperties"}, refPassOne...)
	listKeys := append([]string{"items", "prefixItems"}, refUnions...)
	var walk func(s map[string]any)
	walk = func(s map[string]any) {
		if s == nil {
			return
		}
		id := mapPtr(s)
		if seen[id] {
			return
		}
		seen[id] = true
		all = append(all, s)
		for _, k := range mapKeys {
			if m := object(s[k]); m != nil {
				for _, nk := range sortedKeys(m) {
					walk(object(m[nk]))
				}
			}
		}
		for _, k := range oneKeys {
			walk(object(s[k]))
		}
		for _, k := range listKeys {
			for _, v := range array(s[k]) {
				walk(object(v))
			}
		}
	}
	walk(root)
	return all
}

func findRefLoop(root map[string]any) []refLoopStep {
	state := map[uintptr]int{} // 1 = on path, 2 = done
	at := map[uintptr]int{}
	var path []refLoopStep
	var visit func(s map[string]any) []refLoopStep
	visit = func(s map[string]any) []refLoopStep {
		id := mapPtr(s)
		state[id] = 1
		at[id] = len(path)
		for _, step := range refLoopSteps(root, s) {
			tid := mapPtr(step.to)
			st := state[tid]
			if st == 1 {
				return append(append([]refLoopStep(nil), path[at[tid]:]...), step)
			}
			if st == 2 {
				continue
			}
			path = append(path, step)
			if loop := visit(step.to); len(loop) > 0 {
				return loop
			}
			path = path[:len(path)-1]
		}
		state[id] = 2
		delete(at, id)
		return nil
	}
	for _, s := range allSchemas(root) {
		if state[mapPtr(s)] != 0 {
			continue
		}
		if loop := visit(s); len(loop) > 0 {
			return loop
		}
	}
	return nil
}

// breakRefLoops breaks each $ref loop Vertex rejects with the minimal change
// (required -> minItems -> additionalProperties/patternProperties -> $ref).
// The input schema is never mutated.
func breakRefLoops(schema map[string]any) (map[string]any, bool) {
	if schema == nil || !strings.Contains(string(encodeJSON(schema)), `"$ref"`) {
		return schema, false
	}
	if len(findRefLoop(schema)) == 0 {
		return schema, false
	}
	copied, _ := clone(schema).(map[string]any)
	for i := 0; i < 10000; i++ {
		loop := findRefLoop(copied)
		if len(loop) == 0 {
			break
		}
		var pick *refLoopStep
		for j := len(loop) - 1; j >= 0; j-- {
			step := &loop[j]
			if step.kind == refStepPass {
				continue
			}
			if pick == nil || step.kind < pick.kind {
				pick = step
			}
		}
		if pick == nil {
			break
		}
		pick.fix()
	}
	return copied, true
}

// ---- surrogate regex pattern stripping ----------------------------------------

func hasRawSurrogate(s string) bool {
	for i := 0; i+2 < len(s); i++ {
		if s[i] == 0xed && s[i+1] >= 0xa0 && s[i+1] <= 0xbf && s[i+2] >= 0x80 && s[i+2] <= 0xbf {
			return true
		}
	}
	return false
}

func namesSurrogate(p string) bool {
	if hasRawSurrogate(p) {
		return true
	}
	if !maybeSurrogateRE.MatchString(p) {
		return false
	}
	for _, m := range surrogateRE.FindAllString(p, -1) {
		if m != `\\` {
			return true
		}
	}
	return false
}

func shallowCopyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// noSurrogatePatterns drops every JSON Schema "pattern" keyword that names a
// UTF-16 surrogate (which Command Code rejects with 400). Properties named
// "pattern" and non-schema data (enum, default, examples) are untouched, and
// the input is copied only where something changes.
func noSurrogatePatterns(schema any) any {
	var walk func(s any) (any, bool)
	walkSlice := func(s []any) ([]any, bool) {
		out := s
		changed := false
		for i, item := range s {
			v, ch := walk(item)
			if ch {
				if !changed {
					changed = true
					out = append([]any(nil), s...)
				}
				out[i] = v
			}
		}
		return out, changed
	}
	walk = func(s any) (any, bool) {
		switch t := s.(type) {
		case []any:
			return walkSlice(t)
		case map[string]any:
			out := t
			changed := false
			ensure := func() {
				if !changed {
					changed = true
					out = shallowCopyMap(t)
				}
			}
			for k, v := range t {
				if k == "pattern" {
					if pat, ok := v.(string); ok && namesSurrogate(pat) {
						ensure()
						delete(out, "pattern")
					}
					continue
				}
				kind := schemaKind[k]
				if kind == "" {
					continue
				}
				switch kind {
				case "list":
					if l, ok := v.([]any); ok {
						if next, ch := walkSlice(l); ch {
							ensure()
							out[k] = next
						}
					}
				case "one":
					switch v.(type) {
					case map[string]any, []any:
						if next, ch := walk(v); ch {
							ensure()
							out[k] = next
						}
					}
				case "map":
					if m, ok := v.(map[string]any); ok {
						nextM := m
						mChanged := false
						for n, mv := range m {
							w, ch := walk(mv)
							if ch {
								if !mChanged {
									mChanged = true
									nextM = shallowCopyMap(m)
								}
								nextM[n] = w
							}
						}
						if mChanged {
							ensure()
							out[k] = nextM
						}
					}
				}
			}
			return out, changed
		}
		return s, false
	}
	res, _ := walk(schema)
	return res
}

// ---- Claude Code's billing line -----------------------------------------------

func bareContent(c any) (any, bool) {
	switch t := c.(type) {
	case string:
		if !billingLineRE.MatchString(t) {
			return t, false
		}
		return billingLineRE.ReplaceAllString(t, ""), true
	case []any:
		changed := false
		out := make([]any, 0, len(t))
		for _, pv := range t {
			p := object(pv)
			if p == nil {
				out = append(out, pv)
				continue
			}
			text, ok := p["text"].(string)
			if !ok || !billingLineRE.MatchString(text) {
				out = append(out, pv)
				continue
			}
			changed = true
			rest := billingLineRE.ReplaceAllString(text, "")
			if rest != "" {
				cp := shallowCopyMap(p)
				cp["text"] = rest
				out = append(out, cp)
			}
		}
		if !changed {
			return t, false
		}
		return out, true
	}
	return c, false
}

func isEmptyContent(c any) bool {
	switch t := c.(type) {
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	}
	return false
}

// withoutBillingLine removes Claude Code's x-anthropic-billing-header line
// from the head of Anthropic system prompts and OpenAI system/developer
// messages so the upstream prefix cache stays stable across turns. Input is
// never mutated.
func withoutBillingLine(body map[string]any) map[string]any {
	if body == nil {
		return nil
	}
	out := body
	changed := false
	ensure := func() {
		if !changed {
			changed = true
			out = shallowCopyMap(body)
		}
	}
	if sys, ok := body["system"]; ok {
		if v, ch := bareContent(sys); ch {
			ensure()
			if isEmptyContent(v) {
				delete(out, "system")
			} else {
				out["system"] = v
			}
		}
	}
	if list, ok := body["messages"].([]any); ok {
		listChanged := false
		next := make([]any, 0, len(list))
		for _, mv := range list {
			m := object(mv)
			if m == nil || (str(m["role"]) != "system" && str(m["role"]) != "developer") {
				next = append(next, mv)
				continue
			}
			c, ch := bareContent(m["content"])
			if !ch {
				next = append(next, mv)
				continue
			}
			listChanged = true
			if !isEmptyContent(c) {
				cp := shallowCopyMap(m)
				cp["content"] = c
				next = append(next, cp)
			}
		}
		if listChanged {
			ensure()
			out["messages"] = next
		}
	}
	return out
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
// for the models that want it, off sent as the model takes it, Google's tool
// schemas without refs or required-field ref loops, and every model's tools
// without surrogate-range regex patterns.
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
	google := isGoogle(model)
	for _, tv := range array(body["tools"]) {
		fn := object(object(tv)["function"])
		if fn != nil && fn["parameters"] != nil {
			params := fn["parameters"]
			if google {
				params = googleSchema(params)
			}
			fn["parameters"] = noSurrogatePatterns(params)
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
