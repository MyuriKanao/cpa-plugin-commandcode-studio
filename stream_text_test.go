package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// chunkLog is a chatOut that keeps every chunk.
type chunkLog struct{ chunks []map[string]any }

func (c *chunkLog) put(ch map[string]any) error { c.chunks = append(c.chunks, ch); return nil }
func (c *chunkLog) end() error                  { return nil }

func (c *chunkLog) joined(field string) string {
	var b strings.Builder
	for _, ch := range c.chunks {
		for _, cv := range array(ch["choices"]) {
			b.WriteString(str(object(object(cv)["delta"])[field]))
		}
	}
	return b.String()
}

func chatChunk(delta map[string]any) map[string]any {
	return map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}}
}

// Words cut between pieces must keep their spaces, and pieces that are only
// spaces or line breaks must not be dropped.
func TestGenerateKeepsSpacesAndLineBreaks(t *testing.T) {
	p := newRuntime()
	lines := []string{
		`{"type":"reasoning-delta","text":"The"}`,
		`{"type":"reasoning-delta","text":" user"}`,
		`{"type":"reasoning-delta","text":" asks. "}`,
		`{"type":"text-delta","text":"The"}`,
		`{"type":"text-delta","text":" quick"}`,
		`{"type":"text-delta","text":"\n\n"}`,
		`{"type":"text-delta","delta":"    fox"}`,
		`{"type":"text-delta","textDelta":" "}`,
		`{"type":"text-delta","text":"jumps\n"}`,
		`{"type":"finish","finishReason":"stop"}`,
	}
	r := newNDJSONReader(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	out := &chunkLog{}
	if err := p.pumpGenerate(r, nil, out, "deepseek/deepseek-v4.1-flash"); err != nil {
		t.Fatal(err)
	}
	if got, want := out.joined("content"), "The quick\n\n    fox jumps\n"; got != want {
		t.Fatalf("content %q, want %q", got, want)
	}
	if got, want := out.joined("reasoning_content"), "The user asks. "; got != want {
		t.Fatalf("reasoning %q, want %q", got, want)
	}
}

func TestChatAggregatorKeepsReasoningSpaces(t *testing.T) {
	a := newChatAggregator("m", 1)
	for _, d := range []map[string]any{
		{"reasoning_content": "Think"}, {"reasoning_content": " twice"}, {"reasoning": "\n"},
		{"content": "A"}, {"content": " b"},
	} {
		if err := a.put(chatChunk(d)); err != nil {
			t.Fatal(err)
		}
	}
	msg := object(object(array(a.result()["choices"])[0])["message"])
	if got, want := str(msg["reasoning_content"]), "Think twice\n"; got != want {
		t.Fatalf("reasoning %q, want %q", got, want)
	}
	if got, want := str(msg["content"]), "A b"; got != want {
		t.Fatalf("content %q, want %q", got, want)
	}
}

func TestClaudeOutKeepsThinkingSpaces(t *testing.T) {
	var frames []string
	call := func(method string, raw []byte) ([]byte, error) {
		if method != "host.stream.emit" {
			return nil, errors.New("unexpected host call " + method)
		}
		var in struct {
			Payload []byte `json:"payload"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		frames = append(frames, string(in.Payload))
		return ok(map[string]any{})
	}
	p := newRuntime()
	s := p.newScope(call, "cb")
	t.Cleanup(s.close)
	c := newClaudeOut(&emitter{s: s, id: "st"}, "m")
	for _, d := range []map[string]any{
		{"reasoning_content": "Think"}, {"reasoning_content": " twice"},
		{"content": "A"}, {"content": " b"}, {"content": "\n"},
	} {
		if err := c.put(chatChunk(d)); err != nil {
			t.Fatal(err)
		}
	}
	var thinking, text strings.Builder
	for _, f := range frames {
		for _, line := range strings.Split(f, "\n") {
			data, found := strings.CutPrefix(line, "data: ")
			if !found {
				continue
			}
			m, err := jsonObject([]byte(data))
			if err != nil {
				t.Fatal(err)
			}
			d := object(m["delta"])
			thinking.WriteString(str(d["thinking"]))
			text.WriteString(str(d["text"]))
		}
	}
	if got, want := thinking.String(), "Think twice"; got != want {
		t.Fatalf("thinking %q, want %q", got, want)
	}
	if got, want := text.String(), "A b\n"; got != want {
		t.Fatalf("text %q, want %q", got, want)
	}
}
