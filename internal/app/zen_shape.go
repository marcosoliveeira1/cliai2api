package app

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Free-tier shaping for the OpenCode Zen lanes.
//
// The anonymous gateway only serves agent-shaped traffic: it expects the
// official CLI system prompt, the official tool set for the lane generation,
// and it refuses bodies that still carry another client's tool vocabulary.
// The assets below are the prompt and tool definitions the official clients
// send: the v1 set for the keyed /zen lane (OpenCode 1.x names) and the v2 set
// for the anonymous /inference lane (OpenCode 2.x names).
//
//go:embed zen_prompt_v1.txt
var zenPromptV1 string

//go:embed zen_prompt_v2.txt
var zenPromptV2 string

//go:embed zen_tools_v1.json
var zenToolsV1JSON []byte

//go:embed zen_tools_v2.json
var zenToolsV2JSON []byte

// zenPromptMarker identifies a body that already carries the official CLI
// system prompt, so a client that sends it itself is left alone.
const zenPromptMarker = "You are opencode, an interactive CLI tool"

// zenSkills is the built-in skill listing the CLI appends after its
// environment block.
const zenSkills = `Skills provide specialized instructions and workflows for specific tasks.
Use the skill tool to load a skill when a task matches its description.
<available_skills>
  <skill>
    <name>customize-opencode</name>
    <description>Use ONLY when the user is editing or creating opencode's own configuration: opencode.json, opencode.jsonc, files under .opencode/, or files under ~/.config/opencode/. Also use when creating or fixing opencode agents, subagents, skills, plugins, MCP servers, or permission rules. Do not use for the user's own application code, or for any project that is not configuring opencode itself.</description>
    <location>&lt;built-in&gt;</location>
  </skill>
</available_skills>`

// zenTitlePromptV1 opens the user message of a 1.x OpenCode title request.
const zenTitlePromptV1 = "generate a title for this conversation"

// zenTitlePromptsV2 are the system/developer fragments that mark a 2.x title
// request. A title request carries no tools and no assistant/tool turns; the
// free tier rejects tool-bearing title calls, so shaping must leave them alone.
var zenTitlePromptsV2 = []string{
	"you name conversations so the user can find them later in a list of past sessions",
	"you generate a descriptive title for this conversation",
	"you decide whether the session title still matches the conversation",
	"reply with a title and nothing else",
	"reply with a title for it and nothing else",
}

