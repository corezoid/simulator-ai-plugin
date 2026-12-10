// Package access holds the access-control engine tools: multi-call workflows
// over the access_rules API that a model should not have to orchestrate by hand.
package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/engines/ecore"
	"github.com/mark3labs/mcp-go/mcp"
)

// shareGraph shares a graph (or one layer) with its contents in exactly one
// access_rules call, after counting the e-mails that call will cause.
//
// What the backend does with a rule saved on a Graphs root or a Layers actor:
// an async worker copies it to the graph's layers and to every actor placed on
// them. Each actor whose rules change, and whose owner is not the caller, makes
// the server e-mail that owner ("Access changed: <title>"); the request's
// notify flag does not gate that e-mail. A graph of 500 foreign-owned actors is
// therefore 500 e-mails to one person.
//
// The tool is built so that the model cannot talk itself past that. A share
// that e-mails nobody just runs. A share that would e-mail anyone is refused,
// in the dry run already, unless the server operator has opted in with
// SIMULATOR_SHARE_EMAILS=ask. Then it is put to the person at the client
// through MCP elicitation, naming every owner and count, and is written only
// on their explicit yes; a client that cannot ask means no write. No argument
// stands in for the setting or for that answer. Besides: the caller's own
// actors are recognised only from the token, a write needs a token issued by a
// dry run whose forecast still holds, and anything the preflight cannot
// establish (an unreadable layer, a rule that might be reduced) blocks it.

// EnvShareEmails is the operator's setting for shares that would e-mail the
// owners of actors in the graph: "refuse" — the default, and the meaning of an
// empty or unknown value — or "ask". It is read from the server's environment
// (which holds the .env file loaded at start), never from a tool argument.
const EnvShareEmails = "SIMULATOR_SHARE_EMAILS"

const (
	policyRefuse = "refuse"
	policyAsk    = "ask"
)

// emailPolicy returns the setting in force. Only the exact word "ask" opts in.
func emailPolicy() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv(EnvShareEmails)), policyAsk) {
		return policyAsk
	}
	return policyRefuse
}

const (
	// The wait stays under the tool-call timeout of common MCP clients; the
	// cascade of a large graph outlives it, and a later dry run reads coverage.
	defaultWaitSeconds = 20
	maxWaitSeconds     = 25
	// promptOwnerCap bounds the owners listed in the confirmation prompt.
	promptOwnerCap = 15
	// listCap bounds each id list in the result.
	listCap = 200
	// exampleCap bounds the example actors listed per owner.
	exampleCap = 5
)

// pollInterval is the pause between verification passes; tests shorten it.
var pollInterval = 2 * time.Second

// neverCovered are the parts of a graph no graph/layer share reaches, whatever
// is placed where. They are listed in every result so the model reports them.
var neverCovered = []string{
	"actors placed on a layer after this call (a share is a snapshot — run shareGraph again after adding actors)",
	"accounts and their balances/transactions (share an account with saveAccessRules objType=account)",
	"the contents of a layer or graph placed as a node, and actors linked to the graph root that are not layers",
	"sign / ds / execute: never cascaded — grant them per actor with saveAccessRules",
}

type params struct {
	RootID       string
	Grantee      grantee
	Privs        privs
	Confirm      bool
	ConfirmToken string
	AllowGroup   bool
	Role         roleInfo // the grantee's workspace role, read once per run
	CallerUserID int
	Wait         time.Duration
}

// askFunc puts a question to the person at the client. asked is false when the
// client cannot be asked (no elicitation support, or the request failed);
// accepted is true only on an explicit yes.
type askFunc func(ctx context.Context, message string) (accepted, asked bool)

// ownerCount is how many e-mails one owner is expected to receive.
type ownerCount struct {
	OwnerID  int      `json:"ownerId,omitempty"`
	Nick     string   `json:"nick,omitempty"`
	Unknown  bool     `json:"ownerUnknown,omitempty"`
	Count    int      `json:"count"`
	Examples []string `json:"examples,omitempty"`
}

type emailEstimate struct {
	Total       int          `json:"total"`
	MaxPerOwner int          `json:"maxPerOwner"`
	ByOwner     []ownerCount `json:"byOwner"`
	Note        string       `json:"note"`
}

