package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func testPlan(t *testing.T, path string, call func(string, string, string, int) string) {
	t.Helper()
	const clip = "000000000000000000000000000000cd"
	id := path[1:]
	item := `{"tab":2,"ms":210,"end":500,"name":"Отрывок","id":"` + clip + `"}`
	call("POST", path+"/annotations", `{"version":2,"items":[`+item+`]}`, 200)
	type view struct {
		Revision int64 `json:"revision"`
		learningPlan
		Clips map[string]annotation `json:"clips"`
	}
	read := func() view {
		var v view
		if err := json.Unmarshal([]byte(call("GET", "/plan", "", 200)), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := read()
	if v.Clips[id+":"+clip].Name != "Отрывок" || len(v.Queue) != 0 || v.History == nil {
		t.Fatal(v)
	}
	save := fmt.Sprintf(`{"revision":%d,"queue":["%s:%s","%s"],"history":{"%s":{"completed":100,"reviewed":200}}}`, v.Revision, id, clip, id, id)
	for _, bad := range []string{"{}", strings.Replace(save, ":200", ":12", 1), strings.Replace(save, id+":"+clip, id, 1), strings.Replace(save, id, "bad", 1)} {
		call("POST", "/plan", bad, 400)
	}
	call("POST", "/plan", strings.Repeat(" ", (1<<20)+1), 413)
	saved := call("POST", "/plan", save, 200)
	if call("POST", "/plan", save, 409) != saved {
		t.Fatal("stale plan overwritten")
	}
	v = read()
	if len(v.Queue) != 2 || v.Queue[0] != id+":"+clip || v.History[id].Reviewed != 200 {
		t.Fatal(v)
	}
	since := fmt.Sprintf("/plan?since=%d", v.Revision)
	if strings.Contains(call("GET", since, "", 200), "queue") {
		t.Fatal("unchanged plan reloaded")
	}
	call("POST", path+"/annotations", `{"version":3,"items":[`+strings.Replace(item, "Отрывок", "Правка", 1)+`]}`, 200)
	if !strings.Contains(call("GET", since, "", 200), "Правка") {
		t.Fatal("clip rename not reflected")
	}
	call("POST", path+"/annotations", `{"version":4,"items":[]}`, 200)
	v = read()
	if len(v.Queue) != 1 || v.Queue[0] != id || len(v.Clips) > 0 {
		t.Fatal("deleted fragment remains")
	}
	call("POST", "/plan", fmt.Sprintf(`{"revision":%d,"queue":["%s"],"history":{}}`, v.Revision, clip), 200)
	if len(read().Queue) != 0 {
		t.Fatal("unavailable material")
	}
}
