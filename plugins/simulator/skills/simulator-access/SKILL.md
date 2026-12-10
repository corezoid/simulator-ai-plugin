---
name: simulator-access
description: >
  Simulator.Company access-control specialist — who can view/modify/remove/sign/execute an
  object (actor, form, account, template), and sharing a whole graph or layer with everything
  placed on it. Use when the user wants to share or unshare an object or a graph, grant or
  revoke permissions, or list who has access. Activate
  when the user says "share this with", "share the graph with", "поділись графом",
  "розшар граф", "поделись графом", "расшарь граф", "give access to", "grant permission", "revoke access",
  "who can see/edit this", "set permissions", "make read-only", "поділись з", "надай доступ",
  "забери доступ", "хто має доступ", "права доступу", "дай доступ", "открой доступ",
  "отзови доступ", "кто имеет доступ", "права доступа". Also activate when a tool fails because
  the caller has NO access to an object — "request access", "I can't see this actor",
  "access denied", "403", "no permission", "запроси доступ", "немає доступу", "немає прав",
  "відмовлено в доступі", "запроси доступ", "нет доступа", "доступ запрещён". For the object's
  own data use the domain skill (`simulator-actors` / `simulator-forms` / `simulator-finance`).
---

> **Curated tool names (v2 server):** `shareGraph`, `getAccessRules`, `saveAccessRules`,
> `getTemplateActorsAccess`, `saveTemplateActorsAccess`, `getTreeLayerAccess`,
> `saveTreeLayerAccess`, `bulkSaveAccessRules`, `bulkSaveAccountPairsAccessRules`,
> `requestAccess`. Call them by these exact names.

