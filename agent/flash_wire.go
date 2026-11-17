package agent

// Byte-preserving JSON helpers for the Flash wire path.
//
// Everything here exists for one reason: prompt caches match a byte PREFIX, so
// any transformation of the request body must leave every byte it is not
// deliberately changing exactly as norma wrote it. Unmarshal → edit → Marshal
// cannot be used: Go sorts map keys, which changes the first byte and destroys
// the cache. So these helpers locate spans and splice.

import (
	"bytes"
	"encoding/json"
)

// reorderToolsBeforeMessages moves the "tools" member ahead of "messages".
//
// norma serializes the body from a struct that declares Messages before Tools:
//
//	{"model":…,"messages":[ …grows every turn… ],"tools":[ …~5k tokens… ],…}
//
// Appending a turn lengthens `messages`, pushing the whole `tools` block right.
// The cached prefix therefore ends where `messages` ends, and the tool schemas
// are re-processed on every call.
//
// Measured against one identical payload, only the field order differing:
//
//	messages-then-tools : second call hit 24.9%
//	tools-then-messages : second call hit 98.2%
//
// and live traffic agrees: requests under 30k input (tools = 17-50% of the body)
// had a 19.6% median hit rate, while requests over 50k (tools diluted under 10%)
// had 73.6%.
//
// JSON object member order carries no meaning to the API, so the reordered body
// is accepted unchanged.
func reorderToolsBeforeMessages(data []byte) []byte {
	msgKey, _, msgEnd, okMsg := topLevelMember(data, "messages")
	toolKey, _, toolEnd, okTools := topLevelMember(data, "tools")
	if !okMsg || !okTools || msgKey > toolKey {
		return data // absent, or already in the good order
	}
	// Move the whole `"messages":<value>` member after the whole `"tools":<value>`
	// member — KEY INCLUDED. Splicing only the values would leave the "messages"
	// key sitting in front of the tools value, which silently produces
	// {"messages":[<tools>],…} — valid JSON with the wrong meaning.
	//
	//   data = <head> "messages":<msg> , "tools":<tools> <tail>
	//   out  = <head> "tools":<tools> , "messages":<msg> <tail>
	out := make([]byte, 0, len(data))
	out = append(out, data[:msgKey]...)              // head, up to the messages key
	out = append(out, data[toolKey:toolEnd]...)      // "tools":<tools>
	out = append(out, ',')
	out = append(out, data[msgKey:msgEnd]...)        // "messages":<msg>
	out = append(out, data[toolEnd:]...)             // everything after tools
	return out
}

// topLevelMember returns where a root member starts (its opening quote), where
// its value starts, and where that value ends.
func topLevelMember(data []byte, key string) (keyStart, valStart, valEnd int, ok bool) {
	needle := `"` + key + `":`
	idx := 0
	for {
		i := indexFrom(data, needle, idx)
		if i < 0 {
			return 0, 0, 0, false
		}
		// i sits on the opening quote of the key, at depth 1 for a root member.
		if depthAt(data, i) == 1 {
			v := i + len(needle)
			for v < len(data) && isJSONSpace(data[v]) {
				v++
			}
			e := matchJSONValue(data, v)
			if e < 0 {
				return 0, 0, 0, false
			}
			return i, v, e, true
		}
		idx = i + len(needle)
	}
}

// depthAt counts open braces/brackets strictly BEFORE position i.
//
// The count is taken before consuming data[i] itself, which matters: at the
// opening quote of a root-level key the root "{" has already been counted
// (depth 1), and the quote must not be treated as entering a string for the
// purposes of this position.
func depthAt(data []byte, i int) int {
	depth := 0
	inStr := false
	esc := false
	for j := 0; j < i && j < len(data); j++ {
		c := data[j]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		}
	}
	return depth
}