type objRef struct {
	ID      string `json:"id"`
	Title   string `json:"title,omitempty"`
	Kind    string `json:"kind"`
	LayerID string `json:"layerId,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type result struct {
	Mode    string         `json:"mode"` // "dryRun" | "applied"
	Root    objRef         `json:"root"`
	Grantee map[string]any `json:"grantee"`
	Privs   privs          `json:"privs"`
	Caller  caller         `json:"caller"`

	Layers      []layerInfo `json:"layers"`
	NodeCount   int         `json:"nodeCount"`   // actors placed on the layers
	ObjectCount int         `json:"objectCount"` // root + layers + placed actors

	WouldChange        int           `json:"wouldChange"`
	AlreadyShared      int           `json:"alreadyShared"`
	ExpectedOwnerEmail emailEstimate `json:"expectedOwnerEmails"`
	// EmailPolicy is what this server does with a share that would e-mail
	// anyone: "refuse" (the default) or "ask" (the operator opted in).
	EmailPolicy string `json:"emailPolicy"`
	// NeedsHumanConfirmation is true when the share would e-mail anyone and
	// the policy is "ask": confirm=true then asks the person at the client and
	// writes only on yes. Under "refuse" such a share has wouldRefuse instead.
	NeedsHumanConfirmation bool `json:"needsHumanConfirmation"`
	// HumanConfirmation is "accepted" on an applied share that had to ask.
	HumanConfirmation string   `json:"humanConfirmation,omitempty"`
	PredictedSkipped  []objRef `json:"predictedSkipped,omitempty"`
	// PredictedDowngrades are objects where the grantee already holds more than
	// this share can leave them with. Their presence blocks the write.
	PredictedDowngrades []objRef `json:"predictedDowngrades,omitempty"`
	// PossibleReductions are objects where the grantee holds more than the
	// request: the share lowers their access there, unless they manage the
	// workspace (the server then grants them everything). Reported, not blocked.
	PossibleReductions []objRef `json:"possibleReductions,omitempty"`
	// Incomplete is what the preflight could not read. It blocks the write.
	Incomplete []gap `json:"incomplete,omitempty"`

	WouldRefuse   bool   `json:"wouldRefuse"`
	RefusalReason string `json:"refusalReason,omitempty"`
	// ConfirmToken authorises confirm=true for exactly this forecast.
	ConfirmToken          string `json:"confirmToken,omitempty"`
	ConfirmTokenExpiresIn int    `json:"confirmTokenExpiresInSeconds,omitempty"`

	// Applied mode only.
	TaskID       string   `json:"taskId,omitempty"`
	TaskStatus   string   `json:"taskStatus,omitempty"`
	TimedOut     bool     `json:"timedOut,omitempty"`
	CoveredCount *int     `json:"coveredCount,omitempty"`
	Covered      []string `json:"covered,omitempty"`
	Partial      []objRef `json:"partial,omitempty"`
	NotCovered   []objRef `json:"notCovered,omitempty"`

	NotReached   []gap    `json:"notReached,omitempty"`
	NeverCovered []string `json:"neverCovered"`
	Truncated    []string `json:"truncated,omitempty"`
	Next         string   `json:"next"`
}

var fullPrivs = privs{View: true, Modify: true, Remove: true}

func (p privs) and(o privs) privs {
	return privs{View: p.View && o.View, Modify: p.Modify && o.Modify, Remove: p.Remove && o.Remove}
}

func (p privs) none() bool { return !p.View && !p.Modify && !p.Remove }

// exceeds reports whether p holds a privilege that o lacks.
func (p privs) exceeds(o privs) bool {
	return (p.View && !o.View) || (p.Modify && !o.Modify) || (p.Remove && !o.Remove)
}

// ruleChange is one rule of a save: for whom, what, and whether it removes.
type ruleChange struct {
	Grantee grantee
	Privs   privs
	Delete  bool
	// Manager is whether the grantee manages the workspace (managerYes /
	// managerNo / managerUnknown); see granteeRole.
	Manager int
}

// verdict is the forecast for one object under one rule.
type verdict struct {
	changes   bool // the row is, or may be, rewritten — which is what e-mails the owner
	downgrade bool // the rewrite certainly takes a privilege away from the grantee
	mayReduce bool // it takes one away unless the grantee manages the workspace
}

// predict forecasts what saving a rule does to the grantee's row on one object.
//
// The worker does not write the request as is:
//   - for a sharer who is not the workspace owner it clips view/modify/remove to
//     the sharer's own privileges on that object (the owner is never clipped);
//   - it forces all three on when the grantee owns the object;
//   - before the task is queued, the API raises the request to all three when a
//     user grantee manages the workspace.
//
// The clip is the union of the sharer's rules on the object: their own, their
// groups', and the form-wide rules that name them. The `privs` an actor reports
// for the caller cover the first two, and the form-wide ones only when there
// are no others — so the real clip can be wider than `privs` exactly when the
// form carries form-wide rules whose subject is the sharer or one of their
// groups (see formClip). A clipped share is therefore taken as settled (the
// stored row equals request ∧ privs) only when no such rule could widen the
// clip for a privilege the request asks for.
//
// So a row that already equals the request can still be rewritten. The
// grantee's role settles the last point: for a manager the forecast uses the
// raised request, for a member or guest the request as sent. Only when the role
// could not be read are both outcomes kept open, and then a row narrower than
// everything is never taken as unchanged. Beyond that, "unchanged" needs the
// caller's privileges to cover the request, the stored row to equal it, and a
// reaction order the worker does not normalise.
func predict(o *object, c ruleChange, who caller) verdict {
	if !o.AccessKnown {
		return verdict{changes: true}
	}
	rule := o.ruleFor(c.Grantee)
	if c.Delete {
		return verdict{changes: rule != nil}
	}
	if c.Grantee.UserID != 0 && o.Owner.Valid && o.Owner.N == c.Grantee.UserID {
		// The grantee owns the object: the worker writes full privileges.
		return verdict{changes: rule == nil || rule.Privs.privs != fullPrivs || rule.staleOrders()}
	}
	clip, widest := fullPrivs, fullPrivs
	if !who.isOwner() {
		if o.CallerPrivs == nil {
			// Unknown clipping: any stored privilege might be removed.
			return verdict{changes: true, downgrade: rule != nil}
		}
		clip = *o.CallerPrivs
		form := o.formClip(who)
		widest = privs{View: clip.View || form.View, Modify: clip.Modify || form.Modify, Remove: clip.Remove || form.Remove}
		if clip.none() {
			// The worker passes over the object; counted as a change all the same,
			// because the caller's privileges as reported here are an approximation.
			return verdict{changes: true}
		}
	}
	if rule == nil {
		return verdict{changes: true}
	}
	want := c.Privs
	if c.Manager == managerYes {
		want = fullPrivs // what the API actually saves for a manager
	}
	existing, least := rule.Privs.privs, want.and(clip)
	managerPossible := c.Manager == managerUnknown && !c.Grantee.isGroup() && want != fullPrivs
	most := least
	if managerPossible {
		most = clip // if they turn out to be a manager: everything, clipped
	}
	v := verdict{changes: true, downgrade: existing.exceeds(most)}
	v.mayReduce = !v.downgrade && existing.exceeds(least)
	// Unchanged when the stored row is what the worker will write: the request
	// clipped to the sharer's privileges, with no form-wide rule that could
	// make the worker's clip wider than the one read here.
	if existing == least && want.and(widest) == least && !rule.staleOrders() && !managerPossible {
		v.changes = false
	}
	return v
}

// predictedSkip reports whether the backend is expected to pass over the
// object: a sharer who is not the workspace owner and holds no rule on a node
// gets it skipped without any error.
func predictedSkip(o *object, who caller) bool {
	return !who.isOwner() && o.Kind != kindGraph && o.CallerPrivs != nil && !o.CallerPrivs.View
}

func refOf(o *object, reason string) objRef {
	return objRef{ID: o.ID, Title: o.Title, Kind: o.Kind, LayerID: o.LayerID, Reason: reason}
}

// estimate fills the counts and the per-owner e-mail forecast for a set of
// rules saved on the root, following the backend rule: one e-mail per changed
// actor whose owner is set and is not the caller — also when that owner is the
// grantee. An actor whose owner is unknown is counted as foreign-owned, all such
// actors as one owner, and when the caller is not known from the token every
// owner is foreign.
func estimate(snap *snapshot, rules []ruleChange, who caller, res *result) {
	byOwner := map[int]*ownerCount{}
	unknown := &ownerCount{Unknown: true}
	for _, g := range snap.Skipped {
		res.PredictedSkipped = append(res.PredictedSkipped, objRef{ID: g.ID, Title: g.Title, Kind: g.Kind, Reason: g.Reason})
	}
	for i := range snap.Objects {
		o := &snap.Objects[i]
		if predictedSkip(o, who) {
			res.PredictedSkipped = append(res.PredictedSkipped,
				refOf(o, "you have no view access here, so the cascade is expected to pass over it without an error"))
		}
		var v verdict
		for _, c := range rules {
			one := predict(o, c, who)
			v.changes = v.changes || one.changes
			v.downgrade = v.downgrade || one.downgrade
			v.mayReduce = v.mayReduce || one.mayReduce
		}
		switch {
		case v.downgrade:
			res.PredictedDowngrades = append(res.PredictedDowngrades,
				refOf(o, "the grantee already holds more here than this share can leave: the save is clipped to your own privileges on the object, or asks a group for less than its stored rule"))
		case v.mayReduce:
			res.PossibleReductions = append(res.PossibleReductions,
				refOf(o, "the grantee holds more here than requested: their access is lowered to the request, unless they manage the workspace"))
		}
		if !v.changes {
			res.AlreadyShared++
			continue
		}
		res.WouldChange++
		bucket := unknown
		if o.Owner.Valid && o.Owner.N > 0 {
			if who.Source == "token" && o.Owner.N == who.UserID {
				continue // the caller's own actor: no e-mail
			}
			if byOwner[o.Owner.N] == nil {
				byOwner[o.Owner.N] = &ownerCount{OwnerID: o.Owner.N, Nick: o.OwnerNick}
			}
			bucket = byOwner[o.Owner.N]
		}
		bucket.Count++
		if len(bucket.Examples) < exampleCap {
			bucket.Examples = append(bucket.Examples, strings.TrimSpace(o.ID+" "+o.Title))
		}
	}

	est := emailEstimate{ByOwner: []ownerCount{}}
	for _, oc := range byOwner {
		est.ByOwner = append(est.ByOwner, *oc)
	}
	if unknown.Count > 0 {
		est.ByOwner = append(est.ByOwner, *unknown)
	}
	sort.Slice(est.ByOwner, func(i, j int) bool {
		if est.ByOwner[i].Count != est.ByOwner[j].Count {
			return est.ByOwner[i].Count > est.ByOwner[j].Count
		}
		return est.ByOwner[i].OwnerID < est.ByOwner[j].OwnerID
	})
	for _, oc := range est.ByOwner {
		est.Total += oc.Count
		est.MaxPerOwner = max(est.MaxPerOwner, oc.Count)
	}
	est.Note = "one \"Access changed\" e-mail per changed actor goes to its owner when the owner is not the caller; " +
		"notify=false does not suppress it. Upper bound: an owner who turned e-mail notifications off gets none, and a rule " +
		"is counted as changed whenever it cannot be shown to stay as it is (when the grantee's workspace role cannot be " +
		"read, any request short of view+modify+remove: the server raises it for a workspace manager)."
	if who.Source != "token" {
		est.Note += " " + unknownCallerNote
	}
	res.ExpectedOwnerEmail = est
	res.NeedsHumanConfirmation = est.Total > 0
}

// unknownCallerNote explains a count that includes the caller's own actors.
const unknownCallerNote = "This session uses an API key, which does not tell the server who the caller is. " +
	"So the actors you own cannot be told apart from other people's, and every owned actor is counted as an e-mail — " +
	"which is why a confirmation, or a refusal, can appear even for a graph that is entirely yours. " +
	"callerUserId does not change that; an OAuth login does."

// granteeMap describes the grantee in the result, with the role the forecast
// was based on.
func granteeMap(g grantee, role roleInfo) map[string]any {
	m := map[string]any{"role": role.Role, "roleSource": role.Source}
	if g.isGroup() {
		m["groupId"] = g.GroupID
	} else {
		m["userId"] = g.UserID
	}
	return m
}

func baseResult(snap *snapshot, p *params, who caller) *result {
	res := &result{
		Root:         objRef{ID: snap.Root.ID, Title: snap.Root.Title, Kind: snap.Root.Kind},
		Grantee:      granteeMap(p.Grantee, p.Role),
		Privs:        p.Privs,
		Caller:       who,
		Layers:       snap.Layers,
		ObjectCount:  len(snap.Objects),
		NotReached:   snap.Gaps,
		Incomplete:   snap.Incomplete,
		NeverCovered: neverCovered,
	}
	for i := range snap.Objects {
		if snap.Objects[i].Kind == kindNode {
			res.NodeCount++
		}
	}
	if len(res.NotReached) > listCap {
		res.Truncated = append(res.Truncated, fmt.Sprintf("notReached: %d of %d shown", listCap, len(res.NotReached)))
		res.NotReached = res.NotReached[:listCap]
	}
	estimate(snap, []ruleChange{{Grantee: p.Grantee, Privs: p.Privs, Manager: p.Role.Manager}}, who, res)
	res.EmailPolicy = emailPolicy()
	res.NeedsHumanConfirmation = res.ExpectedOwnerEmail.Total > 0 && res.EmailPolicy == policyAsk
	if who.Source != "token" {
		res.Caller.Note = unknownCallerNote
	}
	return res
}

// refusal returns why a confirmed share must not run, or "".
func refusal(snap *snapshot, p *params, res *result) string {
	if p.Grantee.isGroup() && !p.AllowGroup {
		return fmt.Sprintf("the grantee is a group (groupId %d): every member gets access. "+
			"Ask the user first, then pass allowGroup=true.", p.Grantee.GroupID)
	}
	if n := len(snap.Incomplete); n > 0 {
		return fmt.Sprintf("%d part(s) of the graph could not be read (see incomplete; first: %s — %s). "+
			"The backend may cascade into them, so the e-mail count is not established and nothing is shared. "+
			"Do not work around this with saveAccessRules or bulkSaveAccessRules; report it to the user.",
			n, snap.Incomplete[0].ID, snap.Incomplete[0].Reason)
	}
	if cp := snap.Root.CallerPrivs; cp != nil && !cp.Modify {
		return "you have no modify access to the root, so the backend would reject the share (403). " +
			"Ask its owner to share it, or use requestAccess with modify=true."
	}
	if est := &res.ExpectedOwnerEmail; est.Total > 0 && res.EmailPolicy != policyAsk {
		why := fmt.Sprintf("this share would e-mail %s: %d \"Access changed\" e-mail(s) — %s — and notify=false does not "+
			"suppress them. This server does not make shares that e-mail other people; no argument changes that. "+
			"Tell the user these numbers and that the share can be made by a person in the Simulator web UI, or that the server "+
			"operator can allow such shares, each one confirmed by the user, by setting %s=ask in the server's environment. "+
			"Do not use saveAccessRules or bulkSaveAccessRules instead: they send the same e-mails.",
			peopleText(est), est.Total, ownersText(est), EnvShareEmails)
		if res.Caller.Note != "" {
			why += " " + res.Caller.Note // an API key: the caller's own actors are in that count
		}
		return why
	}
	if n := len(res.PredictedDowngrades); n > 0 {
		d := res.PredictedDowngrades[0]
		return fmt.Sprintf("this share would REDUCE the grantee's existing access on %d object(s) (see predictedDowngrades; first: %s %q): "+
			"the backend clips a share to your own privileges on each object. shareGraph only grants, it never takes access away. "+
			"Have someone with full access to those objects make the share.", n, d.ID, d.Title)
	}
	return ""
}

// ownerLabel names one owner for a person to read.
func ownerLabel(oc *ownerCount) string {
	switch {
	case oc.Unknown:
		return "owner not determined"
	case oc.Nick != "":
		return fmt.Sprintf("%s (user %d)", oc.Nick, oc.OwnerID)
	}
	return fmt.Sprintf("user %d", oc.OwnerID)
}

// ownersText lists who gets how many e-mails, on one line.
func ownersText(est *emailEstimate) string {
	parts := make([]string, 0, len(est.ByOwner))
	for i := range est.ByOwner {
		if i == promptOwnerCap {
			parts = append(parts, fmt.Sprintf("and %d more owner(s)", len(est.ByOwner)-i))
			break
		}
		parts = append(parts, fmt.Sprintf("%s: %d", ownerLabel(&est.ByOwner[i]), est.ByOwner[i].Count))
	}
	return strings.Join(parts, "; ")
}

// peopleText says how many people the e-mails go to. Actors whose owner could
// not be read are counted as one more person, which is the least it can be.
func peopleText(est *emailEstimate) string {
	n, atLeast := len(est.ByOwner), ""
	for i := range est.ByOwner {
		if est.ByOwner[i].Unknown {
			atLeast = "at least "
		}
	}
	if n == 1 {
		return atLeast + "1 other person"
	}
	return fmt.Sprintf("%s%d other people", atLeast, n)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

func privsLabel(p privs) string {
	names := []string{"view"}
	if p.Modify {
		names = append(names, "modify")
	}
	if p.Remove {
		names = append(names, "remove")
	}
	return strings.Join(names, " + ")
}

// sharePrompt is the question shown to the person: what is shared with whom,
// who gets how many e-mails because of it, and what accepting does.
func sharePrompt(res *result, granteeLabel string) string {
	est := &res.ExpectedOwnerEmail
	var b strings.Builder
	fmt.Fprintf(&b, "Share %s %q with %s (%s)?\n\n", res.Root.Kind, res.Root.Title, granteeLabel, privsLabel(res.Privs))
	fmt.Fprintf(&b, "This will send %d \"Access changed\" e-mail(s) to the owners of actors in it. "+
		"These e-mails cannot be switched off for this share:\n", est.Total)
	for i := range est.ByOwner {
		if i == promptOwnerCap {
			fmt.Fprintf(&b, "- and %d more owner(s)\n", len(est.ByOwner)-promptOwnerCap)
			break
		}
		fmt.Fprintf(&b, "- %s: %s\n", ownerLabel(&est.ByOwner[i]), plural(est.ByOwner[i].Count, "e-mail"))
	}
	fmt.Fprintf(&b, "\n%d object(s) in total will be shared (id %s). Tick the box and accept to send the e-mails and share; "+
		"decline or cancel and nothing is changed.", res.WouldChange, res.Root.ID)
	return b.String()
}

// noPromptRefusal is the answer when a share would e-mail people and the
// client cannot put the question to a person.
const noPromptRefusal = "this share would e-mail other people and this client cannot ask the user to confirm it " +
	"(no MCP elicitation). No argument replaces that confirmation. Report expectedOwnerEmails to the user — who gets how many " +
	"e-mails — and tell them the share has to be made by a person in the Simulator web UI, or from a client that supports " +
	"confirmation prompts. Do not use saveAccessRules or bulkSaveAccessRules instead: they send the same e-mails."

// ruleBody is the single rule saved on the root. On the root itself the save
// overwrites every privilege column, so sign/ds/execute and their order that
// the grantee already holds there are sent back unchanged.
func ruleBody(snap *snapshot, p *params) ([]byte, error) {
	pr := map[string]bool{"view": p.Privs.View, "modify": p.Privs.Modify, "remove": p.Privs.Remove}
	data := map[string]any{"privs": pr}
	if p.Grantee.isGroup() {
		data["groupId"] = p.Grantee.GroupID
	} else {
		data["userId"] = p.Grantee.UserID
	}
	if r := snap.Root.Rule; r != nil {
		if r.Privs.Sign {
			pr["sign"] = true
		}
		if r.Privs.Ds {
			pr["ds"] = true
		}
		if r.Privs.Execute {
			pr["execute"] = true
		}
		if len(r.ReactionOrders) > 0 && string(r.ReactionOrders) != "null" && !r.staleOrders() {
			data["reactionOrders"] = r.ReactionOrders
		}
	}
	return json.Marshal([]map[string]any{{"action": "create", "data": data}})
}

// saveRootRule makes the one write of the whole tool. It is never retried: a
// second POST would queue a second cascading task.
func saveRootRule(ctx context.Context, base string, snap *snapshot, p *params) (string, error) {
	body, err := ruleBody(snap, p)
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("%s/access_rules/actor/%s?notify=false", base, ecore.Seg(snap.Root.ID))
	respBytes, err := ecore.PapiPOST(ctx, u, body)
	if err != nil {
		return "", err
	}
	var resp struct {
		TaskID json.RawMessage `json:"taskId"`
	}
	_ = json.Unmarshal(respBytes, &resp)
	return strings.Trim(string(resp.TaskID), `"`), nil
}

