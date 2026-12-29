package apiclient

import (
	"io"
	"strings"
	"testing"
)

func TestFindEdgeTypeID(t *testing.T) {
	cases := []struct {
		name, body string
		id         int
		ok, err    bool
	}{
		{"match", `{"data":[{"id":3,"name":"link"},{"id":42,"name":"hierarchy","x":{"y":[1]}}]}`, 42, true, false},
		{"other keys first", `{"total":{"n":2},"data":[{"id":7,"name":"hierarchy"}]}`, 7, true, false},
		{"first match wins", `{"data":[{"id":1,"name":"hierarchy"},{"id":2,"name":"hierarchy"}]}`, 1, true, false},
		{"absent", `{"data":[{"id":3,"name":"link"}],"total":1}`, 0, false, false},
		{"empty", `{"data":[]}`, 0, false, false},
		{"null data", `{"data":null}`, 0, false, false},
		{"no data", `{}`, 0, false, false},
		{"not an object", `[1]`, 0, false, true},
		{"data not an array", `{"data":{"id":1}}`, 0, false, true},
		{"cut off", `{"data":[{"id":3,"name":"link"},`, 0, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, ok, err := FindEdgeTypeID(strings.NewReader(c.body), "hierarchy")
			if id != c.id || ok != c.ok || (err != nil) != c.err {
				t.Fatalf("got (%d, %v, %v), want (%d, %v, err=%v)", id, ok, err, c.id, c.ok, c.err)
			}
		})
	}
}

// endless yields a listing that never ends after its first element.
type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	const head, item = `{"data":[{"id":5,"name":"hierarchy"}`, `,{"id":6,"name":"custom"}`
	src := item
	if e.read == 0 {
		src = head
	}
	n := copy(p, src)
	e.read += n
	return n, nil
}

func TestFindEdgeTypeIDStopsAtMatch(t *testing.T) {
	src := &endless{}
	id, ok, err := FindEdgeTypeID(io.Reader(src), "hierarchy")
	if id != 5 || !ok || err != nil {
		t.Fatalf("got (%d, %v, %v)", id, ok, err)
	}
	if src.read > 64<<10 {
		t.Errorf("read %d bytes after the match", src.read)
	}
}
