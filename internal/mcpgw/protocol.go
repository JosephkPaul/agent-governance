package mcpgw

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The gateway serves two generations of the protocol side by side. In current,
// every request stands alone and repeats its method in HTTP headers. In the
// earlier revisions a client begins with "initialize". The gateway keeps no
// sessions for either of them.
const current = "2026-07-28"

var earlier = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

// Error codes of JSON-RPC and of the protocol.
const (
	codeParse   = -32700
	codeRequest = -32600
	codeMethod  = -32601
	codeParams  = -32602
	codeFailed  = -32603
	codeHeader  = -32020
	codeVersion = -32022
)

// rpcError is an error of the protocol, as opposed to a tool that fails.
type rpcError struct {
	status  int
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitzero"`
}

func (e *rpcError) Error() string { return e.Message }

func fail(status, code int, format string, args ...any) *rpcError {
	return &rpcError{status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

type envelope struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params,omitzero"`
}

type request struct {
	envelope
	params
	modern bool // uses the current revision
}

type params struct {
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments"`
	Version   string         `json:"protocolVersion"` // of "initialize"
	Meta      struct {
		Version      string `json:"io.modelcontextprotocol/protocolVersion"`
		Capabilities *struct {
			Elicitation struct {
				URL jsontext.Value `json:"url"`
			} `json:"elicitation"`
		} `json:"io.modelcontextprotocol/clientCapabilities"`
		Traceparent string `json:"traceparent"`
	} `json:"_meta"`
}

const maxDepth = 64

// parse accepts exactly one JSON-RPC request or notification.
//
// Two programs can read the same bytes differently: one takes the first of two
// equal names, the other the last; one ignores case, the other does not. An
// attacker who knows that could show the gateway a harmless call and the tool
// server another one. So everything ambiguous is refused, and what is passed
// on is written anew from the values that were checked.
func parse(body []byte) (envelope, *rpcError) {
	var env envelope
	dec := jsontext.NewDecoder(bytes.NewReader(body)) // refuses duplicate names and invalid UTF-8
	for {
		token, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return env, fail(http.StatusBadRequest, codeParse, "The body is not valid JSON: %v", err)
		}
		if dec.StackDepth() > maxDepth {
			return env, fail(http.StatusBadRequest, codeRequest, "The request is nested more than %d levels deep.", maxDepth)
		}
		if token.Kind() == '0' && !exact(token.String()) {
			return env, fail(http.StatusBadRequest, codeRequest, "The number %.60s cannot be represented exactly. Send it as a string.", token.String())
		}
	}
	if err := json.Unmarshal(body, &env, json.RejectUnknownMembers(true)); err != nil {
		return env, fail(http.StatusBadRequest, codeRequest, "The body is not a single JSON-RPC request: %v", err)
	}
	if env.JSONRPC != "2.0" || env.Method == "" {
		return env, fail(http.StatusBadRequest, codeRequest, "The body is not a JSON-RPC 2.0 request.")
	}
	if kind := env.ID.Kind(); len(env.ID) > 0 && kind != '"' && kind != '0' {
		env.ID = nil
		return env, fail(http.StatusBadRequest, codeRequest, "The ID of a request must be a string or a number.")
	}
	return env, nil
}

// exact reports whether a number keeps its value as a 64-bit float, which is
// how policies and most tool servers read it.
func exact(literal string) bool {
	if len(literal) > 40 {
		return false
	}
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return false
	}
	if f == 0 {
		digits, _, _ := strings.Cut(strings.ToLower(literal), "e")
		return !strings.ContainsAny(digits, "123456789")
	}
	a, okA := new(big.Rat).SetString(literal)
	b, okB := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
	return okA && okB && a.Cmp(b) == 0
}

// read parses a request and checks everything that the protocol demands of it.
// The returned request holds the ID even if there is an error.
func read(h http.Header, body []byte) (*request, *rpcError) {
	env, problem := parse(body)
	r := &request{envelope: env}
	if problem != nil {
		return r, problem
	}
	if len(env.Params) > 0 {
		if err := json.Unmarshal(env.Params, &r.params); err != nil {
			return r, fail(http.StatusBadRequest, codeParams, "The parameters cannot be read: %v", err)
		}
	}
	version := h.Get("Mcp-Protocol-Version")
	if r.Meta.Version == "" && version < current {
		if version != "" && r.Method != "initialize" && !slices.Contains(earlier, version) {
			return r, fail(http.StatusBadRequest, codeRequest, "Protocol version %q is not supported.", version)
		}
		return r, nil
	}
	r.modern = true
	if r.Meta.Version == "" || r.Meta.Capabilities == nil {
		return r, fail(http.StatusBadRequest, codeParams, "_meta must contain the protocol version and the client capabilities.")
	}
	mirrors := map[string]string{"Mcp-Protocol-Version": r.Meta.Version, "Mcp-Method": r.Method}
	if r.Method == "tools/call" {
		mirrors["Mcp-Name"] = r.Name
	}
	for _, name := range slices.Sorted(maps.Keys(mirrors)) {
		if problem := mirrored(h, name, mirrors[name]); problem != nil {
			return r, problem
		}
	}
	if r.Meta.Version != current {
		problem := fail(http.StatusBadRequest, codeVersion, "Protocol version %q is not supported.", r.Meta.Version)
		problem.Data = map[string]any{"supported": append([]string{current}, earlier...), "requested": r.Meta.Version}
		return r, problem
	}
	return r, nil
}

// mirrored checks that a header says the same as the body. Proxies in front of
// the gateway may already have acted on the header.
func mirrored(h http.Header, name, want string) *rpcError {
	values := h.Values(name)
	if len(values) != 1 {
		return fail(http.StatusBadRequest, codeHeader, "The header %s must appear exactly once.", name)
	}
	got := values[0]
	if encoded, ok := strings.CutPrefix(got, "=?base64?"); ok && strings.HasSuffix(encoded, "?=") {
		text, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSuffix(encoded, "?="))
		if err != nil || !utf8.Valid(text) {
			return fail(http.StatusBadRequest, codeHeader, "The header %s is not correctly encoded.", name)
		}
		got = string(text)
	}
	if got != want {
		return fail(http.StatusBadRequest, codeHeader, "The header %s says %q, but the body says %q.", name, got, want)
	}
	return nil
}
