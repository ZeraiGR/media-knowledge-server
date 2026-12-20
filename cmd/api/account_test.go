package main

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAccountDisplayName(t *testing.T) {
	l := &library{accountID: "owner-id"}
	for _, tc := range []struct {
		values []string
		want   string
	}{
		{nil, ""},
		{[]string{mime.QEncoding.Encode("utf-8", "Ирина Тест")}, "Ирина Тест"},
		{[]string{"  Alex  "}, "Alex"},
		{[]string{"owner@example.org"}, ""},
		{[]string{"Вы"}, ""},
		{[]string{"one", "two"}, ""},
		{[]string{"=?utf-8?q?name=0Avalue?="}, ""},
		{[]string{strings.Repeat("x", 81)}, ""},
	} {
		req := httptest.NewRequest("GET", "/v1/workspace", nil)
		req.Header.Set("Tailscale-User-Login", "owner@example.org")
		for _, value := range tc.values {
			req.Header.Add("Tailscale-User-Name", value)
		}
		if got := l.currentAccount(req); got.DisplayName != tc.want || got.ID != l.accountID || got.Role != "owner" || got.Login != "owner@example.org" {
			t.Errorf("unexpected account %+v", got)
		}
	}
}

func testAccount(t *testing.T, db *pgxpool.Pool, l *library, path string, call func(string, string, string, int) string) {
	t.Helper()
	var info struct {
		Account  account
		Revision int64
		Settings struct{ Profile string }
	}
	read := func() {
		s := call("GET", "/workspace", "", 200)
		if err := json.Unmarshal([]byte(s), &info); err != nil || len(info.Account.ID) != 36 || info.Account.ID != l.accountID || info.Account.Login != "owner@example.org" || info.Account.Role != "owner" || info.Settings.Profile != "Имя" || strings.Contains(s, testOwner) {
			t.Fatal("owner or profile mismatch", err)
		}
	}
	read()
	call("POST", "/workspace", fmt.Sprintf(`{"revision":%d,"settings":{"profile":"Вы"}}`, info.Revision), 200)
	read()
	// Re-opening an existing library must not change its ID or user data.
	before := map[string]string{}
	for _, url := range []string{"/workspace", "/plan", "", path + "/position", path + "/annotations"} {
		before[url] = call("GET", url, "", 200)
	}
	next, err := openLibrary(t.Context(), db)
	if err != nil || next.accountID != l.accountID {
		t.Fatal("unstable account", err)
	}
	handler := routes(db.Ping, next)
	for url, want := range before {
		if url != "/workspace" && url != "/plan" {
			url = "/videos" + url
		}
		r := httptest.NewRequest("GET", "/v1"+url, nil)
		r.Header.Set("Tailscale-User-Login", "owner@example.org")
		r.Header.Set("X-Media-Knowledge", "1")
		r.Header.Set("X-Media-Knowledge-Account", l.accountID)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
			t.Fatalf("restart changed %s", url)
		}
	}
	for _, tc := range []struct{ login, id string }{{"other@example.org", l.accountID}, {"owner@example.org", "another-account"}, {"", ""}} {
		r := httptest.NewRequest("GET", "/v1/workspace", nil)
		r.Header.Set("X-Media-Knowledge", "1")
		r.Header.Set("Tailscale-User-Login", tc.login)
		r.Header.Set("X-Media-Knowledge-Account", tc.id)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), l.accountID) {
			t.Fatal("account boundary")
		}
	}
}
