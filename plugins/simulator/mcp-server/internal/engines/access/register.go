package access

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const shareGraphDesc = "Share a graph (or one layer) WITH its contents — the only correct way to share a graph. " +
	"Give it the Graphs root actor (or a layer actor), the grantee and view/modify/remove. " +
	"It first shows what will happen: the default confirm=false is a read-only dry run that resolves the root's layers and " +
	"every actor placed on them and returns how many objects would change, expectedOwnerEmails (per owner: one " +
	"\"Access changed\" e-mail for each changed actor that someone other than you owns — notify=false does NOT suppress " +
	"these), predictedSkipped (nodes you hold no access to, which the backend passes over silently), notReached (nested " +
	"layers/graphs, non-layer children) and a confirmToken. " +
	"To apply, call again with the same arguments, confirm=true and that confirmToken. If nobody would be e-mailed it just " +
	"shares. If the share would e-mail other people (owners of actors in the graph) it is REFUSED by default: the dry run " +
	"already says so (wouldRefuse=true, emailPolicy=\"refuse\", no confirmToken), so do not try confirm — tell the user the " +
	"counts and that the share has to be made by a person in the Simulator UI. No argument changes this, so do not look " +
	"for one. Only when the server operator has set SIMULATOR_SHARE_EMAILS=ask (emailPolicy=\"ask\") is such a share put " +
	"to the USER, who is asked directly by the client to confirm; nothing is written unless they accept, and a client that " +
	"cannot ask gets a refusal. " +
	"It also refuses when part of the graph cannot be read, when the share would reduce access the grantee already holds, " +
	"when the grantee is a group without allowGroup=true, or when the graph changed since the dry run (run the dry run again). " +
	"After a refusal do not fall back to saveAccessRules or bulkSaveAccessRules: they send the same e-mails and ask nobody. " +
	"An applied share makes exactly one save on the root with notify=false, waits briefly for the async cascade and reports " +
	"covered / partial / notCovered. It never uses bulkSaveAccessRules and never loops over nodes — neither should you. " +
	"A share is a snapshot: finish building the graph first, and run shareGraph again after adding actors. " +
	"Accounts, attachments and sign/ds/execute are never covered — see neverCovered in the result."

// elicitationAsker asks the person at the client through MCP elicitation. It
// reports asked=false when the client did not declare the capability or the
// request failed, and accepts only an explicit accept with the box ticked.
func elicitationAsker(s *server.MCPServer) askFunc {
	return func(ctx context.Context, message string) (accepted, asked bool) {
		session, ok := server.ClientSessionFromContext(ctx).(server.SessionWithClientInfo)
		if !ok || session.GetClientCapabilities().Elicitation == nil {
			return false, false
		}
		result, err := s.RequestElicitation(ctx, mcp.ElicitationRequest{
			Params: mcp.ElicitationParams{
				Message: message,
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"sendEmailsAndShare": map[string]any{
							"type":        "boolean",
							"title":       "Send these e-mails and share",
							"description": "Tick to confirm. Leave unticked, decline or cancel to change nothing.",
							"default":     false,
						},
					},
					"required": []string{"sendEmailsAndShare"},
				},
			},
		})
		if err != nil || result == nil {
			return false, false
		}
		if result.Action != mcp.ElicitationResponseActionAccept {
			return false, true
		}
		content, _ := result.Content.(map[string]any)
		yes, _ := content["sendEmailsAndShare"].(bool)
		return yes, true
	}
}

// Register adds the access engine tools to the MCP server.
func Register(s *server.MCPServer) {
	s.AddTool(
		mcp.NewTool("shareGraph",
			mcp.WithDescription(shareGraphDesc),
			mcp.WithString("rootId", mcp.Required(),
				mcp.Description("UUID of the Graphs root actor (shares all its layers and their actors) or of one layer actor (shares that layer's actors).")),
			mcp.WithNumber("userId",
				mcp.Description("Grantee: workspace user id (resolve with searchUsers — never guess; not the user's twin actor id). Pass userId or groupId.")),
			mcp.WithNumber("groupId",
				mcp.Description("Grantee: group id. Every member gets access, so confirm=true is refused unless allowGroup=true — ask the user first.")),
			mcp.WithBoolean("allowGroup",
				mcp.Description("Set true only after the user explicitly agreed to share with the whole group. Default false.")),
			mcp.WithObject("privs", mcp.Required(),
				mcp.Description("{view, modify, remove} booleans. view is implied by the others. sign/ds/execute are rejected: a graph share never carries them. Ask for at least what the grantee already holds: a share that would reduce existing access is refused."),
				mcp.Properties(map[string]any{
					"view":   map[string]any{"type": "boolean"},
					"modify": map[string]any{"type": "boolean"},
					"remove": map[string]any{"type": "boolean"},
				})),
			mcp.WithBoolean("confirm",
				mcp.Description("false (default): dry run, changes nothing. true: apply — needs confirmToken from a dry run of the same share.")),
			mcp.WithString("confirmToken",
				mcp.Description("The confirmToken returned by the dry run (valid 10 minutes, for the same login, workspace and environment, and only while the graph and the e-mail forecast stay as shown). Required with confirm=true; without a matching token nothing is written and a fresh dry run is returned.")),
			mcp.WithNumber("callerUserId",
				mcp.Description("Optional, informational only: echoed in the result. It never changes the e-mail count — your own actors are recognised from the OAuth token only; with an API key every owned actor is counted.")),
			mcp.WithNumber("waitSeconds",
				mcp.Description("How long confirm=true waits for the async cascade before reporting (default 20, max 25). On timedOut the share is done and still cascading: read coverage later with a dry run, do not re-send.")),
		),
		shareGraphHandler(elicitationAsker(s)),
	)
}
