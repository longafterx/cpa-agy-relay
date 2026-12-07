package agy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const searchToolName = "relay_responses_search"

type toolIdentity struct{ Kind, Namespace, Name string }

func toolKey(namespace, name string) string {
	if namespace == "" && !strings.HasPrefix(name, "relay_responses_") {
		return name
	}
	digest := sha256.Sum256([]byte(namespace + "\x00" + name))
	return fmt.Sprintf("relay_responses_%x", digest[:12])
}

func (t *turnRequest) addTool(raw json.RawMessage, namespace, groupDescription string, discovered bool) error {
	var def struct {
		Type, Name, Description, Execution string
		Deferred                           bool `json:"defer_loading"`
		Format, Parameters                 json.RawMessage
		Tools                              []json.RawMessage
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		return inputError("invalid Responses tool")
	}
	// Codex includes hosted web search even for turns that only need client tools.
	// Record its declaration for tool_choice without exposing it as a client call.
	if def.Type == "web_search" && namespace == "" && !discovered {
		t.hostedWebSearch = true
		return nil
	}
	if def.Deferred && !discovered {
		return nil
	}
	if def.Type == "namespace" {
		if namespace != "" || def.Name == "" {
			return inputError("invalid tool namespace")
		}
		for _, child := range def.Tools {
			if err := t.addTool(child, def.Name, def.Description, discovered); err != nil {
				return err
			}
		}
		return nil
	}
	id := toolIdentity{Kind: def.Type, Namespace: namespace, Name: def.Name}
	key := toolKey(namespace, def.Name)
	switch def.Type {
	case "function", "custom":
		if def.Name == "" {
			return inputError("missing Responses tool name")
		}
	case "tool_search":
		if def.Execution != "client" {
			return inputError("agy supports client-executed tool_search only")
		}
		key = searchToolName
	default:
		return inputError(fmt.Sprintf("unsupported Responses tool %q: agy can relay client tools only", def.Type))
	}
	if def.Type == "function" && key == def.Name && namespace == "" {
		return t.rememberTool(key, id, raw, discovered)
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(raw, &spec); err != nil {
		return err
	}
	set := func(k, v string) { spec[k], _ = json.Marshal(v) }
	set("name", key)
	set("type", "function")
	desc := def.Description
	if namespace != "" {
		desc = fmt.Sprintf("%s.%s (%s)\n%s", namespace, def.Name, groupDescription, desc)
	}
	if def.Type == "custom" {
		desc += "\nSupply the exact raw tool input in the input string."
		if len(def.Format) > 0 {
			desc += "\nInput format: " + string(def.Format)
		}
		spec["parameters"] = json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"],"additionalProperties":false}`)
	}
	if def.Type == "tool_search" {
		if desc == "" {
			desc = "Search for deferred client tools and load matching declarations."
		}
		if len(def.Parameters) == 0 {
			spec["parameters"] = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)
		}
	}
	set("description", desc)
	specRaw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	return t.rememberTool(key, id, specRaw, discovered)
}

func (t *turnRequest) rememberTool(key string, id toolIdentity, raw json.RawMessage, discovered bool) error {
	if prev, ok := t.identities[key]; ok {
		if discovered && prev == id {
			for _, existing := range t.Tools {
				if canonJSON(existing) == canonJSON(raw) {
					return nil
				}
			}
		}
		return inputError("duplicate Responses tool " + key)
	}
	t.identities[key] = id
	t.Tools = append(t.Tools, raw)
	return nil
}

func (t *turnRequest) selectTools() error {
	specs := t.Tools
	find := func(choice map[string]any) (string, error) {
		kind, _ := choice["type"].(string)
		name, _ := choice["name"].(string)
		ns, _ := choice["namespace"].(string)
		key := toolKey(ns, name)
		if kind == "tool_search" {
			key = searchToolName
		}
		id, ok := t.identities[key]
		if !ok || id.Kind != kind {
			return "", inputError("tool_choice names an unavailable tool")
		}
		return key, nil
	}
	switch choice := t.ToolChoice.(type) {
	case nil:
		return nil
	case string:
		switch choice {
		case "auto":
			return nil
		case "none":
			t.Tools = nil
			return nil
		case "required":
			t.requiredTool = true
		default:
			return inputError("unknown Responses tool_choice")
		}
	case map[string]any:
		allowed := []string{}
		allowsHostedSearch := false
		if choice["type"] == "allowed_tools" {
			mode, _ := choice["mode"].(string)
			if mode != "required" && mode != "auto" {
				return inputError("invalid allowed_tools mode")
			}
			t.ToolChoice = mode
			t.requiredTool = mode == "required"
			list, _ := choice["tools"].([]any)
			for _, v := range list {
				m, _ := v.(map[string]any)
				if m["type"] == "web_search" && t.hostedWebSearch {
					allowsHostedSearch = true
					continue
				}
				key, err := find(m)
				if err != nil {
					return err
				}
				allowed = append(allowed, key)
			}
		} else {
			if choice["type"] == "web_search" {
				return inputError("OpenAI-hosted web_search is unavailable through agy")
			}
			key, err := find(choice)
			if err != nil {
				return err
			}
			allowed = append(allowed, key)
			t.requiredTool = true
			t.ToolChoice = map[string]any{"type": "function", "name": key}
		}
		t.Tools = []json.RawMessage{}
		for _, spec := range specs {
			var f struct{ Name string }
			_ = json.Unmarshal(spec, &f)
			if slices.Contains(allowed, f.Name) {
				t.Tools = append(t.Tools, spec)
			}
		}
		if len(t.Tools) == 0 && !allowsHostedSearch {
			return inputError("tool_choice selected no tools")
		}
	default:
		return inputError("invalid Responses tool_choice")
	}
	if t.requiredTool && len(t.Tools) == 0 {
		if t.hostedWebSearch {
			return inputError("tool_choice requires a tool, but OpenAI-hosted web_search is unavailable through agy")
		}
		return inputError("tool_choice requires a declared tool")
	}
	return nil
}
