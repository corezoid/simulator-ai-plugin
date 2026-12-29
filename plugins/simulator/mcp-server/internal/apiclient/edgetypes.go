package apiclient

import (
	"encoding/json"
	"fmt"
	"io"
)

// FindEdgeTypeID reads an edge_types listing ({"data":[{"id":..,"name":..},..]})
// from r and returns the id of the first type called name; ok is false when the
// listing has none. A workspace can hold tens of megabytes of edge types, so the
// listing is decoded one element at a time and reading stops at the match.
func FindEdgeTypeID(r io.Reader, name string) (id int, ok bool, err error) {
	dec := json.NewDecoder(r)
	if err := expectDelim(dec, '{'); err != nil {
		return 0, false, err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return 0, false, err
		}
		if key != "data" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return 0, false, err
			}
			continue
		}
		tok, err := dec.Token()
		if err != nil {
			return 0, false, err
		}
		if tok == nil { // "data": null
			continue
		}
		if tok != json.Delim('[') {
			return 0, false, fmt.Errorf("edge types: data is %v, want an array", tok)
		}
		for dec.More() {
			var et struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			}
			if err := dec.Decode(&et); err != nil {
				return 0, false, err
			}
			if et.Name == name {
				return et.ID, true, nil
			}
		}
		if err := expectDelim(dec, ']'); err != nil {
			return 0, false, err
		}
	}
	return 0, false, expectDelim(dec, '}')
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != want {
		return fmt.Errorf("edge types: got %v, want %v", tok, want)
	}
	return nil
}
