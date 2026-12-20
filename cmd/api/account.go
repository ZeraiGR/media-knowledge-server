package main

import (
	"mime"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keep the external identity out of the public ID. Existing workspace and
// media rows stay keyed by owner_hash, including for older API versions.
const accountSchema = `CREATE TABLE IF NOT EXISTS library_accounts (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 owner_hash text NOT NULL UNIQUE
);`

type account struct {
	ID          string `json:"id"`
	Role        string `json:"role"`
	Login       string `json:"login"`
	DisplayName string `json:"displayName,omitempty"`
	Invitations bool   `json:"invitations,omitempty"`
}

// Only called after ServeHTTP has verified the exact login. The display name
// provided by Serve is a fallback for an empty profile, never an access check.
func (l *library) currentAccount(r *http.Request) account {
	a := account{ID: l.accountID, Invitations: l.reader != nil, Role: "owner", Login: r.Header.Get("Tailscale-User-Login")}
	if values := r.Header.Values("Tailscale-User-Name"); len(values) == 1 {
		name, err := new(mime.WordDecoder).DecodeHeader(values[0])
		name = strings.TrimSpace(name)
		if err == nil && utf8.ValidString(name) && utf8.RuneCountInString(name) <= 80 &&
			strings.IndexFunc(name, unicode.IsControl) < 0 && name != "Вы" && name != a.Login && !strings.HasPrefix(name, "=?") {
			a.DisplayName = name
		}
	}
	return a
}
