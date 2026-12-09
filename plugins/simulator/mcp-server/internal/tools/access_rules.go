package tools

import "strings"

// privsDesc documents the per-rule `privs` object shared by every save operation.
const privsDesc = "Privilege flags: " +
	"{view, modify, remove (all booleans, required), sign, ds, execute (optional booleans)}. " +
	"`view` is implied when any other privilege is set, except in the actors access of a system form " +
	"(see saveTemplateActorsAccess), where `view` must be set explicitly."

// ruleDesc documents one entry of the access-rule body array.
const ruleDesc = "Array of rule operations. Each item = " +
	"{action:\"create\"|\"update\"|\"delete\", data:{...}}. " +
	"`data` identifies the grantee by exactly one of userId | saId | groupId, " +
	"plus `privs` (" + privsDesc + ") and optional " +
	"`reactionOrders`:{sign,ds,execute} (positive integers ordering signature/DS/execute reactions; " +
	"same number = parallel, higher waits for lower). reactionOrders is optional: pass it only to set a sequence. " +
	"A user holding sign/ds/execute without an order is still required for completion; once anyone on the object " +
	"has an order, such a user acts after the ordered ones. On update of an actor's own access, resend reactionOrders " +
	"to keep the sequence — omitting it clears the stored order (a graph/layer cascade never touches sign/ds/execute " +
	"or their orders on the actors inside). " +
	"For action=\"delete\", `data` needs only the grantee id."

// ownerEmailNote is the side effect every save on an actor has and no flag
// turns off (pong-server accessChangedOnOwnedActorEmailNotification).
const ownerEmailNote = "Each actor whose rules change, when its owner is not you, makes the server e-mail that owner " +
	"(\"Access changed: <title>\") — notify=false does NOT suppress this e-mail. "

// accessObjTypes are the ACCESS_OBJ_TYPE values accepted by the generic routes.
var accessObjTypes = []string{"actor", "form", "account", "templateActors", "formTemplate", "treeLayer"}

