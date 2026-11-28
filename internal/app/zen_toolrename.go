package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// Client tools renamed for a shaped free-tier request are restored in the
// upstream response by the reader below. The wire name is opaque on purpose:
// the free tier refuses bodies that still carry another client's tool
// vocabulary, so no declared client name may reach the wire.
const (
	zenClientToolPrefix       = "mcp_"
	zenClientToolDigestLength = 12
	zenToolWireNameLimit      = 64
)

// zenToolRenames records the client-to-wire tool names of one shaped request.
// The zero value and a nil pointer are both empty and safe to use.
type zenToolRenames struct {
	toWire   map[string]string
	toClient map[string]string
	official map[string]string
	byCase   map[string]string
	byShape  map[string]string
}

func newZenToolRenames() *zenToolRenames {
	return &zenToolRenames{
		toWire:   map[string]string{},
		toClient: map[string]string{},
		official: map[string]string{},
		byCase:   map[string]string{},
		byShape:  map[string]string{},
	}
}

// empty reports whether no tool was renamed.
func (r *zenToolRenames) empty() bool {
	return r == nil || len(r.toWire) == 0
}

// wire returns the wire name registered for an exact client name.
func (r *zenToolRenames) wire(client string) (string, bool) {
	if r == nil || client == "" {
		return "", false
	}
	wire, ok := r.toWire[client]
	return wire, ok
}

// add records one client-to-wire mapping. Adding the same pair twice is a
// no-op; a conflicting pair keeps the first wire name so the map stays
// invertible.
func (r *zenToolRenames) add(client, wire string) {
	if r == nil || client == "" || wire == "" || client == wire {
		return
	}
	if existing, ok := r.toWire[client]; ok && existing != wire {
		return
	}
	if _, taken := r.toClient[wire]; taken {
		return
	}
	r.toWire[client] = wire
	r.toClient[wire] = client
	r.bindFolded(r.byCase, strings.ToLower(client), client)
	r.bindFolded(r.byShape, zenFoldToolName(client), client)
}

// bindOfficialAliases records, for each official tool, the declared client tool
// that names the same capability. An upstream call to the official name is then
// restored to the client's own tool instead of surfacing a name it never
// declared.
func (r *zenToolRenames) bindOfficialAliases(declared, officialNames []string) {
	if r == nil {
		return
	}
	for _, official := range officialNames {
		candidates := zenOfficialCandidates(official)
		if len(candidates) == 0 {
			continue
		}
		for _, client := range declared {
			if _, ok := r.toWire[client]; !ok {
				continue
			}
			folded := zenFoldToolName(client)
			for _, candidate := range candidates {
				if folded == candidate {
					if _, exists := r.official[official]; !exists {
						r.official[official] = client
					}
					break
				}
			}
			if _, exists := r.official[official]; exists {
				break
			}
		}
	}
}

// bindFolded records client under key in a folded map. An empty key names
// nothing, and a key two clients share is marked ambiguous.
func (r *zenToolRenames) bindFolded(folded map[string]string, key, client string) {
	if folded == nil || key == "" {
		return
	}
	if existing, ok := folded[key]; ok {
		if existing != client {
			folded[key] = ""
		}
		return
	}
	folded[key] = client
}

// zenToolNameSeparators are the characters ignored when matching a tool name by
// shape, after case: "todo_write", "todo-write", "todo.write" and "todowrite"
// all fold to one key.
const zenToolNameSeparators = "_.- \t\r\n"

// zenFoldToolName lowercases name and removes the separators agents spell tool
// names with, so two spellings of one tool fold together.
func zenFoldToolName(name string) string {
	var builder strings.Builder
	for _, char := range strings.ToLower(name) {
		if !strings.ContainsRune(zenToolNameSeparators, char) {
			builder.WriteRune(char)
		}
	}
	return builder.String()
}

// resolve maps a tool name the upstream reported back to the name the client
// declared. An exact wire name restores, an official alias maps to the matching
// client tool, a wire-name prefix is stripped as a best-effort recovery, and a
// name that differs from exactly one declared client tool only in case, or else
// only in case and separators, is folded onto that tool.
func (r *zenToolRenames) resolve(wire string) string {
	if r == nil || wire == "" {
		return wire
	}
	if client, ok := r.toClient[wire]; ok {
		return client
	}
	if client, ok := r.official[wire]; ok {
		return client
	}
	client := wire
	if rest, ok := strings.CutPrefix(wire, zenClientToolPrefix); ok && rest != "" {
		client = rest
	}
	if _, declared := r.toWire[client]; declared {
		return client
	}
	if match, ok := r.byCase[strings.ToLower(client)]; ok && match != "" {
		return match
	}
	if match, ok := r.byShape[zenFoldToolName(client)]; ok && match != "" {
		return match
	}
	return client
}