// taskStatus reads the status of the access task, or "" when the API does not
// expose it. The public tasks route currently accepts only export / import /
// git / clone task names, so "" is the expected answer; the lookup stays so the
// tool uses the status as soon as the backend serves it.
func taskStatus(ctx context.Context, base, accID, taskID string) (status string, supported bool) {
	if _, err := strconv.Atoi(taskID); err != nil {
		return "", false
	}
	var resp struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	u := fmt.Sprintf("%s/tasks/%s/accessRules/%s", base, ecore.Seg(accID), ecore.Seg(taskID))
	if err := getJSON(ctx, u, &resp); err != nil {
		return "", false
	}
	return resp.Data.Status, true
}

// coverage is the verified state of a share after the task ran.
type coverage struct {
	covered    []string
	partial    []objRef
	notCovered []objRef
	rootOK     bool
}

func verify(snap *snapshot, want privs) coverage {
	var c coverage
	for i := range snap.Objects {
		o := &snap.Objects[i]
		switch {
		case !o.AccessKnown:
			c.notCovered = append(c.notCovered, refOf(o, "the access list of this object is not readable, so coverage is unknown"))
		case o.Rule == nil || !o.Rule.Privs.View:
			c.notCovered = append(c.notCovered, refOf(o,
				"no rule for the grantee: the backend skipped it (the sharer holds no rule on it) or the task has not reached it yet"))
		case (want.Modify && !o.Rule.Privs.Modify) || (want.Remove && !o.Rule.Privs.Remove):
			c.partial = append(c.partial, refOf(o, fmt.Sprintf(
				"granted view=%t modify=%t remove=%t: privileges are clipped to the sharer's own on this object",
				o.Rule.Privs.View, o.Rule.Privs.Modify, o.Rule.Privs.Remove)))
			c.rootOK = c.rootOK || o.ID == snap.Root.ID
		default:
			c.covered = append(c.covered, o.ID)
			c.rootOK = c.rootOK || o.ID == snap.Root.ID
		}
	}
	return c
}

