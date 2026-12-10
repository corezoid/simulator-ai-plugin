# Access rules and sharing

Who can do what to an object. This page states how sharing behaves on the backend, what a
share of a graph does and does not reach, and the procedure for sharing a graph with its
contents. The tools are described in the `simulator-access` skill.

## Model

- A **rule** gives one grantee (`userId`, `saId` or `groupId`) privileges on one object:
  `view`, `modify`, `remove`, and the reaction rights `sign`, `ds`, `execute`.
- Objects: `actor`, `form`, `formTemplate`, `templateActors` (all actors of a form),
  `account`. A graph and a layer are actors (of the `Graphs` and `Layers` system forms), so
  they are shared as `objType="actor"`.
- **Read access to an actor** exists when one of these holds: the actor is public; the reader
  is the workspace owner; the actor is a system object; a rule names the reader or one of
  their groups; a `templateActors` rule on the actor's form names them. Nothing is inherited
  from the layer an actor is placed on or from its parent in the graph.
- A node the reader has no access to is drawn as a grey locked "Access Denied" placeholder.
- Saves are **asynchronous**: the API answers with a `taskId` and a worker applies the rule.

## What a save does

| Behaviour | Detail |
|---|---|
| Cascade from a graph | A rule on a **Graphs root** is copied to the `Layers` actors one hierarchy link away, then to every actor placed on each of those layers, and gives the grantee view on each reached actor's form template. |
| Cascade from a layer | A rule on a **layer actor** is copied to the actors placed on it. |
| `recursive` | The API accepts it; the worker does not read it. The cascade runs either way. |
| Snapshot | Only actors placed at the time of the save are reached. Actors placed later get nothing, except default-form actors, which get view-only for the layer's users when they are placed. |
| Silent skips | When the sharer is not the workspace owner, a node on which the sharer holds no rule (own, through a group, or through `templateActors`) is passed over, and a skipped layer stops the cascade below it. Privileges are clipped to the sharer's own. The task result has an `accessDeniedObjects` counter that stays 0. |
| Not reached | The contents of a layer or graph placed as a node; actors linked to the root that are not layers; accounts; edges; attachments; reactions. |
| Reaction rights | `sign`, `ds`, `execute` and their order are never cascaded: on the actors inside they stay as they were. On the object named in the call they are written as sent. |
| Clipping | For a sharer who is not the workspace owner, view/modify/remove are cut down to what the sharer holds on each object, so a re-share can lower a rule that an earlier, better-placed sharer wrote. When the grantee owns the object the three are forced on. |
| Idempotence | Saving a rule identical to the stored one changes nothing and triggers nothing. A stored reaction order with no positive value is written back as empty, which counts as a change. |
| Owner e-mail | For every **actor** whose rules changed and whose owner is not the caller, the owner receives "Access changed: \<title\>". The `notify` flag is not consulted. Only the owner's own settings (notifications off, e-mail channel off) prevent it. |
| Grantee notification | `notify` (default true) gates the grantee's notification for the object named in the call only; the e-mail is sent for task/event actors. |
| Task status | The public tasks route serves `export`, `import`, git and clone tasks; an access task cannot be polled. Read the rules back instead. |

Consequence: one share of a graph whose 400 actors belong to a colleague sends that
colleague 400 e-mails, and `notify=false` does not change that.

### Other save routes

| Tool | Behaviour |
|---|---|
| `bulkSaveAccessRules` | No `notify` parameter: notifications are always on. Each item becomes its own task with its own cascade and its own owner e-mails. |
| `bulkSaveAccountPairsAccessRules` | Saves on every account named `<prefix>_*` that the caller can modify; no `notify` parameter; replies `"ok"` without counts. Accounts have no owner e-mail. |
| `saveTemplateActorsAccess` | One rule on the form; no owner e-mail. |
| `saveTreeLayerAccess` | The worker has no handler for the tree-layer object type; the task is expected to fail. Not confirmed on a live system — do not rely on it. |

## Share a graph with its contents

Use the **`shareGraph`** tool. It first shows what will happen. If nobody would be e-mailed
it shares, with exactly one write. If sharing would e-mail other people (owners of actors in
the graph) it refuses by default: that share is for a person to make in the web UI. A server
operator can change the default so that the user is asked to confirm instead (see
`SIMULATOR_SHARE_EMAILS` below).

1. **Finish building.** A share is a snapshot.
2. **Dry run (read-only).** `shareGraph(rootId, userId, privs)` with the default
   `confirm=false`:
   - resolves the root (a Graphs root or one layer), its layers and the actors placed on
     them. Layers are taken from the root's own link list, which is not filtered by the
     caller's access, and cross-checked with the access-filtered list;
   - reads each object's owner, the grantee's current rule and the caller's privileges;
   - forecasts which rules the save would rewrite. The worker clips the granted privileges to
     the sharer's own on each object, so the forecast compares the stored rule with
     *request ∧ caller's privileges*; a rule counts as untouched only when that can be shown;
   - counts, per owner, the rewritten actors whose owner is not the caller
     (`expectedOwnerEmails`). An actor whose owner cannot be read counts as someone else's.
     The caller is recognised from the OAuth token only; with an API key every owned actor
     counts;
   - lists `predictedSkipped`, `predictedDowngrades`, `notReached`, `incomplete`, states the
     server's `emailPolicy`, and returns a `confirmToken` — or, when the share cannot be
     applied, `wouldRefuse: true` with the reason and no token.
