package main

import "strings"

const (
	providerSessionHeader = "CommandCode-Session-Id"
	maxSessionIDLen       = 256
)

// In the Provider API's precedence order. Never forward the entire client header map.
var sessionHeaders = []string{
	providerSessionHeader, "X-Claude-Code-Session-Id", "session-id", "session_id",
	"x-session-affinity", "x-deepseek-harness-session-id", "agent-session-id",
	"x-client-session-id", "x-session-id",
}

// Command Code accepts up to 256 printable ASCII characters per session ID.
func firstSessionID(values ...string) string {
	for _, value := range values {
		id := strings.Trim(value, " \t")
		if id == "" || len(id) > maxSessionIDLen {
			continue
		}
		if strings.IndexFunc(id, func(r rune) bool { return r < ' ' || r > '~' }) < 0 {
			return id
		}
	}
	return ""
}

// Read identifiers before either format translator can discard or truncate them.
func bodySessionID(body map[string]any) string {
	meta := object(body["metadata"])
	for _, fields := range []map[string]any{body, meta} {
		if id := firstSessionID(str(fields["session_id"]), str(fields["sessionId"]), str(fields["sessionID"]),
			str(fields["conversation_id"]), str(fields["conversationId"]), str(fields["chat_id"])); id != "" {
			return id
		}
	}
	// Claude Code embeds a session inside user_id. A plain user ID, however,
	// identifies the caller, not a conversation.
	user := strings.TrimSpace(str(meta["user_id"]))
	if strings.HasPrefix(user, "{") {
		data, _ := jsonObject([]byte(user))
		if id := firstSessionID(str(data["session_id"])); id != "" {
			return id
		}
	} else if _, suffix, ok := strings.Cut(user, "_session_"); ok && strings.HasPrefix(user, "user_") {
		if id := firstSessionID(suffix); id != "" {
			return id
		}
	}
	return firstSessionID(str(body["conversation"]), str(object(body["conversation"])["id"]),
		str(body["prompt_cache_key"]), str(body["promptCacheKey"]))
}

func (c *execCall) providerSessionID() string {
	for _, name := range sessionHeaders {
		if id := firstSessionID(c.headers.Values(name)...); id != "" {
			return id
		}
	}
	if id := bodySessionID(c.body); id != "" {
		return id
	}
	// CPA can translate Responses to Chat before dispatching to the plugin.
	if len(c.original) > 0 {
		original, _ := jsonObject(c.original)
		if id := bodySessionID(original); id != "" {
			return id
		}
	}
	if id := firstSessionID(str(c.metadata["execution_session_id"]), str(c.metadata["derived_session_id"])); id != "" {
		return id
	}
	// Some canonical IDs describe a user, routing prefix, single request or
	// changing message history rather than a conversation.
	id := firstSessionID(str(c.metadata["canonical_session_id"]))
	kind, _, _ := strings.Cut(id, ":")
	switch kind {
	case "", "user", "lcp", "clientreq", "msg":
		return c.fallbackSessionID()
	}
	return id
}

// Older hosts may not supply session metadata. Hash only the conversation
// root, not the growing history, and keep caller and message data off the wire.
func (c *execCall) fallbackSessionID() string {
	for _, raw := range array(c.body["messages"]) {
		msg := object(raw)
		if str(msg["role"]) != "user" || msg["content"] == nil || isEmptyContent(msg["content"]) {
			continue
		}
		root := []any{
			digest(c.key), str(c.metadata["caller_scope"]), str(c.body["user"]),
			str(object(c.body["metadata"])["user_id"]), msg["id"], msg["content"],
		}
		return digest(string(encodeJSON(root)))
	}
	// No stable anchor. Isolate this call instead of sharing a runtime-wide ID.
	return randomID()
}