func isTerminalFailure(status string) bool { return status == "failed" || status == "canceled" }

// waitAndVerify re-reads the graph until the share has settled or the wait is
// over. With a task status it stops when the task is done; without one it stops
// when everything is covered, or when the root is covered and the covered count
// has stopped moving for three passes.
//
// The wait is a hard budget: it is checked before every re-read, and a re-read
// in flight is cancelled when it runs out, so a large graph cannot hold the
// tool call past the client's timeout. On timeout the last complete reading is
// returned, or none when not even one pass fitted.
func waitAndVerify(ctx context.Context, base, accID string, p *params, taskID string, nonOwner bool) (*snapshot, coverage, string, bool, error) {
	deadline := timeNow().Add(p.Wait)
	readCtx, cancel := context.WithTimeout(ctx, p.Wait)
	defer cancel()
	supported := true
	status := ""
	prev, stable := -1, 0
	var last *snapshot
	var lastCov coverage
	for {
		select {
		case <-ctx.Done():
			return nil, coverage{}, status, false, ctx.Err()
		case <-readCtx.Done():
			return last, lastCov, status, true, nil
		case <-time.After(pollInterval):
		}
		if timeNow().After(deadline) {
			return last, lastCov, status, true, nil
		}
		if supported {
			status, supported = taskStatus(readCtx, base, accID, taskID)
		}
		snap, err := collect(readCtx, base, accID, p.RootID, p.Grantee, nonOwner)
		if err != nil {
			if readCtx.Err() != nil && ctx.Err() == nil {
				return last, lastCov, status, true, nil
			}
			return nil, coverage{}, status, false, err
		}
		cov := verify(snap, p.Privs)
		last, lastCov = snap, cov
		done := len(cov.notCovered) == 0 || isTerminalFailure(status)
		if got := len(cov.covered) + len(cov.partial); got == prev {
			stable++
		} else {
			prev, stable = got, 0
		}
		switch {
		case status == "completed":
			done = done || stable >= 1
		case !supported:
			done = done || (cov.rootOK && stable >= 3)
		}
		if done {
			return snap, cov, status, false, nil
		}
	}
}

