package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testTranscripts(t *testing.T, h http.Handler, account string) {
	t.Helper()
	const owner = "owner@example.org"
	const reader = "reader@example.org"
	const path = "/v1/videos/show/transcript"
	const data = `{"version":0,"items":[{"ms":3640,"name":"Личная реплика"}]}`
	call := func(login, id, url, body string, want int) string {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("X-Media-Knowledge", "1")
		req.Header.Set("Tailscale-User-Login", login)
		if id != "" {
			req.Header.Set("X-Media-Knowledge-Account", id)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, url, w.Code, want)
		}
		return w.Body.String()
	}
	for _, body := range []string{"", data} {
		call(reader, account, path, body, 403)
		call(owner, "", path, body, 403)
		call(owner, "wrong", path, body, 403)
		for _, id := range []string{"gone", "pending", "missing"} {
			call(owner, account, "/v1/videos/"+id+"/transcript", body, 404)
		}
	}
	for _, bad := range []string{`{"version":0,"items":[]}`, strings.Replace(data, "3640", "-1", 1), strings.Replace(data, "3640", "null", 1), strings.Replace(data, "Личная реплика", " ", 1), data + data, strings.Replace(data, "version", "field", 1)} {
		call(owner, account, path, bad, 400)
	}
	call(owner, account, path, strings.Repeat("x", maxTranscriptBytes+1), 413)
	if !strings.Contains(call(owner, account, path, "", 200), `"version":0`) {
		t.Fatal("not empty")
	}
	if !strings.Contains(call(owner, account, path, data, 200), `"version":1`) {
		t.Fatal("first write")
	}
	for _, reply := range []string{call(owner, account, path, strings.Replace(data, "Личная", "Старая", 1), 409), call(owner, account, path, "", 200)} {
		var snapshot struct {
			Version int64
			Items   []transcriptCue
		}
		if json.Unmarshal([]byte(reply), &snapshot) != nil || snapshot.Version != 1 || len(snapshot.Items) != 1 || *snapshot.Items[0].MS != 3640 || snapshot.Items[0].Name != "Личная реплика" {
			t.Fatal("lost concurrent change")
		}
	}
	next := strings.Replace(data, `"version":0`, `"version":1`, 1)
	call(owner, account, path, strings.Replace(next, "реплика", strings.Repeat("а", 12000), 1), 200)
	catalog := call(owner, account, "/v1/videos?materials=1", "", 200)
	if !strings.Contains(catalog, `"transcriptVersion":2`) || strings.Contains(catalog, "Личная") {
		t.Fatal("catalog must only contain revision")
	}
}
