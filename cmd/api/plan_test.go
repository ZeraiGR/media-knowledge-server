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
	const collection = "11111111111111111111111111111111"
	body := fmt.Sprintf(`{"revision":%d,"queue":["%s:%s","%s"],"history":{},"collections":[{"id":"%s","name":"Занятие","clips":["%s:%s"]}]}`, v.Revision, id, clip, id, collection, id, clip)
	for _, bad := range []string{
		strings.Replace(body, "Занятие", "  ", 1),
		strings.Replace(body, collection, "bad", 1),
		strings.Replace(body, `"clips":["`+id+":"+clip+`"]`, `"clips":["`+id+`"]`, 1),
		strings.Replace(body, `"clips":[`, `"clips":["`+id+":"+clip+`",`, 1),
	} {
		call("POST", "/plan", bad, 400)
	}
	call("POST", "/plan", body, 200)
	v = read()
	call("POST", "/plan", fmt.Sprintf(`{"revision":%d,"queue":["%s:%s","%s"],"history":{}}`, v.Revision, id, clip, id), 200)
	v = read()
	if len(v.Collections) != 1 || v.Collections[0].Clips[0] != id+":"+clip {
		t.Fatal("legacy client discarded collection")
	}
	withStep := func(step string) string {
		return fmt.Sprintf(`{"revision":%d,"queue":["%s:%s","%s"],"history":{},"collections":[{"id":"%s","name":"Занятие","clips":["%s:%s"]%s}]}`, v.Revision, id, clip, id, collection, id, clip, step)
	}
	call("POST", "/plan", withStep(`,"resume":"other"`), 400)
	call("POST", "/plan", withStep(`,"resume":"`+id+":"+clip+`"`), 200)
	v = read()
	call("POST", "/plan", withStep(""), 200)
	v = read()
	if c := v.Collections[0]; c.Resume == nil || *c.Resume != id+":"+clip {
		t.Fatal("old client erased current step")
	}
	call("POST", "/plan", withStep(`,"resume":""`), 200)
	v = read()
	if c := v.Collections[0]; c.Resume == nil || *c.Resume != "" {
		t.Fatal("completion did not clear current step")
	}
	schedule := func(reviews string) string {
		return fmt.Sprintf(`{"revision":%d,"queue":["%s:%s","%s"],"history":{"%s:%s":{"completed":100}}%s}`, v.Revision, id, clip, id, id, clip, reviews)
	}
	key := id + ":" + clip
	extra := `,"reviews":{"` + key + `":{"answered":200,"due":86400200,"days":1,"ease":250,"grade":4}}`
	for _, bad := range []string{strings.Replace(extra, "86400200", "100", 1), strings.Replace(extra, "250", "129", 1), strings.Replace(extra, key, id, 1), strings.Replace(extra, `"grade":4`, `"grade":6`, 1)} {
		call("POST", "/plan", schedule(bad), 400)
	}
	initial := schedule(extra)
	call("POST", "/plan", initial, 200)
	call("POST", "/plan", initial, 409)
	v = read()
	call("POST", "/plan", schedule(""), 200)
	v = read()
	if v.Reviews[key].Due != 86400200 {
		t.Fatal("old client erased review")
	}
	call("POST", "/plan", schedule(`,"reviews":{}`), 200)
	v = read()
	if len(v.Reviews) != 0 {
		t.Fatal("opt out did not clear review")
	}
	call("POST", "/plan", schedule(extra), 200)
	v = read()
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
	if len(v.Queue) != 1 || v.Queue[0] != id || len(v.Clips) > 0 || len(v.Reviews) > 0 {
		t.Fatal("deleted fragment remains")
	}
	call("POST", "/plan", fmt.Sprintf(`{"revision":%d,"queue":["%s"],"history":{}}`, v.Revision, clip), 200)
	v = read()
	if len(v.Collections) != 1 || len(v.Clips) != 0 {
		t.Fatal("stale clip became playable")
	}
	call("POST", "/plan", fmt.Sprintf(`{"revision":%d,"queue":[],"history":{},"collections":[]}`, v.Revision), 200)
	if len(read().Collections) != 0 {
		t.Fatal("collection deletion not persisted")
	}
	if len(v.Queue) != 0 {
		t.Fatal("unavailable material")
	}
}