func capRefs(name string, refs []objRef, res *result) []objRef {
	if len(refs) <= listCap {
		return refs
	}
	res.Truncated = append(res.Truncated, fmt.Sprintf("%s: %d of %d shown", name, listCap, len(refs)))
	return refs[:listCap]
}

func capLists(res *result) {
	res.PredictedSkipped = capRefs("predictedSkipped", res.PredictedSkipped, res)
	res.PredictedDowngrades = capRefs("predictedDowngrades", res.PredictedDowngrades, res)
	res.PossibleReductions = capRefs("possibleReductions", res.PossibleReductions, res)
}

// forecast is one read of the graph turned into a dry-run result.
type forecast struct {
	snap *snapshot
	res  *result
	fp   string
	key  []byte // signs and checks the confirm token; never returned
}

func preflight(ctx context.Context, base, accID string, p *params, who caller) (*forecast, error) {
	snap, err := collect(ctx, base, accID, p.RootID, p.Grantee, who.nonOwner())
	if errors.Is(err, errTooLarge) {
		return nil, fmt.Errorf("the graph holds more than %d objects — too many to share in one step; share it layer by layer", maxObjects)
	}
	if err != nil {
		return nil, err
	}
	res := baseResult(snap, p, who)
	res.Mode = "dryRun"
	res.RefusalReason = refusal(snap, p, res)
	res.WouldRefuse = res.RefusalReason != ""
	f := &forecast{snap: snap, res: res, fp: fingerprint(p, &res.ExpectedOwnerEmail, len(snap.Objects))}
	// The credential is the Authorization value this request carries to the
	// backend: the per-request header in hosted (stateless) mode, the one
	// loaded from .env in stdio mode.
	f.key = tokenKeyFor(ecore.AuthHeaderForContext(ctx), base, accID)
	if !res.WouldRefuse {
		res.ConfirmToken = issueToken(f.key, f.fp)
		res.ConfirmTokenExpiresIn = int(tokenTTL / time.Second)
	}
	capLists(res)
	return f, nil
}

