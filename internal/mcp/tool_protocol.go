package mcp

import (
	"encoding/json"
	"fmt"
	"slices"
)

const (
	legacyProtocolVersion = "2024-11-05"
	latestProtocolVersion = "2025-11-25"
)

func negotiateProtocol(requested string) string {
	switch requested {
	case "":
		return legacyProtocolVersion
	case legacyProtocolVersion, "2025-03-26", "2025-06-18", latestProtocolVersion:
		return requested
	default:
		return latestProtocolVersion
	}
}

func validateToolArgs(schema, args map[string]any) error {
	props, _ := schema["properties"].(map[string]any)
	for key, value := range args {
		prop, ok := props[key].(map[string]any)
		if !ok {
			return fmt.Errorf("unknown argument: %s", key)
		}
		switch prop["type"] {
		case "string":
			str, ok := value.(string)
			if !ok {
				return fmt.Errorf("argument %q must be a string", key)
			}
			if values, ok := prop["enum"].([]string); ok && !slices.Contains(values, str) {
				return fmt.Errorf("invalid %s %q (want one of %v)", key, str, values)
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("argument %q must be a boolean", key)
			}
		case "integer":
			n, ok := value.(json.Number)
			if !ok {
				return fmt.Errorf("argument %q must be an integer", key)
			}
			i, err := n.Int64()
			if err != nil {
				return fmt.Errorf("argument %q must be a signed 64-bit integer", key)
			}
			if minimum, ok := prop["minimum"].(int); ok && i < int64(minimum) {
				return fmt.Errorf("argument %q must be at least %d", key, minimum)
			}
		}
	}
	required, _ := schema["required"].([]string)
	for _, key := range required {
		if _, ok := args[key]; !ok {
			return fmt.Errorf("missing required argument: %s", key)
		}
	}
	return nil
}

// outputWrapper gives array and text results a named property when the
// negotiated protocol expects a structured object.
func outputWrapper(tool string) string {
	switch tool {
	case "get_workers":
		return "workers"
	case "list_filter_fields":
		return "fields"
	case "start_pcap":
		return "message"
	default:
		return ""
	}
}

func toolOutputSchema(tool string) map[string]any {
	properties := map[string]any{}
	required := []string{}
	add := func(key, kind string) {
		properties[key] = map[string]any{"type": kind}
		required = append(required, key)
	}
	switch tool {
	case "list_entries":
		add("entries", "array")
		add("nextCursor", "string")
		add("truncated", "boolean")
	case "get_entry":
		add("id", "string")
		add("request", "object")
		add("response", "object")
	case "get_stats":
		add("totalEntries", "integer")
	case "get_traffic_summary", "list_namespaces", "list_workloads":
		add("groups", "array")
		add("total", "integer")
	case "get_service_graph":
		add("edges", "array")
	case "get_timeline":
		add("bucketSeconds", "integer")
		add("buckets", "array")
	case "diff_traffic":
		add("windows", "object")
		add("coverage", "object")
		add("groups", "array")
		add("totalGroups", "integer")
		add("truncated", "boolean")
	case "find_error_clusters":
		add("clusters", "array")
		add("coverage", "object")
		add("totalClusters", "integer")
		add("truncated", "boolean")
	case "get_capture_status":
		add("mode", "string")
		add("state", "string")
		add("capturing", "boolean")
		add("workers", "object")
	case "find_policy_verdicts":
		add("hubble", "object")
		add("coverage", "object")
		add("matches", "array")
		add("truncated", "boolean")
	case "compare_http_examples":
		add("failure", "object")
		add("matchedOn", "array")
		add("coverage", "object")
	case "get_namespace_flows":
		add("enabled", "boolean")
		add("edges", "array")
	case "get_appsec_status":
		add("enabled", "boolean")
	case "get_workers", "list_filter_fields":
		add(outputWrapper(tool), "array")
	case "start_pcap":
		add(outputWrapper(tool), "string")
	}
	return map[string]any{"type": "object", "properties": properties, "required": required}
}

func structuredResult(name, text string) (json.RawMessage, error) {
	data := json.RawMessage(text)
	if name == "start_pcap" {
		b, err := json.Marshal(text)
		if err != nil {
			return nil, err
		}
		data = b
	}
	if key := outputWrapper(name); key != "" {
		return json.Marshal(map[string]json.RawMessage{key: data})
	}
	return data, nil
}