3. **Apply.** The same call with `confirm=true` and the `confirmToken` repeats the dry run
   and then:
   - refuses when the token is missing, older than 10 minutes, or the forecast is no longer
     the one the token was issued for (the reply is the fresh dry run);
   - refuses when part of the graph could not be read, when clipping to the caller's
     privileges would take a privilege away from the grantee, when the caller lacks modify on
     the root, or when the grantee is a group without `allowGroup=true`;
   - with **no** owner e-mail forecast, saves;
   - with **one or more**, refuses by default, naming every owner with their e-mail count;
   - with one or more and `SIMULATOR_SHARE_EMAILS=ask`, asks the person at the client (an MCP
     confirmation prompt naming the graph, the grantee and every owner with their e-mail
     count) and saves only on an explicit accept, after reading the graph once more: if the
     forecast moved while the prompt was open, nothing is written and the fresh dry run is
     returned. A client that cannot show the prompt gets a refusal. No argument replaces the
     setting or the prompt.
   The save is one rule on the root with `notify=false`. No bulk call, no per-node loop.
4. **Verify.** The tool re-reads every object for up to about 20 seconds and returns
   `coveredCount`, `partial` (clipped privileges) and `notCovered`. With `timedOut` the
   cascade is still running: a later dry run shows how far it got.
5. **Later additions.** After placing new actors, run `shareGraph` again.
6. **Reaction rights** are granted per actor with `saveAccessRules`.

### `shareGraph` reference

| Parameter | Meaning |
|---|---|
| `rootId` (required) | UUID of a Graphs root actor or of a layer actor. |
| `userId` / `groupId` | The grantee — exactly one. `groupId` needs `allowGroup=true` to apply. |
| `privs` (required) | `{view, modify, remove}`. `sign`/`ds`/`execute` are rejected. |
| `confirm` | `false` (default) = dry run; `true` = apply. |
| `confirmToken` | From the dry run; required with `confirm=true`. |
| `callerUserId` | Informational, echoed back; never changes the count. |
| `waitSeconds` | How long an applied share waits for the cascade (default 20, max 25). |

Server setting `SIMULATOR_SHARE_EMAILS` — what to do with a share that would e-mail the
owners of actors in the graph. `refuse` (the default, also for an empty or unrecognised value):
nothing is written, and the dry run already reports `wouldRefuse`. `ask`: the user is asked to
confirm through the client. It is read from the MCP server's environment (or its `.env`, which
is loaded when the server starts), is set by whoever runs the server, and cannot be passed as
a tool argument. The result shows the value in force as `emailPolicy`.

Limits: a graph of more than 5000 objects is refused (share it layer by layer). Lists in the
result are capped at 200 entries, with the full counts kept. The token's key is derived from the caller's credential, the API base URL and the
workspace, so any server process acting for the same caller accepts it (other replicas of a
hosted deployment, a host that starts a process per call) and nobody else's does; signing in
again within the ten minutes makes it stale, and the reply is then a fresh dry run.

### What else a change sends

Besides the e-mail, each changed actor owned by someone other than the caller sends that
owner a realtime packet (`accessChangedOnOwnedActor`), and every changed object is posted to
the workspace's access webhook processes, if any are configured. Neither is gated by
`notify`.

### What is not protected

`shareGraph` is the protected path: it counts the owner e-mails and refuses the share, or,
where the operator allows it, puts them to the user.
The other access tools — `saveAccessRules`, `bulkSaveAccessRules`, the template and account
saves — are forwarded to the backend as they are; the MCP server does not gate them, and a
save or delete on a graph root, on a layer, or over many actors e-mails owners without anyone
being asked. For those the only protection is the model telling the user the count and asking
first. The real fix is on the backend: the owner e-mail should honour `notify`, or be sent
as one digest per change instead of one message per actor.

## Verification status

Read from the backend source (pong-server and the control-tasks access worker), December
2026. Not yet reproduced on a live system: the exact number of e-mails per share, the failure
of the tree-layer task, and the view-only share of default-form actors placed later. Treat
those three as expected behaviour, and prefer the conservative reading — assume the e-mail is
sent.

Workspace managers: for a user grantee who manages the workspace the API raises the
requested privileges to view+modify+remove before the worker runs. `shareGraph` reads the
grantee's workspace role from the users API once per run (`grantee.role`,
`grantee.roleSource` in the result): for an owner or admin the forecast uses the raised
privileges; for a member or guest it compares the request as sent, so a rule that already
equals it is unchanged and a repeated share costs nothing. Only when the role cannot be read
is a user's rule narrower than all three never taken as unchanged, and a narrower request
against a broader stored rule reported (`possibleReductions`) rather than refused. The server
itself decides by the `workspaceManaging` permission, which the public API does not expose;
reading "owner or admin" as holding it and "member or guest" as not is an assumption based on
the default roles, and any other role is treated as unreadable.

API-key sessions: the key does not tell the server who the caller is, so the caller's own
actors cannot be told apart from other people's and every owned actor is counted. Under the
default setting such a session is therefore refused for any graph that holds an owned actor,
its own included; an OAuth login removes the limitation. The dry run says so in `caller.note`
and in the refusal.

Workspace owner as caller: the worker neither skips objects nor clips privileges for the
owner. The server reads the caller's role from the workspace list; for the owner, and when the
role cannot be read, an unreadable part of the graph blocks the share, while for any other
caller an object answering 403 is reported as a predicted skip.
