package remote

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var errWASchema = errors.New("O MCP de WhatsApp anunciou um schema que não pode ser validado.")
var errWAArgs = errors.New("Argumentos do WhatsApp inválidos, ausentes ou desconhecidos no schema anunciado.")

type localOnlySchemaLoader struct{}

func (localOnlySchemaLoader) Load(string) (any, error) { return nil, errWASchema }

// Limit the dialect to assertion keywords we can enforce. Unknown formats,
// vocabularies and references are rejected rather than silently ignored.
func supportedWASchema(value any, depth int) bool {
	if depth > 24 {
		return false
	}
	if _, ok := value.(bool); ok {
		return true
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return false
	}
	for k, v := range obj {
		switch k {
		case "$schema":
			if depth != 0 || v != "https://json-schema.org/draft/2020-12/schema" {
				return false
			}
		case "type", "required", "enum", "const", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "pattern", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "dependentRequired", "title", "description", "default", "examples", "deprecated", "readOnly", "writeOnly":
		case "format":
			name, _ := v.(string)
			if !slices.Contains([]string{"date-time", "date", "time", "duration", "email", "hostname", "ipv4", "ipv6", "uri", "uri-reference", "uuid", "regex", "json-pointer", "relative-json-pointer"}, name) {
				return false
			}
		case "properties":
			props, ok := v.(map[string]any)
			if !ok {
				return false
			}
			for _, child := range props {
				if !supportedWASchema(child, depth+1) {
					return false
				}
			}
		case "additionalProperties", "propertyNames", "items":
			if !supportedWASchema(v, depth+1) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func compileWASchema(schema map[string]any) (*jsonschema.Schema, error) {
	if schema["type"] != "object" || !supportedWASchema(schema, 0) {
		return nil, errWASchema
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.UseLoader(localOnlySchemaLoader{})
	const resource = "urn:megamind:whatsapp-input"
	if c.AddResource(resource, schema) != nil {
		return nil, errWASchema
	}
	validator, err := c.Compile(resource)
	if err != nil {
		return nil, errWASchema
	}
	return validator, nil
}

func decodeValue(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(out)
}

func object(m map[string]any, key string) map[string]any { v, _ := m[key].(map[string]any); return v }

// waWriteFields are the arguments of a tool that sends; nil for one that reads.
func waWriteFields(name string) []string {
	switch name {
	case "chat_send_message":
		return []string{"account", "chat_id", "text"}
	case "whatsapp_account_send_message":
		return []string{"account", "phone", "text"}
	case "message_reply":
		return []string{"account", "reply_to", "text"}
	case "message_react":
		return []string{"account", "message_uid", "reaction"}
	}
	return nil
}

// Only simple property and array-item schemas reach this function. Closing
// these objects cannot change the semantics of a composition branch.
func closeWAObjects(value any) any {
	if value == true {
		return map[string]any{"additionalProperties": false}
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if typ, ok := obj["type"].(string); !ok || typ == "object" {
		obj["additionalProperties"] = false
	}
	if props := object(obj, "properties"); props != nil {
		for key, child := range props {
			props[key] = closeWAObjects(child)
		}
	}
	if child, ok := obj["items"]; ok {
		obj["items"] = closeWAObjects(child)
	}
	return obj
}

func fieldsAsJSON(fields []string) []any {
	out := make([]any, len(fields))
	for i, v := range fields {
		out[i] = v
	}
	return out
}

type waValidators struct{ upstream, closed *jsonschema.Schema }

func prepareWASchema(raw json.RawMessage) (map[string]any, *waValidators, error) {
	var tool map[string]any
	if len(raw) > 64<<10 || decodeValue(raw, &tool) != nil {
		return nil, nil, errWASchema
	}
	name, _ := tool["name"].(string)
	schema := object(tool, "inputSchema")
	upstream, err := compileWASchema(schema)
	if err != nil {
		return nil, nil, err
	}
	// Copy the announced schema so the upstream validator and the public
	// closed schema are independent.
	var published map[string]any
	if decodeValue(raw, &tool) != nil {
		return nil, nil, errWASchema
	}
	published = closeWAObjects(object(tool, "inputSchema")).(map[string]any)
	if fields := waWriteFields(name); fields != nil {
		props := map[string]any{}
		announced := object(published, "properties")
		for _, field := range fields {
			value, ok := announced[field]
			if !ok {
				return nil, nil, errWASchema
			}
			props[field] = value
		}
		if required, ok := published["required"].([]any); ok {
			for _, field := range required {
				key, _ := field.(string)
				if !slices.Contains(fields, key) {
					return nil, nil, errWASchema
				}
			}
		}
		published["properties"], published["required"] = props, fieldsAsJSON(fields)
	}
	tool["inputSchema"] = published
	validator, err := compileWASchema(published)
	if err != nil {
		return nil, nil, err
	}
	return tool, &waValidators{upstream, validator}, nil
}

func validateWAArgs(tools []json.RawMessage, name string, args map[string]any) error {
	for _, raw := range tools {
		var entry struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &entry) != nil || entry.Name != name {
			continue
		}
		_, schema, err := prepareWASchema(raw)
		if err != nil {
			return err
		}
		if args == nil {
			args = map[string]any{}
		}
		if schema.upstream.Validate(args) != nil || schema.closed.Validate(args) != nil {
			return errWAArgs
		}
		return nil
	}
	return errWASchema
}

func canonicalWA(name string, args map[string]any) (map[string]any, error) {
	keys := waWriteFields(name)
	if len(args) != len(keys) {
		return nil, errWAArgs
	}
	out := map[string]any{}
	for _, k := range keys {
		value, ok := args[k].(string)
		if !ok || (strings.TrimSpace(value) == "" && !(k == "reaction" && value == "")) || len(value) > 64<<10 || strings.ContainsRune(value, 0) {
			return nil, errWAArgs
		}
		out[k] = value
	}
	return out, nil
}