// timedOutNext is the guidance when the wait ran out before the cascade did.
const timedOutNext = "The share is made, and the wait ended before the cascade finished — on a large graph it keeps running on the " +
	"server. Do NOT send it again. In a minute run a shareGraph dry run (confirm=false), which changes nothing: its " +
	"alreadyShared / wouldChange counts show how far the cascade got."

// run executes the tool. failure, when set, is the error text to return
// together with the result.
func run(ctx context.Context, base, accID string, p *params, ask askFunc) (res *result, failure string, err error) {
	who := resolveCaller(ctx, base, accID, p.CallerUserID)
	p.Role = granteeRole(ctx, base, accID, p.Grantee)
	f, err := preflight(ctx, base, accID, p, who)
	if err != nil {
		return nil, "", err
	}
	res = f.res

	if !p.Confirm {
		res.Next = "Nothing was changed. Report expectedOwnerEmails, predictedSkipped and notReached to the user. "
		switch {
		case res.WouldRefuse:
			res.Next += "confirm=true would be refused: " + res.RefusalReason
		case res.NeedsHumanConfirmation:
			res.Next += "This share would e-mail other people. Call shareGraph again with the same arguments, confirm=true and this " +
				"confirmToken: the user is then asked directly to confirm the e-mails, and nothing is written unless they accept."
		default:
			res.Next += "Nobody would be e-mailed. Call shareGraph again with the same arguments, confirm=true and this confirmToken."
		}
		return res, "", nil
	}
	if res.WouldRefuse {
		res.Next = "Nothing was changed."
		return res, "[Refused] " + res.RefusalReason, nil
	}
	if why := checkToken(f.key, p.ConfirmToken, f.fp); why != "" {
		res.Next = "Nothing was changed. This is a fresh dry run: show it to the user, then confirm with the confirmToken it carries."
		return res, "[Refused] " + why + " Nothing was changed; the current dry run follows.", nil
	}
	if res.NeedsHumanConfirmation {
		accepted, asked := ask(ctx, sharePrompt(res, granteeLabel(ctx, base, accID, p.Grantee)))
		switch {
		case !asked:
			res.Next = "Nothing was changed."
			return res, "[Refused] " + noPromptRefusal, nil
		case !accepted:
			res.Next = "Nothing was changed. Do not ask again and do not share by other means unless the user brings it up."
			return res, "[Refused] the user was asked to confirm the e-mails and did not accept. Nothing was changed.", nil
		}
		// The person may have taken minutes to answer. What they approved is the
		// forecast in the prompt: read the graph again, and write only if it is
		// still that forecast.
		again, err := preflight(ctx, base, accID, p, who)
		if err != nil {
			return nil, "", fmt.Errorf("re-read the graph after the confirmation: %w — nothing was changed", err)
		}
		if again.fp != f.fp || again.res.WouldRefuse {
			again.res.Next = "Nothing was changed. This is a fresh dry run: show it to the user, then confirm with the confirmToken it carries."
			return again.res, "[Refused] the graph changed while the user was confirming, so the e-mails they approved are no longer " +
				"the ones this share would send. Nothing was changed; the current dry run follows.", nil
		}
		f, res = again, again.res
		res.HumanConfirmation = "accepted"
	}
	res.ConfirmToken, res.ConfirmTokenExpiresIn = "", 0

	taskID, err := saveRootRule(ctx, base, f.snap, p)
	if err != nil {
		return nil, "", fmt.Errorf("save the rule on the root: %w — the request was sent once and is not retried; "+
			"check the root with getAccessRules before trying again", err)
	}
	res.Mode = "applied"
	res.TaskID = taskID
	res.PredictedSkipped = nil

	after, cov, status, timedOut, err := waitAndVerify(ctx, base, accID, p, taskID, who.nonOwner())
	if err != nil {
		res.Next = "The rule was saved on the root (one call), but verification failed: " + err.Error() +
			". Do not call shareGraph confirm or saveAccessRules again to 'retry' — read coverage with a shareGraph dry run."
		return res, "", nil
	}
	if after == nil {
		res.TimedOut = true
		res.Next = timedOutNext
		return res, "", nil
	}
	res.TaskStatus = status
	if status == "" {
		res.TaskStatus = "unknown (the public API does not report access-rule tasks; coverage below was read from the objects)"
	}
	res.TimedOut = timedOut
	res.ObjectCount = len(after.Objects)
	n := len(cov.covered)
	res.CoveredCount = &n
	res.Covered = cov.covered
	if len(res.Covered) > listCap {
		res.Truncated = append(res.Truncated, fmt.Sprintf("covered: %d of %d shown", listCap, len(res.Covered)))
		res.Covered = res.Covered[:listCap]
	}
	res.Partial = capRefs("partial", cov.partial, res)
	res.NotCovered = capRefs("notCovered", cov.notCovered, res)

	if isTerminalFailure(status) {
		return res, fmt.Sprintf("[Error] the access task %s %s: the share is incomplete (%d of %d objects covered). "+
			"Do not repeat the call blindly — report notCovered to the user.", taskID, status, n, len(after.Objects)), nil
	}
	switch {
	case len(cov.notCovered) == 0 && len(cov.partial) == 0:
		res.Next = "Every object in the graph is shared. Report notReached and neverCovered to the user; run shareGraph again after adding actors."
	case timedOut:
		res.Next = timedOutNext
	default:
		res.Next = "The share settled with gaps: report notCovered / partial to the user. Skipped nodes need a share by someone who holds access to them (their owner)."
	}
	return res, "", nil
}

