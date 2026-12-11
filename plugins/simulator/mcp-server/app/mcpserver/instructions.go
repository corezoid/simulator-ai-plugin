package mcpserver

import (
	"context"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/apiclient"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Instructions is sent in the initialize (and server/discover) response of the
// workspace servers, so the model learns what a graph is even with no skill
// loaded. The simulator-graph skill holds the detailed rule. A session bound to
// one actor gets none (NewActorServer, or an actor-bound session of the stateless
// server): it cannot link several actors to each other.
const Instructions = "A Simulator.Company graph is actors (nodes) and the links (edges) between them, " +
	"placed on a layer; nodes without edges are a list, not a graph. " +
	"When you put actors on a layer, create and place on it the links the user states or the content makes plain " +
	"(steps of a process, a parent and its parts), unless the user asks otherwise. " +
	"An actor-typed field already creates its link, not on your layer: place that link, do not create another. " +
	"Ask when a relationship is unclear. Details: the simulator-graph skill, if installed."

// instructionHooks drop the instructions from the initialize and server/discover
// answers of an actor-bound session of the stateless server.
func instructionHooks() *server.Hooks {
	hooks := &server.Hooks{}
	hooks.AddAfterInitialize(func(ctx context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
		if apiclient.ActorIDFromContext(ctx) != "" {
			result.Instructions = ""
		}
	})
	hooks.AddAfterDiscover(func(ctx context.Context, _ any, _ *mcp.DiscoverRequest, result *mcp.DiscoverResult) {
		if apiclient.ActorIDFromContext(ctx) != "" {
			result.Instructions = ""
		}
	})
	return hooks
}
