package osint

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// A mapping says which forms of the workspace the entities of a case become
// actors of, instead of the plugin's own OSINT forms: people in the
// workspace's "Human" form, companies in its "Client" form. The same mapping
// reads a layer back: actors of those forms are entities of those types.
//
// A mapped form is the workspace's own. A build creates actors in it and fills
// the fields the mapping names; it never changes the form.

// Mapping is a parsed mapping file.
type Mapping struct {
	Meta  MappingMeta        `yaml:"mapping,omitempty"`
	Forms map[string]FormMap `yaml:"forms,omitempty"`
	Kinds map[string]FormMap `yaml:"kinds,omitempty"`
}

// MappingMeta names a mapping.
type MappingMeta struct {
	ID   string `yaml:"id,omitempty"`
	Note string `yaml:"note,omitempty"`
}

// FormMap is one form of the workspace and where an entity's attributes go in
// it. The form is named by its title or by its id.
type FormMap struct {
	Form   string            `yaml:"form,omitempty"`
	FormID int               `yaml:"form_id,omitempty"`
	Type   string            `yaml:"type,omitempty"` // under kinds: the entity type actors of this form are read back as
	Fields map[string]string `yaml:"fields,omitempty"`
}

// key identifies the form within a plan and a build.
func (f FormMap) key() string {
	if f.FormID != 0 {
		return fmt.Sprintf("form #%d", f.FormID)
	}
	return f.Form
}

const maxMappingBytes = 1 << 20

// LoadMapping parses a mapping and checks it.
func LoadMapping(src []byte) (*Mapping, error) {
	if len(src) > maxMappingBytes {
		return nil, fmt.Errorf("mapping is %d bytes; the limit is %d", len(src), maxMappingBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(src))
	dec.KnownFields(true)
	m := &Mapping{}
	if err := dec.Decode(m); err != nil {
		return nil, fmt.Errorf("mapping YAML: %w", err)
	}
	if len(m.Forms)+len(m.Kinds) == 0 {
		return nil, fmt.Errorf("mapping names no forms: give forms (by entity type) or kinds (by the entity's kind attribute)")
	}
	check := func(where string, f FormMap) error {
		switch {
		case f.Form == "" && f.FormID == 0:
			return fmt.Errorf("%s: give form (its title) or form_id", where)
		case f.Form != "" && f.FormID != 0:
			return fmt.Errorf("%s: give form or form_id, not both", where)
		case f.FormID < 0:
			return fmt.Errorf("%s: form_id must be positive", where)
		}
		for attr, field := range f.Fields {
			if !metricRe.MatchString(attr) {
				return fmt.Errorf("%s: fields.%s is not an attribute name", where, attr)
			}
			if strings.TrimSpace(field) == "" || strings.HasPrefix(field, "__form__") {
				return fmt.Errorf("%s: fields.%s must name a field id of the form", where, attr)
			}
		}
		return nil
	}
	for _, t := range sortedKeys(m.Forms) {
		if !contains(entityTypes, t) {
			return nil, fmt.Errorf("forms.%s is not an entity type (%s)", t, strings.Join(entityTypes, ", "))
		}
		if m.Forms[t].Type != "" {
			return nil, fmt.Errorf("forms.%s: type is only for kinds", t)
		}
		if err := check("forms."+t, m.Forms[t]); err != nil {
			return nil, err
		}
	}
	for _, k := range sortedKeys(m.Kinds) {
		f := m.Kinds[k]
		if normalize(k) == "" {
			return nil, fmt.Errorf("kinds has an empty key")
		}
		if f.Type != "" && !contains(entityTypes, f.Type) {
			return nil, fmt.Errorf("kinds.%s: type %q is not an entity type", k, f.Type)
		}
		if err := check("kinds."+k, f); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// target is the workspace form an entity goes to, if the mapping names one:
// by its kind attribute first, then by its type.
func (m *Mapping) target(e *Entity) (FormMap, bool) {
	if m == nil {
		return FormMap{}, false
	}
	if kind := normalize(e.Attrs["kind"]); kind != "" {
		for _, k := range sortedKeys(m.Kinds) {
			if normalize(k) == kind {
				return m.Kinds[k], true
			}
		}
	}
	f, ok := m.Forms[e.Type]
	return f, ok
}