func intArg(args map[string]any, name string) (int, bool) {
	switch v := args[name].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n, true
		}
	}
	return 0, false
}

// parsePrivs reads the privs argument. Only view/modify/remove travel with a
// graph share, so the per-actor privileges are rejected rather than dropped.
func parsePrivs(raw any) (privs, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return privs{}, errors.New("privs is required: {view, modify, remove} booleans")
	}
	var p privs
	for k, v := range m {
		b, isBool := v.(bool)
		if !isBool {
			return privs{}, fmt.Errorf("privs.%s must be a boolean", k)
		}
		switch k {
		case "view":
			p.View = b
		case "modify":
			p.Modify = b
		case "remove":
			p.Remove = b
		case "sign", "ds", "execute":
			if b {
				return privs{}, fmt.Errorf("privs.%s is not carried by a graph share: the cascade never grants sign/ds/execute. "+
					"Grant it per actor with saveAccessRules", k)
			}
		default:
			return privs{}, fmt.Errorf("unknown privilege %q (allowed: view, modify, remove)", k)
		}
	}
	if p.none() {
		return privs{}, errors.New("privs grants nothing: shareGraph only grants access. To revoke, use saveAccessRules with action=delete " +
			"on the root — the same cascade and the same owner e-mails apply")
	}
	p.View = true // implied by any other privilege
	return p, nil
}

