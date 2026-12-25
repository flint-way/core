//go:build ignore

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: mock_mcp_server <tools_json> <call_json>")
		os.Exit(1)
	}
	toolsResp := os.Args[1]
	callResp := os.Args[2]

	sleep := time.Duration(0)
	if v := os.Getenv("MOCK_SLEEP"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			sleep = d
		}
	}

	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()

	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		var id json.RawMessage
		_ = json.Unmarshal(req["id"], &id)
		var method string
		_ = json.Unmarshal(req["method"], &method)

		resp := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      string(id),
		}

		switch method {
		case "initialize":
			resp["result"] = map[string]interface{}{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]interface{}{
					"tools": map[string]interface{}{},
				},
				"serverInfo": map[string]interface{}{
					"name":    "mock-mcp",
					"version": "0.1.0",
				},
			}
		case "tools/list":
			resp["result"] = json.RawMessage(toolsResp)
		case "tools/call":
			if sleep > 0 {
				time.Sleep(sleep)
			}
			resp["result"] = json.RawMessage(callResp)
		default:
			resp["error"] = map[string]interface{}{
				"code":    -32601,
				"message": "method not found",
			}
		}
		b, _ := json.Marshal(resp)
		out.WriteString(string(b) + "\n")
		out.Flush()
	}
}
