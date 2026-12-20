package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func testWorkspace(t *testing.T, path string, call func(string, string, string, int) string) {
	t.Helper()
	const endpoint = "/workspace"
	for _, bad := range []string{`{"profile":""}`, `{"folders":["a","a"]}`, `{"chatPins":["library"]}`, `{"record.tabs.v1":["!0","!1","!2","!3"]}`, `{"dark":[]}`, `{"chatOrder":null}`} {
		call("POST", endpoint, `{"revision":0,"settings":`+bad+"}", 400)
	}
	initial := `{"revision":0,"settings":{"folders":["Пустая"],"record.tabs.v1":["2","1","!3","0"]}}`
	call("POST", endpoint, initial, 200)
	call("POST", endpoint, initial, 409)
	call("POST", endpoint, `{"revision":1,"settings":{"profile":"Имя"}}`, 200)
	if s := call("GET", endpoint+"?since=2", "", 200); s != `{"revision":2}` {
		t.Fatal(s)
	}
	if s := call("GET", endpoint, "", 200); !strings.Contains(s, "Имя") || !strings.Contains(s, "Пустая") {
		t.Fatal(s)
	}
	profile := endpoint + "/profile"
	cover := endpoint + "/cover-" + path[1:]
	call("POST", endpoint+"/chat-"+path[1:], `{"bytes":12}`, 404)
	call("POST", profile, `{"bytes":1048577}`, 400)
	for _, slot := range []string{profile, cover} {
		call("GET", slot, "", 404)
		var link map[string]string
		if json.Unmarshal([]byte(call("POST", slot, `{"bytes":12}`, 200)), &link) != nil || !strings.Contains(link["url"], "/videos/workspace/") || !strings.Contains(link["url"], "content-length") {
			t.Fatal("missing signed image length")
		}
		call("POST", slot, `{"bytes":11,"version":"v1"}`, 409)
		call("POST", slot, `{"bytes":12,"version":"v1"}`, 200)
		call("POST", slot, `{"bytes":12,"version":"v2"}`, 409)
		if !strings.Contains(call("GET", slot, "", 200), "versionId=v1") {
			t.Fatal("missing image version")
		}
	}
	call("POST", cover, `{"previous":"v1","version":"removed"}`, 400)
	call("POST", profile, `{"previous":"v1","version":"removed"}`, 200)
	call("GET", profile, "", 404)
}
