package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// providerID names the credentials (auth files, CPA's OAuth provider).
	// It stays "commandcode" so accounts added by earlier builds keep working.
	providerID = "commandcode"
	// defaultPluginID is the store id: CPA names a plugin after its library
	// file and tells it the id through its resource path; this is only the
	// fallback for when it doesn't.
	defaultPluginID = "commandcode-studio"
	displayName     = "Command Code"
	maxWireBytes    = 64 << 20
	maxErrorBody    = 1 << 20
	// maxSchema is the newest plugin ABI schema this plugin understands.
	// Schema 6 makes CPA hand management responses back unescaped.
	maxSchema = 6
)

// Release builds set these with
// -ldflags "-X main.pluginVersion=1.2.3 -X main.projectRepo=https://github.com/owner/repo".
// CPA's plugin store only loads a library whose reported version is the
// release's own.
var (
	pluginVersion = "0.3.7"
	// projectRepo is the plugin's own GitHub repository: reported to CPA and
	// linked from the page footer (the link is left out while it is empty).
	projectRepo = "https://github.com/MyuriKanao/cpa-plugin-commandcode-studio"
)

type hostCaller func(string, []byte) ([]byte, error)

// rpcError is the error object of the CPA plugin envelope.
type rpcError struct {
	Code       string `json:"code,omitempty"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Retryable  bool   `json:"retryable,omitempty"`
}

// statusError carries the HTTP status CPA should report for a failure.
type statusError struct {
	status int
	code   string
	msg    string
}

func (e *statusError) Error() string { return e.msg }

func failure(status int, format string, args ...any) error {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return &statusError{status: status, msg: msg}
}

func coded(status int, code, msg string) error {
	return &statusError{status: status, code: code, msg: msg}
}

func errorStatus(err error) int {
	var se *statusError
	if errors.As(err, &se) && se.status > 0 {
		return se.status
	}
	if errors.Is(err, context.Canceled) {
		return 499
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return 504
	}
	return 502
}

func errorCode(err error, status int) string {
	var se *statusError
	if errors.As(err, &se) && se.code != "" {
		return se.code
	}
	switch status {
	case 400:
		return "invalid_request"
	case 401:
		return "unauthorized"
	case 402:
		return "insufficient_credits"
	case 403:
		return "forbidden"
	case 404:
		return "model_not_found"
	case 429:
		return "rate_limited"
	case 501:
		return "not_implemented"
	}
	return "commandcode_error"
}

func resultEnvelope(v any) []byte {
	if v == nil {
		v = map[string]any{}
	}
	return encodeJSON(map[string]any{"ok": true, "result": v})
}

func errorEnvelope(err error) []byte {
	status := errorStatus(err)
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		msg = http.StatusText(status)
	}
	e := rpcError{Code: errorCode(err, status), Message: msg, HTTPStatus: status}
	e.Retryable = status == 429 || status >= 500
	return encodeJSON(map[string]any{"ok": false, "error": e})
}

// rpcRequest is the union of every request shape CPA sends. Unknown or
// mistyped fields are tolerated so a host change never breaks decoding.
type rpcRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion int    `json:"schema_version"`

	Plugin           json.RawMessage `json:"Plugin"`
	BasePath         string          `json:"BasePath"`
	ResourceBasePath string          `json:"ResourceBasePath"`
	Method           string          `json:"Method"`
	Path             string          `json:"Path"`
	Headers          json.RawMessage `json:"Headers"`
	Query            json.RawMessage `json:"Query"`
	Body             []byte          `json:"Body"`

	Provider       string            `json:"Provider"`
	AuthID         string            `json:"AuthID"`
	AuthProvider   string            `json:"AuthProvider"`
	FileName       string            `json:"FileName"`
	RawJSON        []byte            `json:"RawJSON"`
	StorageJSON    []byte            `json:"StorageJSON"`
	Metadata       map[string]any    `json:"Metadata"`
	AuthMetadata   map[string]any    `json:"AuthMetadata"`
	Attributes     map[string]string `json:"Attributes"`
	AuthAttributes map[string]string `json:"AuthAttributes"`
	State          string            `json:"State"`

	Model        string `json:"Model"`
	Format       string `json:"Format"`
	SourceFormat string `json:"SourceFormat"`
	Stream       bool   `json:"Stream"`
	Payload      []byte `json:"Payload"`

	// CPA preserves the client body here when translating to a plugin format.
	OriginalRequest []byte `json:"OriginalRequest"`

	// quota.* requests use snake_case keys.
	SnakeStorage []byte `json:"storage_json"`
	SnakeAuthID  string `json:"auth_id"`
	AuthIndex    any    `json:"auth_index"`

	CallbackID string `json:"host_callback_id"`
	StreamID   string `json:"stream_id"`
}

func parseRequest(raw []byte) (rpcRequest, error) {
	var req rpcRequest
	if len(bytes.TrimSpace(raw)) == 0 {
		return req, nil
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) {
			return req, err
		}
	}
	if len(req.StorageJSON) == 0 && len(req.SnakeStorage) > 0 {
		req.StorageJSON = req.SnakeStorage
	}
	if req.AuthID == "" {
		req.AuthID = req.SnakeAuthID
	}
	return req, nil
}

// header reads a header map that may arrive as {"K":["v"]} or {"K":"v"}.
func headerOf(raw json.RawMessage) http.Header {
	h := http.Header{}
	if len(raw) == 0 {
		return h
	}
	var multi map[string][]string
	if json.Unmarshal(raw, &multi) == nil {
		for k, v := range multi {
			for _, s := range v {
				h.Add(k, s)
			}
		}
		return h
	}
	var single map[string]string
	if json.Unmarshal(raw, &single) == nil {
		for k, v := range single {
			h.Set(k, v)
		}
	}
	return h
}

// queryOf reads a query that may arrive as a map or as a raw query string.
func queryOf(raw json.RawMessage) url.Values {
	q := url.Values{}
	if len(raw) == 0 {
		return q
	}
	var multi map[string][]string
	if json.Unmarshal(raw, &multi) == nil {
		for k, v := range multi {
			q[k] = append(q[k], v...)
		}
		return q
	}
	var single map[string]string
	if json.Unmarshal(raw, &single) == nil {
		for k, v := range single {
			q.Set(k, v)
		}
		return q
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if parsed, err := url.ParseQuery(strings.TrimPrefix(s, "?")); err == nil {
			return parsed
		}
	}
	return q
}

type pluginRuntime struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
	scopes map[*requestScope]struct{}

	pluginID       string
	managementBase string
	resourceBase   string
	session        string

	cmu    sync.Mutex
	plans  map[string]planSeen
	goKeys map[string]time.Time
	asked  map[string]bool
	live   map[string]liveSeen
	sigs   *signatureCache

	lmu    sync.Mutex
	logins map[string]*loginSession

	// amu serializes the read-change-write of account files the page makes,
	// so one change can't put back what another just changed.
	amu sync.Mutex

	now func() time.Time
}

func newRuntime() *pluginRuntime {
	ctx, cancel := context.WithCancel(context.Background())
	return &pluginRuntime{
		ctx:            ctx,
		cancel:         cancel,
		scopes:         make(map[*requestScope]struct{}),
		pluginID:       defaultPluginID,
		managementBase: "/v0/management",
		resourceBase:   "/v0/resource/plugins/" + defaultPluginID,
		session:        randomID(),
		plans:          make(map[string]planSeen),
		goKeys:         make(map[string]time.Time),
		asked:          make(map[string]bool),
		live:           make(map[string]liveSeen),
		sigs:           newSignatureCache(4096),
		logins:         make(map[string]*loginSession),
		now:            time.Now,
	}
}

// revive makes a stopped runtime usable again: CPA may initialise the same
// loaded library again after a shutdown, and a Go library is never unloaded.
func (p *pluginRuntime) revive() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		return
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.closed = false
}

func (p *pluginRuntime) stop() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	list := make([]*requestScope, 0, len(p.scopes))
	for s := range p.scopes {
		list = append(list, s)
	}
	cancel := p.cancel
	p.mu.Unlock()
	cancel()
	for _, s := range list {
		s.close()
	}
}

func dispatch(p *pluginRuntime, method string, raw json.RawMessage, host hostCaller) (out []byte) {
	defer func() {
		if r := recover(); r != nil {
			out = errorEnvelope(failure(500, "Command Code plugin failed: %v", r))
		}
	}()
	req, err := parseRequest(raw)
	if err != nil {
		return errorEnvelope(failure(400, "Invalid request for %s: %v", method, err))
	}
	switch method {
	case "plugin.register", "plugin.reconfigure":
		p.revive()
		return resultEnvelope(p.registration(req.SchemaVersion))
	case "plugin.quiesce":
		return resultEnvelope(map[string]any{})
	case "plugin.shutdown":
		p.stop()
		return resultEnvelope(map[string]any{})
	case "auth.identifier", "executor.identifier", "quota.identifier":
		return resultEnvelope(map[string]any{"identifier": providerID})
	case "model.static":
		return resultEnvelope(map[string]any{"Provider": providerID, "Models": []any{}})
	case "quota.describe":
		return resultEnvelope(map[string]any{"supported_providers": []string{providerID}, "display_name": "Command Code plan", "supports_reset": false})
	case "quota.reset", "executor.count_tokens", "executor.http_request":
		return errorEnvelope(coded(501, "not_implemented", "Command Code does not support "+method))
	case "auth.login.start":
		started, lerr := p.startLogin(req)
		if lerr != nil {
			return errorEnvelope(lerr)
		}
		return resultEnvelope(started)
	case "auth.login.poll":
		return resultEnvelope(p.pollLogin(req))
	case "management.register":
		return resultEnvelope(p.managementRoutes(req))
	}
	scope := p.newScope(host, req.CallbackID)
	keep := false
	defer func() {
		if !keep {
			scope.close()
		}
	}()
	var result any
	switch method {
	case "management.handle":
		result, err = p.handleManagement(scope, req)
	case "auth.parse":
		result, err = p.parseAuth(req)
	case "auth.refresh":
		result, err = p.refreshAuth(scope, req)
	case "model.for_auth":
		result, err = p.modelsForAuth(scope, req)
	case "quota.fetch":
		result, err = p.fetchQuota(scope, req)
	case "executor.execute":
		result, err = p.execute(scope, req)
	case "executor.execute_stream":
		result, err = p.executeStream(scope, req)
		keep = err == nil
	default:
		err = coded(501, "unknown_method", "unknown method "+method)
	}
	if err != nil {
		return errorEnvelope(err)
	}
	return resultEnvelope(result)
}

func (p *pluginRuntime) registration(hostSchema int) map[string]any {
	schema := hostSchema
	if schema <= 0 {
		schema = 1
	}
	if schema > maxSchema {
		schema = maxSchema
	}
	return map[string]any{
		"schema_version": schema,
		"metadata": map[string]any{
			"Name":             displayName,
			"Version":          pluginVersion,
			"Author":           "MyuriKanao",
			"GitHubRepository": projectRepo,
			"Logo":             pluginLogo,
			"ConfigFields":     []any{},
		},
		"capabilities": map[string]any{
			"management_api":          true,
			"auth_provider":           true,
			"model_provider":          true,
			"quota_provider":          true,
			"executor":                true,
			"executor_model_scope":    "oauth",
			"executor_input_formats":  []string{"openai", "claude"},
			"executor_output_formats": []string{"openai", "claude"},
		},
	}
}

// ---- small helpers ------------------------------------------------------------

func randomID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func randomHex(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	}
	return ""
}

func num(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	}
	return 0, false
}

func intOf(v any) int64 {
	f, ok := num(v)
	if !ok {
		return 0
	}
	return int64(f)
}

func boolOf(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		b, _ := strconv.ParseBool(strings.TrimSpace(t))
		return b
	}
	return false
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func array(v any) []any {
	a, _ := v.([]any)
	return a
}

// decodeJSON reads any JSON value keeping numbers exact.
func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func jsonObject(raw []byte) (map[string]any, error) {
	v, err := decodeJSON(raw)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return m, nil
}

func encodeJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("null")
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// clone deep-copies a decoded JSON value.
func clone(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			m[k] = clone(x)
		}
		return m
	case []any:
		a := make([]any, len(t))
		for i, x := range t {
			a[i] = clone(x)
		}
		return a
	}
	return v
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// firstString is the first value that is not empty, exactly as it came:
// pieces of streamed text keep their spaces and line breaks.
func firstString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
