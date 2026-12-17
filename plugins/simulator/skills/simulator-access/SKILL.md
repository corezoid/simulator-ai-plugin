---
name: simulator-access
description: >
  Simulator.Company access-control specialist — who can view/modify/remove/sign/execute an
  object (actor, form, account, template, tree layer). Use when the user wants to share or
  unshare an object, grant or revoke permissions, list who has access, or bulk-share. Activate
  when the user says "share this with", "give access to", "grant permission", "revoke access",
  "who can see/edit this", "set permissions", "make read-only", "поділись з", "надай доступ",
  "забери доступ", "хто має доступ", "права доступу", "дай доступ", "открой доступ",
  "отзови доступ", "кто имеет доступ", "права доступа". Also activate when a tool fails because
  the caller has NO access to an object — "request access", "I can't see this actor",
  "access denied", "403", "no permission", "запроси доступ", "немає доступу", "немає прав",
  "відмовлено в доступі", "запроси доступ", "нет доступа", "доступ запрещён". For the object's
  own data use the domain skill (`simulator-actors` / `simulator-forms` / `simulator-finance`).
---

> **Curated tool names (v2 server):** `getAccessRules`, `saveAccessRules`,
> `getTemplateActorsAccess`, `saveTemplateActorsAccess`, `getTreeLayerAccess`,
> `saveTreeLayerAccess`, `bulkSaveAccessRules`, `bulkSaveAccountPairsAccessRules`,
> `requestAccess`. Call them by these exact names.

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
- **recursive** — accepted but **ignored** by the access worker: a **Graphs** or **Layers** actor
  always cascades (section "Share a graph or a layer"); `recursive=false` does not stop it. An
  actor of a non-system template only gives a new grantee `view` on that template (if they hold
  no rule there). A Graph/Layer cascade skips direct (p2p) chats.
- **notify** (default **true**) — acts only when the call **adds** someone to the named object:
  web/mobile push to the people on it and, on an Events actor that is not a chat, the invitation
  e-mail. Send `notify=false` unless the user asks to tell people; a meeting invite
  (`simulator-meetings`) is the exception, it is meant to reach them. `notify` never covers
  **owners**: every actor whose rules change, whose owner is not you, sends that owner an "Access
  changed" e-mail (off only in the owner's own settings) and an in-app notice. A save that
  changes nothing sends nothing.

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
# Give user 4210 view + modify on an actor, but not delete (quietly):
saveAccessRules(objType="actor", objId="<actor UUID>", notify=false, rules=[
  { "action": "create", "data": {
      "userId": 4210,
      "privs": { "view": true, "modify": true, "remove": false } } }
])

# Revoke a group's access to an account entirely:
saveAccessRules(objType="account", objId="<account id>", rules=[
  { "action": "delete", "data": { "groupId": 88 } }
])

# Don't push to the grantees (the owner, if not you, is still e-mailed):
saveAccessRules(objType="actor", objId="<UUID>", notify=false, rules=[ … ])
```

`saveTemplateActorsAccess(objId=<form-template id>, rules=[…])` and
`saveTreeLayerAccess(objId=<layer id>, rules=[…])` take the same `rules` shape for the
template-actor and tree-layer scopes.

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

## Bulk

`bulkSaveAccessRules` checks every item as its own call would (a `templateActors` item of a
system form follows the rules above) and validates all items before saving any: one invalid item
fails the whole call and nothing is applied. It has no `notify`: every item is saved with
notify on, so each actor item that adds someone pushes to the people on it (and an Events actor
e-mails an invitation), and a Graphs/Layers item cascades. To share actors, call
`saveAccessRules` once per actor with `notify=false`, and ask first when many people or owners
would get mail.

```
# Many non-actor objects at once (≤50), each with its own rules:
bulkSaveAccessRules(items=[
  { "objType": "form", "objId": "42", "rules": [ … ] },
  { "objType": "formTemplate", "objId": "43", "rules": [ … ] }
])

