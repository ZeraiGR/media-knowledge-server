package main

import (
	"strings"
	"testing"
)

func testStudy(t *testing.T, path string, call func(string, string, string, int) string) {
	t.Helper()
	p, a := path+"/position", path+"/annotations"
	const op = "000000000000000000000000000000ab"
	if data := call("GET", p, "", 200); data != `{"ms":0,"op":"","version":0}` {
		t.Fatal(data)
	}
	if data := call("GET", a, "", 200); data != `{"items":[],"version":0}` {
		t.Fatal(data)
	}
	write := `{"version":0,"ms":89000,"op":"` + op + `"}`
	saved := call("POST", p, write, 200)
	if !strings.Contains(saved, `"version":1`) || call("POST", p, write, 409) != saved {
		t.Fatal(saved)
	}
	for _, bad := range []string{"{}", strings.Replace(write, "89000", "-1", 1), write + "{}", strings.Replace(write, op, "bad", 1)} {
		call("POST", p, bad, 400)
	}
	item := `{"tab":2,"ms":210,"end":500,"name":"Привет","id":"` + op + `"}`
	doc := `{"version":0,"items":[` + item + `]}`
	for _, bad := range []string{"{}", strings.Replace(doc, "500", "210", 1), strings.Replace(doc, item, item+","+item, 1), strings.Replace(doc, "Привет", "", 1), strings.Replace(doc, "2,", "3,", 1)} {
		call("POST", a, bad, 400)
	}
	call("POST", a, strings.Repeat(" ", maxAnnotationBytes+1), 413)
	call("POST", a, doc, 200)
	current := call("GET", a, "", 200)
	if got := call("GET", a+"?since=1", "", 200); got != `{"version":1}` {
		t.Fatal(got)
	}
	if got := call("GET", a+"?since=0", "", 200); got != current {
		t.Fatal(got)
	}
	if !strings.Contains(current, "Привет") || call("POST", a, `{"version":0,"items":[]}`, 409) != current {
		t.Fatal(current)
	}
	if call("GET", p, "", 200) != saved {
		t.Fatal("position overwritten")
	}
	rewind := strings.Replace(strings.Replace(write, "89000", "1000", 1), ":0,", ":1,", 1)
	call("POST", p, rewind, 200)
	if !strings.Contains(call("POST", p, write, 409), `"ms":1000,`) {
		t.Fatal("stale write overwrote rewind")
	}
	call("POST", a, `{"version":1,"items":[]}`, 200)
	if got := call("GET", a, "", 200); got != `{"items":[],"version":2}` {
		t.Fatal(got)
	}
}
