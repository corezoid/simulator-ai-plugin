package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	mcpserver "github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/app/mcpserver"
	"github.com/mark3labs/mcp-go/server"
)

// maxInstructionsBytes bounds the instructions: a host puts them into every session.
const maxInstructionsBytes = 600

// The workspace servers (local and hosted) send the graph rule in initialize and
// server/discover; the per-actor server and an actor-bound session of the
// stateless server send none.
func TestInitializeInstructions(t *testing.T) {
	if n := len(mcpserver.Instructions); n > maxInstructionsBytes {
		t.Errorf("Instructions is %d bytes, over %d", n, maxInstructionsBytes)
	}
	notUsed := func() (string, error) { return "", errors.New("not used") }
	stateless := func() (*server.MCPServer, error) {
		s, _, err := mcpserver.New(mcpserver.Options{Stateless: true, AuthHeader: notUsed})
		return s, err
	}
	initialize := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	discover := json.RawMessage(`{"jsonrpc":"2.0","id":2,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"t","version":"0"}}}}`)
	for name, tc := range map[string]struct {
		build   func() (*server.MCPServer, error)
		actor   string
		message json.RawMessage
		want    string
	}{
		"local": {build: func() (*server.MCPServer, error) {
			s, _, err := mcpserver.New(mcpserver.Options{AuthHeader: notUsed})
			return s, err
		}, want: mcpserver.Instructions},
		"stateless":                      {build: stateless, want: mcpserver.Instructions},
		"stateless actor-bound":          {build: stateless, actor: "act-XYZ"},
		"stateless discover":             {build: stateless, message: discover, want: mcpserver.Instructions},
		"stateless actor-bound discover": {build: stateless, actor: "act-XYZ", message: discover},
		"actor": {build: func() (*server.MCPServer, error) {
			s, _, err := mcpserver.NewActorServer("act-XYZ", mcpserver.Options{})
			return s, err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			srv, err := tc.build()
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			ctx := context.Background()
			if tc.actor != "" {
				ctx = mcpserver.WithActorID(ctx, tc.actor)
			}
			message := tc.message
			if message == nil {
				message = initialize
			}
			raw, err := json.Marshal(srv.HandleMessage(ctx, message))
			if err != nil {
				t.Fatal(err)
			}
			var reply struct {
				Result *struct {
					Instructions string `json:"instructions"`
				} `json:"result"`
			}
			if err := json.Unmarshal(raw, &reply); err != nil || reply.Result == nil {
				t.Fatalf("reply: %s %v", raw, err)
			}
			if reply.Result.Instructions != tc.want {
				t.Errorf("instructions = %q, want %q", reply.Result.Instructions, tc.want)
			}
		})
	}
}