func parseParams(args map[string]any) (*params, error) {
	p := &params{Wait: defaultWaitSeconds * time.Second}
	p.RootID, _ = args["rootId"].(string)
	if !ecore.IsUUID(p.RootID) {
		return nil, fmt.Errorf("rootId must be the UUID of a Graphs root actor or of a layer actor, got %q", p.RootID)
	}
	userID, hasUser := intArg(args, "userId")
	groupID, hasGroup := intArg(args, "groupId")
	switch {
	case hasUser && hasGroup:
		return nil, errors.New("pass exactly one of userId or groupId")
	case hasUser && userID > 0:
		p.Grantee.UserID = userID
	case hasGroup && groupID > 0:
		p.Grantee.GroupID = groupID
	default:
		return nil, errors.New("userId is required (the grantee's workspace user id — resolve it with searchUsers; never guess)")
	}
	var err error
	if p.Privs, err = parsePrivs(args["privs"]); err != nil {
		return nil, err
	}
	p.Confirm, _ = args["confirm"].(bool)
	p.ConfirmToken, _ = args["confirmToken"].(string)
	p.AllowGroup, _ = args["allowGroup"].(bool)
	p.CallerUserID, _ = intArg(args, "callerUserId")
	if w, ok := intArg(args, "waitSeconds"); ok && w > 0 {
		p.Wait = time.Duration(min(w, maxWaitSeconds)) * time.Second
	}
	return p, nil
}

// shareGraphHandler builds the tool handler around the way a person is asked.
func shareGraphHandler(ask askFunc) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return handleShareGraph(ctx, req, ask)
	}
}

func handleShareGraph(ctx context.Context, req mcp.CallToolRequest, ask askFunc) (*mcp.CallToolResult, error) {
	if authResult := ecore.EnsureAuth(ctx); authResult != nil {
		return authResult, nil
	}
	accID := ecore.WorkspaceIDForContext(ctx)
	if accID == "" {
		return mcp.NewToolResultError(ecore.NoWorkspaceError), nil
	}
	p, err := parseParams(req.GetArguments())
	if err != nil {
		return mcp.NewToolResultError("[Error] " + err.Error()), nil
	}
	// A group share is refused before anything is read: it is a question for
	// the user, not something the preflight can answer.
	if p.Confirm && p.Grantee.isGroup() && !p.AllowGroup {
		return mcp.NewToolResultError(fmt.Sprintf("[Refused] the grantee is a group (groupId %d): every member gets access. "+
			"Nothing was changed. Ask the user first, then pass allowGroup=true.", p.Grantee.GroupID)), nil
	}

	res, failure, err := run(ctx, ecore.BuildBaseURLForContext(ctx), accID, p, ask)
	if err != nil {
		return mcp.NewToolResultError("[Error] shareGraph: " + err.Error()), nil
	}
	out, _ := json.Marshal(res)
	if failure != "" {
		return mcp.NewToolResultError(failure + "\n" + string(out)), nil
	}
	return mcp.NewToolResultText(string(out)), nil
}
