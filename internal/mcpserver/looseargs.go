package mcpserver

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
)

// unmarshalArgs reads a tool call's arguments into the struct args points
// to, taking "true", "3" or "[\"a\"]" where a bool, a number or a list is
// meant.
//
// Claude Code keeps the tool definitions a conversation first loaded, also
// when it is resumed next to a newer ccdash mcp. An argument added since
// then still reaches us when the model passes it, but as a string: the
// client has no type for it.
func unmarshalArgs(raw json.RawMessage, args any) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return json.Unmarshal(raw, args)
	}
	t := reflect.TypeOf(args).Elem()
	for i := range t.NumField() {
		key, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		v, ok := m[key]
		if !ok {
			continue
		}
		var s string
		if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &s) != nil {
			continue
		}
		s = strings.TrimSpace(s)
		ft := t.Field(i).Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch ft.Kind() {
		case reflect.Bool:
			if s == "true" || s == "false" {
				m[key] = json.RawMessage(s)
			}
		case reflect.Int, reflect.Int64, reflect.Float64:
			if _, err := strconv.ParseFloat(s, 64); err == nil && json.Valid([]byte(s)) {
				m[key] = json.RawMessage(s)
			}
		case reflect.Slice:
			if strings.HasPrefix(s, "[") && json.Valid([]byte(s)) {
				m[key] = json.RawMessage(s)
			}
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, args)
}