# Share a whole account-name category across the workspace (every account named <prefix>_*):
bulkSaveAccountPairsAccessRules(accId="ws_xxx", items=[
  { "objId": "<account-name id prefix>", "rules": [ … ] }
])
```

## Share a graph or a layer

A rule on a graph or a layer does not by itself open what is on it. The access worker copies a
share of a **Graphs** or **Layers** actor in the background:

- Graphs actor → its layers (Layers actors joined to it by a hierarchy edge) → the actors placed
  on each layer **now**; Layers actor → the actors placed on it now. A reached actor's template
  gives a new grantee `view`.
- Not reached: actors placed later; the contents of a layer placed on a layer; accounts; direct
  chats; any layer or actor you hold no rule on (skipped silently, a layer with all its actors;
  a workspace owner is not held to this).
- It **replaces**: on each reached actor the grantee's `view`/`modify`/`remove` become what you
  grant, capped by what you hold there (the actor's owner keeps all three); `sign`/`ds`/`execute`
  are not touched. A narrower grant lowers rules given there directly.
- `recursive` is ignored. The result lists only the named object, predicted before the worker
  runs, and the task cannot be polled here.
- The workspace's Actor Bag graph and its layers cannot be shared: pong refuses them ("You can
  not share that system actor").

1. **Finish building first**, then share once.
2. **Pick the id**: the Graphs actor for the whole graph, the layer for one layer. The web UI also
   gives the layer's parent graph the layer rule with `recursive=false`; that still cascades, so
   the person gets that rule on every layer and actor of the graph. Don't copy it: if the person
   must open the graph itself, say so and ask.
3. **Count other owners' objects first.** In an actor-bound session the layer and access reads are
   pinned to the bound actor, so you cannot count: say so and ask.
   - The shared actor: `getActor(actorId, filter="id,title,owner")`.
   - Layers of a graph: `getRelatedActors(type="linked", actorId=<graph id>,
     filter="id,title,formTitle,owner", limit=200)`, paged by `offset`; keep the rows whose
     `formTitle` is `Layers`. It lists only layers you may view (a workspace owner's share
     reaches the others too).
   - Placed actors: `getLayerActorsPaginated(actorId=<layer id>, type="nodes",
     filter="id,title,owner,privs", limit=50)` until an empty page (`getAllLayerPlacements` has no
     owner); a node with `privs.view` false is one the cascade skips. Stop after 10 pages (500
     nodes) over all layers, or before reading when `layerStats` already puts the total above
     that: tell the user the total and that each actor owned by someone else e-mails its owner.
   - An object is yours only when `owner.id` equals a userId you know for certain is the user's;
     with an API key, or in doubt, count every owner as someone else (nicks are not unique).
   - **Ask first whenever any object belongs to someone else, or you could not count.**
4. **One call**: `saveAccessRules(objType="actor", objId, notify=false, rules=[…])`. Owners are
   e-mailed either way.
5. **Verify** after a short wait: `getAccessRules` on a few placed actors (first, last, one per
   other owner). Report what is not covered.
6. **Actors added later**: share each one directly, counting and asking as in step 3. Sharing the
   graph or layer again rewrites `view`/`modify`/`remove` on every placed actor you hold a rule
   on: it gives back removed rules, lowers raised ones and e-mails those owners; say so and ask
   first. Placing an actor of a default template on a layer gives everyone else with a rule on
   that layer `view` on it (view only, replacing their rule there), e-mailing its owner if not you.
7. **Approvers, signers, executors**: grant `sign`/`ds`/`execute` on each actor itself.
8. **Revoking cascades too**: `action:"delete"` on a graph or a layer removes the grantee's rule
   from every reached actor, direct rules included (an owner keeps theirs; a rule with
   `sign`/`ds`/`execute` keeps those, with `view`). Say what it removes and ask first.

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

- A save returns a **`taskId`** (applied async); the change may take a moment to fully propagate.
- Identify the grantee by **exactly one** of `userId` / `saId` / `groupId`.
- `privs.view/modify/remove` are required; `sign`/`ds`/`execute` optional. Setting any privilege implies `view`.
- `reactionOrders` is optional — a single executor needs only `execute:true`.
- `notify=false` stops only the grantees' push and invitation e-mail, not the owner's
  "Access changed" e-mail; `recursive` is ignored.
- **Blocked by access?** Use `requestAccess(objType, objId)` — it asks the owner (doesn't grant); approval is needed before retrying. It's the one access tool callable without `view`.
- Use `action:"delete"` (grantee id only) to revoke; `create`/`update` to grant or change.
- **A direct (p2p) chat keeps its two people.** A share that adds a third person or a group, or takes the peer out, is refused (400); do not retry. To add people, create a group chat — see `simulator-chat`.
- Resolve user/group ids first (don't guess) — grantees must belong to the workspace or the rule is rejected.
