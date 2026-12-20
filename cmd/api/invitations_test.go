package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func testReaderAccess(t *testing.T, db *pgxpool.Pool, h http.Handler) {
	const owner = "owner@example.org"
	const reader = "reader@example.org"
	const other = "other@example.org"
	const create = `{"chatId":"shared","login":"reader@example.org"}`
	const chat = "/reader/chats/shared"
	const play = chat + "/videos/"
	call := func(login, method, path, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/v1"+path, strings.NewReader(body))
		r.Header.Set("X-Media-Knowledge", "1")
		r.Header.Set("Tailscale-User-Login", login)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d", method, path, w.Code, want)
		}
		return strings.TrimSpace(w.Body.String())
	}
	call(owner, "GET", "/invitations", "", 404)
	call(reader, "GET", "/reader/chats", "", 404)
	// The existing fixture uses temporary chat tables. Keep the new
	// foreign key and its target in that same disposable schema.
	if _, err := db.Exec(t.Context(), "SET search_path TO pg_temp"); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(t.Context(), "RESET search_path")
	t.Setenv("MK_READER_ACCESS", "1")
	l, err := openLibrary(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	h = routes(db.Ping, l)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO library_chats(owner_hash,id,title,folder) VALUES ($1,'shared','Chat','private'), ($1,'other','secret','private')`, testOwner)
	exec(`INSERT INTO library_posts(owner_hash,id,chat_id,title,body) VALUES ($1,'p','shared','Info','Hello'),($1,'q','other','secret','hidden')`, testOwner)
	exec(`INSERT INTO library_videos(owner_hash,id,chat_id,title,bytes,object_version,ready_at,removed_at,position_ms)
 VALUES ($1,'show','shared','Lesson',1,'v1',now(),NULL,12345),
 ($1,'pending','shared','pending',1,NULL,NULL,NULL,0),
 ($1,'gone','shared','gone',1,'v2',now(),now(),0),
 ($1,'private','other','secret',1,'v3',now(),NULL,0)`, testOwner)
	defer exec("DELETE FROM library_chats WHERE id IN ('shared','other')")
	defer exec("DELETE FROM library_posts WHERE chat_id IN ('shared','other')")
	defer exec("DELETE FROM library_videos WHERE chat_id IN ('shared','other')")
	for _, login := range []string{"", reader + ", " + owner} {
		call(login, "GET", "/reader/chats", "", 403)
	}
	for _, header := range []string{"Origin", "X-Media-Knowledge-Account", "Tailscale-User-Login"} {
		r := httptest.NewRequest("GET", "/v1/reader/chats", nil)
		r.Header.Set("Tailscale-User-Login", reader)
		r.Header.Set("X-Media-Knowledge", "1")
		r.Header.Add(header, "extra")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("allowed %s", header)
		}
	}
	call(reader, "POST", "/invitations", create, 403)
	call(owner, "POST", "/invitations", strings.Replace(create, "shared", "library", 1), 400)
	call(owner, "POST", "/invitations", strings.Replace(create, reader, owner, 1), 400)
	call(owner, "POST", "/invitations", strings.Replace(create, reader, "invalid", 1), 400)
	invite := func() (string, string) {
		var v struct{ ID, Token string }
		if err := json.Unmarshal([]byte(call(owner, "POST", "/invitations", create, 200)), &v); err != nil || len(v.Token) != 64 || v.ID == "" {
			t.Fatal("missing invitation")
		}
		if strings.Contains(call(owner, "GET", "/invitations", "", 200), v.Token) {
			t.Fatal("list leaks token")
		}
		return "/invitations/" + v.ID + "/revoke", `{"token":"` + v.Token + `"}`
	}
	revoke, token := invite()
	call(owner, "POST", "/invitations", create, 409)
	call(other, "POST", "/reader/preview", token, 404)
	call(other, "POST", "/reader/accept", token, 404)
	call(reader, "POST", "/reader/preview", token, 200)
	call(reader, "GET", chat, "", 404)
	call(owner, "POST", revoke, "", 200)
	call(reader, "POST", "/reader/accept", token, 404)
	stale, expired := invite()
	exec("UPDATE library_invitations SET expires_at=now()-interval '1 minute'")
	call(reader, "POST", "/reader/accept", expired, 404)
	revoke, token = invite()
	call(owner, "POST", stale, "", 404)
	call(reader, "POST", "/reader/accept", token, 200)
	call(reader, "POST", "/reader/accept", token, 404)
	call(owner, "POST", "/invitations", create, 409)
	if call(other, "GET", "/reader/chats", "", 200) != "[]" {
		t.Fatal("guest can list other chats")
	}
	if !strings.Contains(call(reader, "GET", "/reader/chats", "", 200), "Chat") {
		t.Fatal("missing chat")
	}
	for _, path := range []string{"/workspace", "/videos", "/posts", "/chats", "/plan", "/invitations", "/videos/show/play"} {
		call(reader, "GET", path, "", 403)
	}
	call(reader, "POST", "/posts", "{}", 403)
	call(reader, "POST", revoke, "", 403)
	call(other, "GET", chat, "", 404)
	call(reader, "GET", "/reader/chats/other", "", 404)
	testTranscripts(t, h, l.accountID)
	feed := call(reader, "GET", chat, "", 200)
	if strings.Contains(feed, "transcript") || strings.Contains(feed, "Личная") {
		t.Fatal("reader received owner transcript")
	}
	if !strings.Contains(feed, "Lesson") || !strings.Contains(feed, "Hello") {
		t.Fatal("missing content")
	}
	for _, hidden := range []string{"gone", "pending", "secret", "position", "annotations", "private", "12345"} {
		if strings.Contains(feed, hidden) {
			t.Fatalf("leaked %s", hidden)
		}
	}
	for _, id := range []string{"gone", "pending", "private"} {
		call(reader, "GET", play+id+"/play", "", 404)
	}
	call(other, "GET", play+"show/play", "", 404)
	if !strings.Contains(call(reader, "GET", play+"show/play", "", 200), "versionId=v1") {
		t.Fatal("missing object version")
	}
	study := func(login string) string {
		var info struct{ GrantID string }
		if err := json.Unmarshal([]byte(call(login, "GET", chat, "", 200)), &info); err != nil || info.GrantID == "" {
			t.Fatal("missing grant")
		}
		return "/reader/grants/" + info.GrantID + "/videos/show/"
	}
	first := study(reader)
	const position = `{"version":0,"ms":89000,"op":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	const note = `{"version":0,"items":[{"id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","tab":0,"ms":8000,"name":"Personal"}]}`
	call(reader, "POST", first+"position", `{"ms":-1}`, 400)
	call(reader, "POST", first+"annotations", `{"items":null,"version":0}`, 400)
	call(reader, "POST", first+"position", position, 200)
	call(reader, "POST", first+"position", position, 409)
	call(reader, "POST", first+"annotations", note, 200)
	call(reader, "POST", first+"annotations", note, 409)
	if strings.Contains(call(reader, "GET", first+"annotations?since=1", "", 200), "items") {
		t.Fatal("unchanged private notes returned")
	}
	if !strings.Contains(call(owner, "GET", "/videos/show/position", "", 200), "12345") || strings.Contains(call(owner, "GET", "/videos/show/annotations", "", 200), "Personal") {
		t.Fatal("owner state modified")
	}
	for _, id := range []string{"private", "gone", "pending"} {
		call(reader, "POST", strings.Replace(first, "show", id, 1)+"position", position, 404)
	}
	var secondInvite struct{ Token string }
	if err := json.Unmarshal([]byte(call(owner, "POST", "/invitations", strings.Replace(create, reader, other, 1), 200)), &secondInvite); err != nil {
		t.Fatal(err)
	}
	call(other, "POST", "/reader/accept", `{"token":"`+secondInvite.Token+`"}`, 200)
	second := study(other)
	if first == second || strings.Contains(call(other, "GET", second+"annotations", "", 200), "Personal") || strings.Contains(call(other, "GET", second+"position", "", 200), "89000") {
		t.Fatal("data crossed reader boundary")
	}
	call(other, "POST", first+"annotations", note, 404)
	call(other, "POST", second+"position", strings.Replace(position, "89000", "1000", 1), 200)
	call(reader, "GET", second+"annotations", "", 404)
	exec("UPDATE library_videos SET chat_id='other' WHERE id='show'")
	call(reader, "POST", first+"position", position, 404)
	call(reader, "GET", play+"show/play", "", 404)
	exec("UPDATE library_videos SET chat_id='shared' WHERE id='show'")
	call(owner, "POST", revoke, "", 200)
	call(reader, "GET", chat, "", 404)
	call(reader, "GET", play+"show/play", "", 404)
	call(reader, "GET", first+"annotations", "", 404)
	call(reader, "POST", first+"position", position, 404)
	_, token = invite()
	call(reader, "POST", "/reader/accept", token, 200)
	again := study(reader)
	call(reader, "POST", first+"position", position, 404)
	if !strings.Contains(call(reader, "GET", again+"position", "", 200), "89000") || !strings.Contains(call(reader, "GET", again+"annotations", "", 200), "Personal") {
		t.Fatal("history did not follow reader")
	}
	exec("DELETE FROM library_chats WHERE id='shared'")
	if call(owner, "GET", "/invitations", "", 200) != "[]" {
		t.Fatal("orphaned grant")
	}
}