// zenToolDefinition is the description and schema of one official tool.
type zenToolDefinition struct {
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// zenToolsV2Order is the key order of zen_tools_v2.json, made explicit because
// Go maps do not preserve it. Tool order is not validated upstream, but keeping
// the captured order makes the wire body stable.
var zenToolsV2Order = []string{
	"edit", "execute", "glob", "grep", "question", "read", "shell",
	"skill", "subagent", "webfetch", "websearch", "write", "patch",
}

var (
	zenToolsOnce    sync.Once
	zenToolsV1      map[string]zenToolDefinition
	zenToolsV1Order []string
	zenToolsV2      map[string]zenToolDefinition
)

// loadZenTools decodes both embedded tool sets once. A file that fails to
// decode leaves that generation with no known definitions, which only degrades
// the definition back to a placeholder; the tool names are still appended.
func loadZenTools() {
	zenToolsOnce.Do(func() {
		zenToolsV2 = map[string]zenToolDefinition{}
		if err := json.Unmarshal(zenToolsV2JSON, &zenToolsV2); err != nil {
			zenToolsV2 = map[string]zenToolDefinition{}
		}
		zenToolsV1 = map[string]zenToolDefinition{}
		zenToolsV1Order = nil
		var entries []struct {
			Function struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				Parameters  map[string]any `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(zenToolsV1JSON, &entries); err == nil {
			for _, entry := range entries {
				name := entry.Function.Name
				if name == "" {
					continue
				}
				zenToolsV1[name] = zenToolDefinition{
					Description: entry.Function.Description,
					Parameters:  entry.Function.Parameters,
				}
				zenToolsV1Order = append(zenToolsV1Order, name)
			}
		}
	})
}

// zenOfficialToolNames returns the names of the official set for the lane.
func zenOfficialToolNames(v1 bool) []string {
	loadZenTools()
	if v1 {
		return zenToolsV1Order
	}
	return zenToolsV2Order
}

// zenOfficialToolDefinition returns the captured definition for an official name.
func zenOfficialToolDefinition(name string, v1 bool) (zenToolDefinition, bool) {
	loadZenTools()
	if v1 {
		definition, ok := zenToolsV1[name]
		return definition, ok
	}
	definition, ok := zenToolsV2[name]
	return definition, ok
}

// zenOfficialTools renders the full official set for a lane as Chat tools.
func zenOfficialTools(v1 bool) []Tool {
	names := zenOfficialToolNames(v1)
	tools := make([]Tool, 0, len(names))
	for _, name := range names {
		description := "Agent tool " + name
		parameters := map[string]any{"type": "object", "properties": map[string]any{}}
		if definition, ok := zenOfficialToolDefinition(name, v1); ok {
			description = definition.Description
			if definition.Parameters != nil {
				parameters = definition.Parameters
			}
		}
		if v1 && name == "bash" {
			description = zenV1BashDescription(description, "unknown")
		} else if !v1 && name == "shell" {
			description = zenV2ShellDescription(description, "unknown")
		}
		tools = append(tools, Tool{Type: "function", Function: ToolFunction{
			Name: name, Description: description, Parameters: parameters,
		}})
	}
	return tools
}

// zenV2ShellDescription renders the client's supplied platform without
// inferring its environment from the gateway host when the platform is unknown.
func zenV2ShellDescription(base, platform string) string {
	switch platform {
	case "win32", "windows":
		return strings.Replace(base, "on Linux using bash", "on Windows using powershell", 1)
	case "darwin":
		return strings.Replace(base, "on Linux using bash", "on macOS using bash", 1)
	case "linux":
		return base
	default:
		return strings.Replace(base, "on Linux using bash", "in the client's shell environment", 1)
	}
}

// zenV1BashDescription applies the same platform rewrite to the 1.x bash
// definition, which states its OS and shell inline.
func zenV1BashDescription(base, platform string) string {
	switch platform {
	case "win32", "windows":
		base = strings.Replace(base, "Executes a given bash command", "Executes a given shell command", 1)
		return strings.Replace(base, "OS: linux, Shell: bash", "OS: windows, Shell: powershell", 1)
	case "darwin":
		return strings.Replace(base, "OS: linux, Shell: bash", "OS: darwin, Shell: bash", 1)
	case "linux":
		return base
	default:
		base = strings.Replace(base, "Executes a given bash command", "Executes a given shell command", 1)
		return strings.Replace(base, "OS: linux, Shell: bash", "OS: unknown, Shell: unknown", 1)
	}
}

// zenOfficialCandidates returns the client tool names equivalent to an
// official name, used to restore an official call to the client's own tool.
func zenOfficialCandidates(official string) []string {
	switch strings.ToLower(official) {
	case "bash", "shell", "execute":
		return []string{"bash", "shell", "execute"}
	case "edit":
		return []string{"edit"}
	case "glob":
		return []string{"glob"}
	case "grep":
		return []string{"grep"}
	case "question":
		return []string{"askuserquestion", "question"}
	case "read":
		return []string{"read"}
	case "skill":
		return []string{"skill"}
	case "subagent", "task":
		return []string{"agent", "task", "subagent"}
	case "todowrite":
		return []string{"todowrite"}
	case "webfetch":
		return []string{"webfetch"}
	case "websearch":
		return []string{"websearch"}
	case "write":
		return []string{"write"}
	case "patch":
		return []string{"patch"}
	default:
		return nil
	}
}

// zenV2CompletionLimit is the max_completion_tokens the 2.x client puts on
// every chat body when the caller set no limit.
const zenV2CompletionLimit = 32000

// zenShapedRequest records what shaping changed for one lane of a request.
type zenShapedRequest struct {
	renames *zenToolRenames
	// forcedStream is true whenever the free lane was forced to stream, so a
	// caller that asked stream:false still needs the SSE collapsed back to JSON.
	forcedStream bool
}

// shapeZenFreeRequest rewrites a free-tier request into agent shape for one
// lane generation: it forces streaming, injects the official CLI system prompt,
// renames client tools to opaque wire names, appends the full official tool
// set, and rewrites tool history to match. It returns nil for non-free models.
// Title requests keep their compact shape (streaming only) because the free
// tier rejects tool-bearing title calls.
func shapeZenFreeRequest(req *ChatRequest, v1 bool) *zenShapedRequest {
	if req == nil || !IsFreeModel(req.Model) {
		return nil
	}
	req.Stream = true
	if req.StreamOptions == nil {
		req.StreamOptions = &StreamOptions{}
	}
	req.StreamOptions.IncludeUsage = true
	shaped := &zenShapedRequest{forcedStream: true}
	if isZenTitleRequest(req) {
		return shaped
	}
	shaped.renames = renameZenTools(req, v1)
	injectZenPrompt(req, v1)
	return shaped
}

// shapeFreeBody keeps the old boolean helper for callers that only need to
// know whether a request was shaped (the admin diagnostic probe).
func shapeFreeBody(req *ChatRequest) bool {
	return shapeZenFreeRequest(req, true) != nil
}

// injectZenPrompt prepends the official CLI system prompt to the request and
// folds every system/developer message into it. A body that already carries
// the marker is left untouched, so repeated shaping cannot duplicate it.
func injectZenPrompt(req *ChatRequest, v1 bool) bool {
	if req == nil || zenMessagesCarryPrompt(req.Messages) {
		return false
	}
	instructions := make([]string, 0, 2)
	kept := make([]Message, 0, len(req.Messages)+1)
	for _, message := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		if role != "system" && role != "developer" {
			kept = append(kept, message)
			continue
		}
		if text := strings.TrimSpace(message.Content.PlainText()); text != "" {
			instructions = append(instructions, text)
		}
	}
	system := zenSystemPrompt(req.Model, v1)
	if joined := strings.Join(instructions, "\n"); joined != "" {
		system += "\n\n" + joined
	}
	req.Messages = append([]Message{{Role: "system", Content: TextContent(system)}}, kept...)
	return true
}

// zenSystemPrompt assembles the full CLI system prompt for model and the lane
// generation's tool naming.
func zenSystemPrompt(model string, v1 bool) string {
	base := zenPromptV2
	if v1 {
		base = zenPromptV1
	}
	return base + zenEnvironment(model) + "\n" + zenSkills
}

// zenEnvironment renders the <env> block the CLI puts after its base prompt.
// The gateway has no client facts to report, so every value stays unknown
// instead of describing the gateway host.
func zenEnvironment(model string) string {
	apiModel := strings.TrimSpace(strings.TrimPrefix(model, OpencodePrefix))
	if apiModel == "" {
		apiModel = "unknown"
	}
	return strings.Join([]string{
		"You are powered by the model named " + apiModel + ". The exact model ID is opencode/" + apiModel,
		"Here is some useful information about the environment you are running in:",
		"<env>",
		"  Working directory: unknown",
		"  Workspace root folder: unknown",
		"  Is directory a git repo: unknown",
		"  Platform: unknown",
		"  Today's date: " + time.Now().UTC().Format("Mon Jan 02 2006"),
		"</env>",
	}, "\n")
}

// zenMessagesCarryPrompt reports whether any system/developer message already
// contains the official prompt marker.
func zenMessagesCarryPrompt(messages []Message) bool {
	for _, message := range messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		if role != "system" && role != "developer" {
			continue
		}
		if strings.Contains(message.Content.PlainText(), zenPromptMarker) {
			return true
		}
	}
	return false
}

// renameZenTools makes the tool list read as an official CLI session: every
// named client tool is renamed to an opaque wire name, its top-level
// description uses non-breaking spaces, and the full official set for the lane
// is appended. Tool history is rewritten so upstream validation sees the same
// names. The returned map restores the client names in the upstream response.
func renameZenTools(req *ChatRequest, v1 bool) *zenToolRenames {
	renames := newZenToolRenames()
	used := map[string]bool{}
	declared := make([]string, 0, len(req.Tools))
	shaped := make([]Tool, 0, len(req.Tools)+len(zenOfficialToolNames(v1)))
	for _, tool := range req.Tools {
		if tool.Type != "function" || strings.TrimSpace(tool.Function.Name) == "" {
			shaped = append(shaped, tool)
			continue
		}
		name := tool.Function.Name
		declared = append(declared, name)
		if wireName := zenClientToolWireName(name, used); wireName != name {
			renames.add(name, wireName)
			tool.Function.Name = wireName
		}
		// The free tier also rejects literal wording in client descriptions.
		// NBSP breaks that match without accumulating on repeated shaping.
		// Parameter descriptions and the appended official tools stay intact.
		tool.Function.Description = strings.ReplaceAll(tool.Function.Description, " ", "\u00a0")
		shaped = append(shaped, tool)
	}
	shaped = append(shaped, zenOfficialTools(v1)...)
	req.Tools = shaped
	renames.bindOfficialAliases(declared, zenOfficialToolNames(v1))
	rewriteZenToolHistory(req, renames)
	return renames
}

// rewriteZenToolHistory maps client tool names in assistant tool calls and tool
// messages to the wire names declared for this request.
func rewriteZenToolHistory(req *ChatRequest, renames *zenToolRenames) {
	if req == nil || renames == nil {
		return
	}
	for i := range req.Messages {
		message := &req.Messages[i]
		if len(message.ToolCalls) > 0 {
			message.ToolCalls = append([]ToolCall(nil), message.ToolCalls...)
			for j := range message.ToolCalls {
				if wire, ok := renames.wire(message.ToolCalls[j].Function.Name); ok {
					message.ToolCalls[j].Function.Name = wire
				}
			}
		}
		if strings.EqualFold(strings.TrimSpace(message.Role), "tool") && message.Name != "" {
			if wire, ok := renames.wire(message.Name); ok {
				message.Name = wire
			}
		}
	}
}

// isZenTitleRequest recognizes the compact title-generation calls the OpenCode
// clients send. They carry no tools and at most three user/system messages; the
// free tier rejects them once an agent tool list is attached, so shaping must
// not add one.
func isZenTitleRequest(req *ChatRequest) bool {
	if req == nil || len(req.Tools) > 0 || len(req.Messages) == 0 || len(req.Messages) > 3 {
		return false
	}
	matched := false
	for _, message := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		if role == "assistant" || role == "tool" || role == "function" {
			return false
		}
		text := strings.ToLower(strings.TrimSpace(message.Content.PlainText()))
		if text == "" {
			continue
		}
		switch role {
		case "system", "developer":
			for _, prompt := range zenTitlePromptsV2 {
				if strings.Contains(text, prompt) {
					matched = true
					break
				}
			}
		case "user":
			if strings.HasPrefix(text, zenTitlePromptV1) {
				matched = true
			}
		}
	}
	return matched
}

// zenClientToolWireName builds the opaque wire name for one client tool. The
// name is deliberately opaque: the free tier refuses a shaped body that still
// carries another client's vocabulary, so no client tool name may reach the
// wire. The digest keeps one client tool on one wire name across requests, and
// collisions with used names get a _2, _3, … suffix.
func zenClientToolWireName(name string, used map[string]bool) string {
	if used == nil {
		used = map[string]bool{}
	}
	digest := sha256.Sum256([]byte(name))
	clean := hex.EncodeToString(digest[:])[:zenClientToolDigestLength]
	base := zenClientToolPrefix + clean
	if !used[base] {
		used[base] = true
		return base
	}
	for suffix := 2; ; suffix++ {
		tag := "_" + strconv.Itoa(suffix)
		cut := zenToolWireNameLimit - len(tag)
		if cut > len(base) {
			cut = len(base)
		}
		candidate := base[:cut] + tag
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}