// matchJSONValue returns the index just past the JSON value starting at i.
func matchJSONValue(data []byte, i int) int {
	if i >= len(data) {
		return -1
	}
	if data[i] == '"' {
		esc := false
		for j := i + 1; j < len(data); j++ {
			if esc {
				esc = false
				continue
			}
			switch data[j] {
			case '\\':
				esc = true
			case '"':
				return j + 1
			}
		}
		return -1
	}
	if data[i] != '{' && data[i] != '[' {
		for j := i; j < len(data); j++ { // number / true / false / null
			if data[j] == ',' || data[j] == '}' || isJSONSpace(data[j]) {
				return j
			}
		}
		return len(data)
	}
	depth := 0
	inStr := false
	esc := false
	for j := i; j < len(data); j++ {
		c := data[j]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return j + 1
			}
		}
	}
	return -1
}

func isJSONSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

func indexFrom(hay []byte, needle string, from int) int {
	if from >= len(hay) {
		return -1
	}
	i := bytes.Index(hay[from:], []byte(needle))
	if i < 0 {
		return -1
	}
	return from + i
}

// patchFlashReasoning sets reasoning_content to "" on the assistant tool-call
// turns that need it, WITHOUT re-serializing the request.
//
// The obvious implementation — unmarshal into a map, edit the field, marshal
// back — destroys prompt caching, because Go marshals maps in KEY-SORTED order
// while norma builds the body in struct-declaration order. The bytes then differ
// from the first character: measured on a live solver run, calls that needed a
// rewrite went from {model,messages,tools,max_tokens,stream,stream_options} to
// {max_tokens,messages,model,stream,stream_options,tools} and their cached-token
// count stopped growing (a flat +2176 per call — just the system prompt — while
// the input grew 10-60k per turn).
func patchFlashReasoning(data []byte) []byte {
	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil {
		return data
	}
	rawMessages, ok := body["messages"]
	if !ok {
		return data
	}
	var messages []json.RawMessage
	if json.Unmarshal(rawMessages, &messages) != nil {
		return data
	}

	type splice struct {
		start, end int
		repl       []byte
	}
	var all []splice
	searchFrom := bytes.Index(data, rawMessages)
	if searchFrom < 0 {
		return data
	}
	cursor := searchFrom

	for _, raw := range messages {
		idx := bytes.Index(data[cursor:], raw)
		if idx < 0 {
			return data // shape we do not understand; leave the body untouched
		}
		msgStart := cursor + idx
		cursor = msgStart + len(raw)

		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		var role string
		_ = json.Unmarshal(m["role"], &role)
		if role != "assistant" || len(m["tool_calls"]) == 0 {
			continue
		}
		var value string
		_ = json.Unmarshal(m["reasoning_content"], &value)
		placeholder := value == "(reasoning elided by context compaction)"
		// A tool-call turn with NO reasoning_content also needs one: Flash's
		// thinking mode rejects a replayed assistant tool turn that omits it.
		rc, hasField := m["reasoning_content"]
		absent := !hasField || len(rc) == 0 || string(rc) == "null"
		if !placeholder && !absent {
			continue
		}
		if placeholder {
			at := bytes.Index(raw, rc)
			if at < 0 {
				continue
			}
			all = append(all, splice{start: msgStart + at, end: msgStart + at + len(rc), repl: []byte(`""`)})
			continue
		}
		// Absent field: insert it right after the role member, which is the first
		// key norma emits for every message.
		roleRaw := m["role"]
		at := bytes.Index(raw, roleRaw)
		if at < 0 {
			continue
		}
		pos := msgStart + at + len(roleRaw)
		all = append(all, splice{start: pos, end: pos, repl: []byte(`,"reasoning_content":""`)})
	}
	if len(all) == 0 {
		return data
	}
	out := make([]byte, 0, len(data))
	prev := 0
	for _, sp := range all {
		out = append(out, data[prev:sp.start]...)
		out = append(out, sp.repl...)
		prev = sp.end
	}
	return append(out, data[prev:]...)
}
