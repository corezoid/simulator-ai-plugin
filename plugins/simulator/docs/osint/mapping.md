# Mapping: using the workspace's own forms

By default `osintCaseBuild` puts the entities of a case into forms of its own — `OSINT
Person`, `OSINT Organization`, … A **mapping** says which forms of *your* workspace to use
instead: people as actors of your `Contact` form, companies of your `Client` form, products
of your `Product` form. The same mapping lets `osintCaseAnalyze(layerId)` read those forms
back as people, organizations and products.

```
osintCasePlan(casePath, mappingPath="crm.map.yaml")       # what would be created, and where
osintCaseBuild(casePath, mappingPath="crm.map.yaml")
osintCaseAnalyze(layerId, mappingPath="crm.map.yaml")
```

`mapping` takes the YAML as text; `mappingPath` a file, on the local server.

## Format

```yaml
mapping:
  id: crm
  note: free text

forms:                      # by entity type
  person:
    form: Contact           # the form's title …
    fields:                 # attribute of the entity → id of the form's field
      phone: item_17012345
      dob: item_17012346
  organization:
    form_id: 501            # … or its id

kinds:                      # by the entity's `kind` attribute; wins over forms
  software product:
    form: Product
    type: asset             # what actors of this form are when a layer is read back (default other)
    fields:
      identifier: item_sku
```

- `forms` keys are entity types: `person`, `organization`, `asset`, `location`, `document`,
  `digital`, `other`. `kinds` keys are values of `attrs.kind`, compared without regard to
  case — this is how one type (an `asset`) goes to different forms (a product, a vessel).
- A form is named by `form` (its exact title) or `form_id`, not both. Use `form_id` for a
  system form: those are not found by title. Field ids are the `id` of the form's fields
  (`getForm` shows them).
- An entity the mapping names no form for goes to its `OSINT <Type>` form as before, so a
  mapping can cover only part of a case.

## What a build does with a mapped form

- **It never creates or changes the form.** A form that is not in the workspace, or lacks a
  field the mapping names, stops the build before anything is written; the error lists the
  form's fields.
- The actor gets the entity's title, the mapped attributes in the mapped fields, its
  description (all attributes, sources and grades) and its ref `osint:<caseId>:<entityId>`.
  The form's colour is kept. Attributes with no mapped field stay in the description.
- The actor is found again by its ref, so building twice creates nothing new. Its picture is
  set once; a picture that is already there — the build's or the user's — is left alone.
- A form that is a child in a tree of forms (the platform's `Human` is one) is handled: the
  actor is created under the root of the tree with the child's fields and default values.

## Reading a layer with a mapping

Without a mapping, an actor of a form the engine does not know is read as `other`, and the
rules that need people and organizations — beneficial owners, directorships, conflicts of
interest — do not see it. With one, actors of the mapped forms are read as the types the
mapping gives, with the mapped fields as attributes. An actor a build made keeps its id in
the case (the end of its ref); any other gets `n1`, `n2`, ….

## Limits

- Only text fields are filled: a mapped field receives the attribute as text. Select, date
  and reference fields are not supported yet.
- The evidence grade has no field in a workspace form; it stays in the description, and a
  layer read back grades such actors by the layer (`F`).
- Relations are still links named after their type; a mapping does not choose link types.