> **Three rules before any grant.**
> 1. **A graph or a layer is shared with `shareGraph`** — it shows what will happen first and,
>    by default, refuses a share that would e-mail other people.
>    Never `bulkSaveAccessRules`, never a loop of `saveAccessRules` over the nodes.
> 2. **Every changed actor that someone else owns e-mails its owner** ("Access changed:
>    \<title\>"). `notify=false` does **not** stop that e-mail. This holds for any access
>    change on an actor — single, bulk, or a graph/layer cascade. Only `shareGraph` counts them
>    and stops. Before any other change that touches actors owned by other people,
>    tell the user how many owners will be e-mailed and ask; never loop or bulk over many
>    such actors without their explicit OK.
> 3. **Never grant to a group without asking the user** — a group rule reaches every member.

# Simulator.Company Access-Control Specialist

Access rules say **who** (a user, SA user, or group) can do **what** (view / modify / remove /
sign / ds / execute) to an **object**. Grants are applied **asynchronously** — save calls
return a **`taskId`**.

## The model

- **objType** — one of `actor`, `form`, `account`, `formTemplate`, `templateActors`, `treeLayer`.
- **objId** — the target object's id (actor UUID, or numeric form/account id as a string).
- **rules** — a JSON **array** of operations: `{action, data}` where `action ∈ create | update | delete`.
- **data** — identifies the grantee by **exactly one** of `userId` | `saId` | `groupId`, plus:
  - **privs** — `{view, modify, remove (required booleans), sign?, ds?, execute?}`. `view` is
    implied when any other privilege is set.
  - **reactionOrders?** — `{sign, ds, execute}` positive integers ordering those reactions
    (same number = parallel, higher waits for lower). **Optional** — pass it only to set a
    sequence. A user holding `sign`/`ds`/`execute` without an order still counts toward task
    completion; once anyone on the object has an order, such a user acts after the ordered users
    of that stage. On `update` of an actor's own access, resend `reactionOrders` to keep the
    sequence — omitting it clears the stored order. A graph/layer cascade never touches
    `sign`/`ds`/`execute` or their orders on the actors inside.
- **notify** (default **true**) — controls only the **grantee's** notification about the object
  named in the call (for a task/event actor, the e-mail telling them about it). Pass
  **`notify=false`** unless the user asked to notify the grantee. It does **not** control the
  owner e-mail described below.
- **recursive** — accepted by the API, but the worker that applies the rule does not read it.
  `recursive=false` does **not** keep a share on one object: see the cascade below. Do not use
  it and do not promise the user "this object only" for a graph or a layer.

### What a save really does

- **It cascades from a graph or a layer, always.** A rule saved on a **Graphs root** is copied
  to its layers and to every actor placed on them; a rule on a **layer actor** is copied to the
  actors placed on it. On any other object there is nothing to cascade to (the grantee also
  gets view on the actor's form template).
- **It is a snapshot.** Actors placed on the layer later get nothing (the one exception:
  default-form actors get view-only when they are placed).
- **It skips silently.** Unless you are the workspace owner, a node you hold no rule on is
  passed over, and privileges are clipped to your own. No error, no count of skipped nodes.
- **It never reaches** the contents of a layer or graph placed as a node, actors linked to the
  root that are not layers, accounts, or attachments — and it never grants
  `sign`/`ds`/`execute`.
- **It e-mails owners.** For every actor whose rules actually changed and whose owner is not
  the caller, the owner gets one "Access changed: \<title\>" e-mail. No request flag turns it
  off (only the owner's own notification settings do). One share of a graph with 400 actors
  owned by a colleague is 400 e-mails to that colleague. Saving a rule that is already in place
  changes nothing and sends nothing.
- **It is asynchronous.** The reply's `taskId` cannot be polled — `getTaskStatus` serves
  export/import tasks only. Confirm a save by reading the rules back (`getAccessRules`), not by
  assuming.

Source of these facts: the backend code (access-rules worker and e-mail helper). The
behaviour of `saveTreeLayerAccess` and the exact e-mail counts have not been confirmed on a
live system — see `$CLAUDE_PLUGIN_ROOT/docs/entities/access.md` for what is verified and how.

## Workspace context

Objects are addressed by their own id (`objId`), so most tools need no `accId`. Only
`bulkSaveAccountPairsAccessRules` takes an `accId` (defaults to the configured workspace).

## Finding the grantee (`userId` / `groupId`)

A rule's grantee is identified by a real `userId` (or `saId` / `groupId`) — resolve it first,
never guess:

- **`searchUsers(accId, query)`** — find a workspace member by name/email (the quickest path).
- **`getUsers(accId)`** — list all members.
- **`getUser(accId, userId, type="group")`** — resolve a group id when sharing with a group.

> **Share onto the `user`, never their twin actor.** Each user has a 1:1 digital-twin actor,
> but access is granted to the **`userId`** — pass `userId` in the rule's `data`, not the twin
> actor's id. The twin actor is for *transactions / accounts / graph placement*
> (`getSystemActor`), not for sharing. See `$CLAUDE_PLUGIN_ROOT/docs/entities/users.md`.

---

## Read who has access

```
getAccessRules(objType="actor", objId="<actor UUID>")      # actor | form | account | formTemplate | treeLayer
getTemplateActorsAccess(objId="<form-template id>")        # the actors of a form template
getTreeLayerAccess(objId="<layer / root actor id>")        # the actors on a tree layer
```

## Grant / change / revoke

```
# Give user 4210 view + modify on an actor, but not delete:
saveAccessRules(objType="actor", objId="<actor UUID>", rules=[
  { "action": "create", "data": {
      "userId": 4210,
      "privs": { "view": true, "modify": true, "remove": false } } }
])

# Revoke a group's access to an account entirely:
saveAccessRules(objType="account", objId="<account id>", rules=[
  { "action": "delete", "data": { "groupId": 88 } }
])

# Do not notify the grantee (the default for anything the user did not ask to announce):
saveAccessRules(objType="actor", objId="<UUID>", notify=false, rules=[ … ])
```

Before a `saveAccessRules` on an **actor you do not own**, say so to the user: its owner gets
one "Access changed" e-mail. One actor is fine once the user knows; several actors of the same
owner in a row is not — ask first, and never loop.

`saveTemplateActorsAccess(objId=<form-template id>, rules=[…])` takes the same `rules` shape
for the actors of a form template. It writes one rule on the form and sends no owner e-mail.

`saveTreeLayerAccess` is **not** a way to share a layer: the worker that applies access rules
has no handler for the tree-layer object type, so its task is expected to fail and grant
nothing (read from the backend code, not yet confirmed live). Use `shareGraph`.

---

## Share a graph with its contents

"Share graph G with user N" means the recipient can open the graph **and see its nodes**. A
rule on the graph actor alone does not guarantee that: nodes the cascade skipped show up as
grey "Access Denied" placeholders. Use **`shareGraph`**.

**How it behaves:** `shareGraph` first shows what will happen. If nobody would be e-mailed,
it shares. If sharing would e-mail other people (the owners of actors in the graph), it
**refuses by default** — such a share is for a person to make in the Simulator web UI. Only
where the server operator has switched it on (`emailPolicy: "ask"` in the result) is the user
asked to confirm instead.

```
# 1. Dry run (default) — reads only, changes nothing, returns a confirmToken:
shareGraph(rootId="<Graphs root UUID or layer UUID>", userId=4210,
           privs={ "view": true, "modify": false, "remove": false })

# 2. Apply — same arguments plus the token from step 1:
shareGraph(rootId="<same>", userId=4210,
           privs={ "view": true, "modify": false, "remove": false },
           confirm=true, confirmToken="<from the dry run>")
```

**a. Finish building first.** A share is a snapshot. Place every actor and layer, then share.

**b. Dry run and tell the user what it says.**
- `expectedOwnerEmails` — who would receive how many "Access changed" e-mails (`byOwner`,
  `total`). Say it in plain words before applying.
- `predictedSkipped` — nodes you have no access to; the backend will pass over them.
- `notReached` — nested layers/graphs placed as nodes and non-layer actors linked to the root.
- `wouldRefuse` / `refusalReason` — the share cannot be applied as asked (see below). When
  it is true, do not call `confirm=true`: tell the user the reason.
- `emailPolicy` — `"refuse"` (default) or `"ask"`: what this server does with a share that
  would e-mail other people.

**c. Apply with the token.**
- **Nobody would be e-mailed** → it shares straight away.
- **Someone would be e-mailed, `emailPolicy: "refuse"` (the default)** → the dry run already
  has `wouldRefuse: true` and no token. Tell the user who would be e-mailed and how many
  times, and that the share has to be made by a person in the Simulator web UI. That is the
  end of it: there is no argument that changes it, the setting belongs to the server operator
  (`SIMULATOR_SHARE_EMAILS=ask` in the server's environment — mention it, do not try to set
  it), and `saveAccessRules` / `bulkSaveAccessRules` are not a way round — they send the same
  e-mails without asking anyone.
- **Someone would be e-mailed, `emailPolicy: "ask"`** → the client shows the user a
  confirmation prompt listing every owner and count. Only the user's own "yes" there
  proceeds. If they decline, stop — do not retry and do not share another way. A client that
  cannot show prompts gets a refusal, as above.
- **API-key session** — the server cannot tell which actors are yours, so it counts every
  owned actor and, by default, refuses even a graph that is entirely the user's own. Say so;
  an OAuth login (`login`) is what fixes it.

**d. Other refusals — report them, do not work around them.**
- *Part of the graph could not be read* (`incomplete`) — the e-mail count cannot be
  established.
- *The share would reduce access the grantee already holds* (`predictedDowngrades`) — the
  backend clips a share to your own privileges on each object, and `shareGraph` only grants.
  Leave it to someone with full access to those objects. (`possibleReductions` is only a
  notice: the grantee holds more than requested there and is lowered to the request unless
  they manage the workspace — say so to the user.)
- *Group grantee* — ask the user, then pass `allowGroup=true`.
- *The token does not match / expired* — the graph changed since the dry run or 10 minutes
  passed. The reply is a fresh dry run: read it to the user again and use its token.

**e. One call.** An applied share saves a single rule on the root with `notify=false`. Do not
add `bulkSaveAccessRules` or per-node `saveAccessRules` "to be sure".

**f. Report coverage.** The tool waits a short time for the cascade and reads every object
back: `coveredCount`, `partial` (privileges clipped to yours), `notCovered` (skipped or not
yet applied), plus `notReached` and `neverCovered`. Tell the user what is **not** shared, by
title — do not report "shared" when `notCovered` is non-empty. `timedOut: true` means the
share is made and the cascade is still running on the server: run a dry run a minute later
to read how far it got; never send the share again.

**g. After adding actors, share again** (dry run, then apply). Objects that already carry
the rule are not rewritten and send nothing; only the new ones count. (If the result says
`grantee.role: "unknown"`, the count is cautious and may include objects that will not
change.)

**h. `sign` / `ds` / `execute` are per-actor.** `shareGraph` rejects them. Grant them on the
specific actor with `saveAccessRules` (see `simulator-tasks`).

**Not covered by any graph share:** accounts (share with
`saveAccessRules(objType="account")`), attachments, the contents of a nested layer/graph (run
`shareGraph` on that layer too), nodes owned by people who never shared them with you (their
owner has to share them).

**Any other access change on a graph or layer actor cascades the same way** — an update or
a delete (unsharing) on the root rewrites the rule on every placed actor and e-mails their
owners exactly as a share does. `shareGraph` only grants, and the other access tools neither
count those e-mails nor ask anyone. So before such a change: run a `shareGraph` dry run on the
root to see who owns what, tell the user how many owners will be e-mailed, and go ahead only
on their explicit OK.

The evidence behind each statement: `$CLAUDE_PLUGIN_ROOT/docs/entities/access.md`.

### Actors access of a system form (Events, Graphs, Layers, …)

A rule on the actors of a **system form** (`type: "system"`) gives the grantee access to every
actor of that form, existing and new; deleting the rule revokes it. The backend restricts it:

- **Who:** only a workspace user with the `system_actors:management` permission (owner and admin
  roles by default). Anyone else — a member, a guest, an API key — gets **403**.
- **Whom:** only **API keys** (`userId` of a user of type `api`) can be **added**. Adding a person
  or a group returns **400**: share the individual actors instead. Existing rules of any grantee
  can still be updated or deleted.
- **What:** only `privs.view` and `privs.modify` are applied. The other privileges of an
  existing rule stay as they are; `view: false` drops all privileges of the rule, and `modify`
  is not granted without `view`. Unlike other objects, `view` is not implied here: to grant
  access, send `view: true` explicitly.
- **Route:** `saveAccessRules(objType="templateActors", …)` is the same call as
  `saveTemplateActorsAccess`, so these rules apply to it too.
- **The form owner's rule** (the system user, `userId` 0) is read-only: changing or deleting it
  returns **400**. Leave it out of `rules`.

```
# Let API key 7001 read all events (Events form template 12):
saveTemplateActorsAccess(objId="12", rules=[
  { "action": "create", "data": {
      "userId": 7001,
      "privs": { "view": true, "modify": false, "remove": false } } }
])
```

## Bulk tools — ask first

Neither bulk tool has a `notify` parameter: notifications are always on. Treat both as
exceptional, not as the way to share "many things".

**`bulkSaveAccessRules`** (≤50 items). Every item is its own asynchronous task with its own
cascade, and every changed actor owned by someone else e-mails its owner — 50 actors of one
owner is 50 e-mails.

- **Never** for a graph or a layer (`shareGraph`), and never for actors owned by other people
  until you have read their owners (`getActor(filter="id,title,ownerId")`), told the user how
  many e-mails each owner will get, and received an explicit yes.
- Reasonable for forms, accounts, templates, and actors the caller owns (no owner e-mail).
- It checks every item as its own call would (a `templateActors` item of a system form follows
  the rules above) and validates all items before saving any: one invalid item fails the whole
  call and nothing is applied.

```
bulkSaveAccessRules(items=[
  { "objType": "form", "objId": "42", "rules": [ … ] },
  { "objType": "actor", "objId": "<UUID of an actor you own>", "rules": [ … ] }
])
```

**`bulkSaveAccountPairsAccessRules`** changes every account named `<prefix>_*` across the
workspace that the caller can modify. The number of accounts is not known in advance and the
reply is just `"ok"` — no count, no list of failures. State the scope to the user and get an
explicit yes; afterwards spot-check with `getAccessRules(objType="account")`. It shares
accounts only, not the actors that hold them.

```
bulkSaveAccountPairsAccessRules(accId="ws_xxx", items=[
  { "objId": "<account-name id prefix>", "rules": [ … ] }
])
```

---

## Requesting access (when YOU can't see an object)

Mid-task a tool may fail with **403 / Access Denied** (or `getActor` etc. returns not-found)
because the current user has **no `view` access** to that object. Don't give up or guess —
ask the owner for access with **`requestAccess`**:

```
requestAccess(objType="actor", objId="<actor UUID>")          # request view access
requestAccess(objType="actor", objId="<actor UUID>", modify=true)   # request view + edit
```

- `requestAccess` does **not** grant access — it raises a request to the object's **owner(s)**
  (creates a REQUEST_ACCESS invite + a request-access event they can approve/decline). You then
  have to wait for approval before the blocked operation will work.
- **Idempotent:** a pending request for the same object is reused, not duplicated — calling it
  again is safe and returns the existing invite + `requestEventId`.
- You do **not** need access to the object to call it (it's the one access tool that works
  without `view`). `objType` is usually `actor`; it also accepts `form` / `account` / template
  / `treeLayer`.
- This is the **requesting** side. **Approving** a request is the owner granting access — i.e.
  a normal `saveAccessRules(... privs:{view:true})` on the object (or the owner acts on the
  request-access event in the UI).

> When a read/write step is blocked by access, tell the user it's blocked, call `requestAccess`,
> and report that approval is pending — rather than failing silently or inventing data.

---

## Tips

- **Graph or layer → `shareGraph`** (dry run; if it says `wouldRefuse`, report the reason and stop; otherwise `confirm=true` with the `confirmToken`).
- A save returns a **`taskId`** (applied async) that cannot be polled; read the rules back with `getAccessRules` to confirm.
- Identify the grantee by **exactly one** of `userId` / `saId` / `groupId`.
- `privs.view/modify/remove` are required; `sign`/`ds`/`execute` optional. Setting any privilege implies `view`.
- `reactionOrders` is optional — a single executor needs only `execute:true`.
- Pass `notify=false` by default. It silences the grantee's notification only — the owner of each changed actor is still e-mailed. `recursive` has no effect.
- More than one e-mail to the same owner, or any group grantee ⇒ ask the user first.
- **Blocked by access?** Use `requestAccess(objType, objId)` — it asks the owner (doesn't grant); approval is needed before retrying. It's the one access tool callable without `view`.
- Use `action:"delete"` (grantee id only) to revoke; `create`/`update` to grant or change.
- Resolve user/group ids first (don't guess) — grantees must belong to the workspace or the rule is rejected.