// restore is the response-side counterpart of the wire rename.
func (r *zenToolRenames) restore(wire string) string { return r.resolve(wire) }

// zenToolNameReader rewrites tool call names in a relayed response body, one
// line at a time. It handles both SSE (`data:` frames) and a plain JSON body,
// preserving the original bytes whenever nothing needs to change.
type zenToolNameReader struct {
	src     *bufio.Reader
	renames *zenToolRenames
	pending []byte
	err     error
}

// newZenToolNameReader wraps src so aliased tool names are restored before the
// client sees them. An empty rename set returns src unchanged.
func newZenToolNameReader(src io.Reader, renames *zenToolRenames) io.Reader {
	if renames.empty() {
		return src
	}
	return &zenToolNameReader{src: bufio.NewReaderSize(src, 64<<10), renames: renames}
}

func (r *zenToolNameReader) Read(data []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		line, err := r.src.ReadString('\n')
		if len(line) > 0 {
			r.pending = r.rewriteLine(line)
		}
		if err != nil {
			r.err = err
		}
		if len(r.pending) == 0 && r.err != nil {
			return 0, r.err
		}
	}
	n := copy(data, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// rewriteLine transforms one complete line, preserving its terminator.
func (r *zenToolNameReader) rewriteLine(line string) []byte {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, ":") || trimmed == "[DONE]" {
		return []byte(line)
	}
	payload := trimmed
	prefix := ""
	if rest, ok := strings.CutPrefix(trimmed, "data:"); ok {
		payload = strings.TrimSpace(rest)
		prefix = "data: "
		if payload == "" || payload == "[DONE]" {
			return []byte(line)
		}
	} else if !strings.HasPrefix(trimmed, "{") {
		return []byte(line)
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(payload), &object); err != nil {
		return []byte(line)
	}
	if !renameZenToolNames(object, r.renames) {
		return []byte(line)
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return []byte(line)
	}
	terminator := ""
	switch {
	case strings.HasSuffix(line, "\r\n"):
		terminator = "\r\n"
	case strings.HasSuffix(line, "\n"):
		terminator = "\n"
	}
	var out bytes.Buffer
	if prefix != "" {
		out.WriteString(prefix)
	}
	out.Write(encoded)
	out.WriteString(terminator)
	return out.Bytes()
}

// renameZenToolNames rewrites every place a response reports a tool call name
// and reports whether anything changed. Chat completions (message/delta) and
// Responses items are both covered so translated streams restore too.
func renameZenToolNames(payload map[string]any, renames *zenToolRenames) bool {
	if payload == nil || renames.empty() {
		return false
	}
	changed := false
	renameFunction := func(container map[string]any) {
		name, ok := container["name"].(string)
		if !ok {
			return
		}
		if client := renames.restore(name); client != name {
			container["name"] = client
			changed = true
		}
	}
	renameToolCalls := func(container map[string]any) {
		calls, _ := container["tool_calls"].([]any)
		for _, raw := range calls {
			call, _ := raw.(map[string]any)
			function, _ := call["function"].(map[string]any)
			renameFunction(function)
		}
		if function, ok := container["function_call"].(map[string]any); ok {
			renameFunction(function)
		}
	}
	renameItem := func(item map[string]any) {
		switch item["type"] {
		case "function_call", "custom_tool_call":
			renameFunction(item)
		}
	}

	if choices, ok := payload["choices"].([]any); ok {
		for _, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			for _, key := range []string{"message", "delta"} {
				container, _ := choice[key].(map[string]any)
				renameToolCalls(container)
			}
		}
	}
	if item, ok := payload["item"].(map[string]any); ok {
		renameItem(item)
	}
	for _, key := range []string{"output"} {
		items, _ := payload[key].([]any)
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			renameItem(item)
		}
	}
	if response, ok := payload["response"].(map[string]any); ok {
		items, _ := response["output"].([]any)
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			renameItem(item)
		}
	}
	return changed
}