// accessRuleOps — manage who can view/modify/remove/sign/execute an object
// (actor, form/account template, or account). Mirrors the backend access_rules
// public API. Grants are applied asynchronously: save calls return a taskId.
var accessRuleOps = []Operation{
	{
		Name: "getAccessRules", Method: "GET", Path: "/access_rules/{objType}/{objId}",
		Summary: "List the users/groups that have access to an object, with their privileges. " +
			"Works for actors, forms, accounts and templates — pick objType accordingly.",
		Params: []Param{
			{Name: "objType", In: InPath, Type: "string", Required: true, Enum: accessObjTypes, Desc: "Object kind."},
			{Name: "objId", In: InPath, Type: "string", Required: true, Desc: "Object id (actor UUID, or numeric form/account id as a string)."},
			{Name: "limit", In: InQuery, Type: "number", Desc: "Page size (1-200, default 200)."},
			{Name: "offset", In: InQuery, Type: "number", Desc: "Page offset (default 0)."},
		},
	},
	{
		Name: "saveAccessRules", Method: "POST", Path: "/access_rules/{objType}/{objId}",
		Summary: "Grant, change or revoke access on ONE object (actor, form, account, template). " +
			"Applied asynchronously — returns a taskId. Use action=create/update/delete per grantee. " +
			"To share a GRAPH or a LAYER with its contents use shareGraph instead — it counts the e-mails first and verifies the result. " +
			"A rule saved on a Graphs root or a layer actor always cascades to the graph's layers and to every actor placed on them " +
			"(view/modify/remove only, a snapshot: actors placed later are not covered, nodes you hold no access to are skipped " +
			"without an error). " + ownerEmailNote +
			"This tool does not count those e-mails or ask anyone: before a change that touches actors owned by other people, " +
			"tell the user how many owners will be e-mailed and ask. Never call it in a loop over many actors owned by other " +
			"people without the user's explicit OK, and always pass notify=false unless the user asked for a notification. The taskId cannot be polled with getTaskStatus (it serves export/import tasks only): confirm the " +
			"result with getAccessRules. " +
			"objType=templateActors is the same call as saveTemplateActorsAccess, so a system form's rules apply.",
		Params: []Param{
			{Name: "objType", In: InPath, Type: "string", Required: true, Enum: accessObjTypes, Desc: "Object kind."},
			{Name: "objId", In: InPath, Type: "string", Required: true, Desc: "Object id (actor UUID, or numeric form/account id as a string)."},
			{Name: "rules", In: InBodyRoot, Type: "array", Required: true, Desc: ruleDesc},
			{Name: "recursive", In: InQuery, Type: "boolean", KeepFalse: true, Desc: "Accepted by the API (default true), but the worker that applies the rule does not read it: " +
				"on a Graphs root or a layer actor the cascade to layers and placed actors runs either way, so false does NOT limit a " +
				"share to this object. On any other object there is nothing to cascade to. Do not rely on this flag."},
			{Name: "notify", In: InQuery, Type: "boolean", KeepFalse: true, Desc: "Default true. Controls only the grantee's notification about the object named in this call " +
				"(for a task/event actor: the e-mail telling them about it). Pass false unless the user asked to notify the grantee. " +
				"It does NOT control the \"Access changed\" e-mail to the owners of the changed actors — that one is always sent."},
			{Name: "filterIncorrect", In: InQuery, Type: "boolean", Desc: "Silently skip grantees not in the workspace instead of erroring."},
			{Name: "edgeTypeId", In: InQuery, Type: "number", Desc: "Optional edge type id used when sharing along a relation."},
		},
	},
	{
		Name: "getTemplateActorsAccess", Method: "GET", Path: "/access_rules/templateActors/{objId}",
		Summary: "List the users/groups with access to the actors created from a form template. " +
			"objId is the form-template id.",
		Params: []Param{
			{Name: "objId", In: InPath, Type: "string", Required: true, Desc: "Form-template id."},
			{Name: "limit", In: InQuery, Type: "number", Desc: "Page size (1-200, default 200)."},
			{Name: "offset", In: InQuery, Type: "number", Desc: "Page offset (default 0)."},
		},
	},
	{
		Name: "saveTemplateActorsAccess", Method: "POST", Path: "/access_rules/templateActors/{objId}",
		Summary: "Grant/revoke access to the actors of a form template (objId = form-template id). " +
			"Applied asynchronously — returns a taskId. " +
			"System forms (type=system, e.g. Events): only workspace users with the system_actors:management " +
			"permission (owner/admin) may call it, others incl. API keys get 403; only API keys can be added " +
			"(a user or group → 400), existing rules of any grantee can be updated or deleted; only privs.view/" +
			"modify are applied (other privileges of an existing rule are kept, view=false drops them all, modify " +
			"needs view, and view is not implied: set privs.view=true explicitly or the rule grants nothing); " +
			"the form owner's rule (system user, userId 0) can not be changed or deleted (400).",
		Params: []Param{
			{Name: "objId", In: InPath, Type: "string", Required: true, Desc: "Form-template id."},
			{Name: "rules", In: InBodyRoot, Type: "array", Required: true, Desc: ruleDesc},
			{Name: "edgeTypeId", In: InQuery, Type: "number", Desc: "Optional edge type id used when sharing along a relation."},
			{Name: "notify", In: InQuery, Type: "boolean", KeepFalse: true, Desc: "Send access-change notifications (default true). Set false to apply quietly."},
			{Name: "filterIncorrect", In: InQuery, Type: "boolean", Desc: "Silently skip grantees not in the workspace instead of erroring."},
		},
	},
	{
		Name: "getTreeLayerAccess", Method: "GET", Path: "/access_rules/treeLayer/{objId}",
		Summary: "List the users/groups with access to the actors on a tree layer (objId = layer/root actor id).",
		Params: []Param{
			{Name: "objId", In: InPath, Type: "string", Required: true, Desc: "Tree layer / root actor id."},
			{Name: "limit", In: InQuery, Type: "number", Desc: "Page size (1-200, default 200)."},
			{Name: "offset", In: InQuery, Type: "number", Desc: "Page offset (default 0)."},
		},
	},
	{
		Name: "saveTreeLayerAccess", Method: "POST", Path: "/access_rules/treeLayer/{objId}",
		Summary: "Tree-layer access save (objId = layer/root actor id). Do NOT use it to share a graph or a layer — use shareGraph. " +
			"The call is accepted and returns a taskId, but the worker that applies access rules has no handler for the treeLayer " +
			"object type, so the task is expected to fail and grant nothing (read from the backend source; not confirmed on a live " +
			"system). If you do call it, check the result with getTreeLayerAccess — never assume it worked.",
		Params: []Param{
			{Name: "objId", In: InPath, Type: "string", Required: true, Desc: "Tree layer / root actor id."},
			{Name: "rules", In: InBodyRoot, Type: "array", Required: true, Desc: ruleDesc},
			{Name: "edgeTypeId", In: InQuery, Type: "number", Desc: "Optional edge type id used when sharing along a relation."},
			{Name: "notify", In: InQuery, Type: "boolean", KeepFalse: true, Desc: "Send access-change notifications (default true). Set false to apply quietly."},
			{Name: "filterIncorrect", In: InQuery, Type: "boolean", Desc: "Silently skip grantees not in the workspace instead of erroring."},
		},
	},
	{
		Name: "bulkSaveAccessRules", Method: "POST", Path: "/access_rules/bulk",
		Summary: "Apply access-rule changes to up to 50 objects in one call. NOT a routine tool: it has no notify parameter, so " +
			"notifications are always on, and every item is its own async task with its own cascade. " + ownerEmailNote +
			"50 actors owned by someone else = 50 e-mails to that person. Never use it to share a graph (use shareGraph) and never for " +
			"actors owned by other people without first telling the user how many e-mails each owner will get and getting an explicit " +
			"yes. Fits forms/accounts/templates and actors you own yourself. " +
			"Each item targets one object by (objType, objId) and carries its own rules, checked like its single-object " +
			"call (templateActors items of a system form follow saveTemplateActorsAccess). Every item is validated " +
			"before the first one is saved: one invalid item fails the whole call and nothing is applied.",
		Params: []Param{
			{Name: "items", In: InBodyRoot, Type: "array", Required: true, Desc: "Array (max 50) of " +
				"{objId, objType (one of: " + strings.Join(accessObjTypes, ", ") + "), recursive?:boolean (accepted, but the worker " +
				"does not read it — see saveAccessRules), " +
				"rules:[" + ruleDesc + "]}."},
		},
	},
	{
		Name: "bulkSaveAccountPairsAccessRules", Method: "POST", Path: "/access_rules/bulk/accounts_pairs/{accId}",
		Summary: "Grant/revoke access to every account whose name id matches a prefix, across all actors in the workspace " +
			"(only accounts you can modify). The number of accounts touched is unbounded and unknown in advance, there is no notify " +
			"parameter (notifications are always on), and the reply is just \"ok\" — it does not say how many accounts changed or " +
			"failed. Tell the user the scope and get an explicit yes before calling; afterwards spot-check with " +
			"getAccessRules(objType=account). It changes accounts only — it does not share the actors that hold them.",
		Params: []Param{
			{Name: "accId", In: InPath, Type: "string", Required: true, Desc: "Workspace id. Defaults to the configured workspace if omitted."},
			{Name: "items", In: InBodyRoot, Type: "array", Required: true, Desc: "Array (max 50) of " +
				"{objId (account-name id prefix — matches all accounts named `<objId>_*`), " +
				"recursive?:boolean (no effect on accounts), rules:[" + ruleDesc + "]}."},
		},
	},
	{
		Name: "requestAccess", Method: "POST", Path: "/request_access",
		Summary: "Request access to an object you currently CAN'T see (no view permission). Use when a read/" +
			"write tool fails with 403 / Access Denied on an actor (or form/account): this raises a request to " +
			"the object's owner(s) — it does NOT grant access itself, the owner approves or declines. Returns the " +
			"created invite + a request-access event id. Idempotent: a pending request for the same object is " +
			"reused, not duplicated. You don't need access to the object to call this.",
		Params: []Param{
			{Name: "objId", In: InBody, Type: "string", Required: true, Desc: "Id of the object to request access to (actor UUID, or numeric form/account id as a string)."},
			{Name: "objType", In: InBody, Type: "string", Required: true, Enum: accessObjTypes, Desc: "Object kind (usually actor)."},
			{Name: "modify", In: InBody, Type: "boolean", Desc: "Also request modify (edit) access, not just view (default false = view only)."},
			{Name: "sendEvent", In: InBody, Type: "boolean", Desc: "Raise a request-access event the owner can approve/decline (default true). Pass false to create the invite without an event."},
		},
	},
}
