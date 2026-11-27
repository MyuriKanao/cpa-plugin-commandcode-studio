package main

import (
	"bufio"
	"bytes"
	"container/list"
	"errors"
	"io"
	"strings"
	"sync"
)

// ---- server-sent events -----------------------------------------------------

type sseEvent struct {
	name string
	data string
}

// sseReader reads server-sent events of any line length.
type sseReader struct {
	r *bufio.Reader
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{r: bufio.NewReaderSize(r, 64<<10)}
}

func readLine(r *bufio.Reader) (string, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(buf) > maxWireBytes {
				return "", errors.New("Command Code sent a line beyond the size limit")
			}
			continue
		}
		if err != nil {
			if err == io.EOF && len(buf) > 0 {
				return strings.TrimRight(string(buf), "\r\n"), nil
			}
			return "", err
		}
		return strings.TrimRight(string(buf), "\r\n"), nil
	}
}

// next is the next event; io.EOF after the last.
func (s *sseReader) next() (sseEvent, error) {
	var ev sseEvent
	var data []string
	has := false
	for {
		line, err := readLine(s.r)
		if err != nil {
			if err == io.EOF && has {
				ev.data = strings.Join(data, "\n")
				return ev, nil
			}
			return sseEvent{}, err
		}
		if line == "" {
			if has {
				ev.data = strings.Join(data, "\n")
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value := line, ""
		if i := strings.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], strings.TrimPrefix(line[i+1:], " ")
		}
		switch field {
		case "event":
			ev.name = strings.TrimSpace(value)
			has = true
		case "data":
			data = append(data, value)
			has = true
		default:
			// A bare JSON line (some upstreams forget "data:").
			if strings.HasPrefix(strings.TrimSpace(line), "{") {
				data = append(data, strings.TrimSpace(line))
				has = true
			}
		}
	}
}

// ndjsonReader reads one JSON object per line, skipping blank lines.
type ndjsonReader struct {
	r *bufio.Reader
}

func newNDJSONReader(r io.Reader) *ndjsonReader {
	return &ndjsonReader{r: bufio.NewReaderSize(r, 64<<10)}
}

func (n *ndjsonReader) next() (map[string]any, error) {
	for {
		line, err := readLine(n.r)
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// SSE-wrapped NDJSON is read too.
		line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if line == "" || line == "[DONE]" {
			continue
		}
		m, err := jsonObject([]byte(line))
		if err != nil {
			continue
		}
		return m, nil
	}
}

func sseFrame(event string, payload []byte) []byte {
	var b bytes.Buffer
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(payload)
	b.WriteString("\n\n")
	return b.Bytes()
}

// ---- thinking signatures ------------------------------------------------------

// signatureCache keeps the signed thinking of Claude replies given to chat
// completion clients, by the replies' tool call ids: such clients send back
// the reasoning text without its signature, and Anthropic wants the signed
// blocks back in the tool loop they began.
type signatureCache struct {
	mu    sync.Mutex
	cap   int
	order *list.List
	items map[string]*list.Element
}

type sigEntry struct {
	key    string
	blocks []any
}

func newSignatureCache(capacity int) *signatureCache {
	return &signatureCache{cap: capacity, order: list.New(), items: make(map[string]*list.Element)}
}

func (c *signatureCache) put(key string, blocks []any) {
	if c == nil || key == "" || len(blocks) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value.(*sigEntry).blocks = blocks
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(&sigEntry{key: key, blocks: blocks})
	for c.order.Len() > c.cap {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(*sigEntry).key)
	}
}

func (c *signatureCache) get(key string) []any {
	if c == nil || key == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil
	}
	c.order.MoveToFront(el)
	blocks, _ := clone(el.Value.(*sigEntry).blocks).([]any)
	return blocks
}
