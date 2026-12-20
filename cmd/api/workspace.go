package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const workspaceSchema = `
CREATE TABLE IF NOT EXISTS library_workspace (
 owner_hash text PRIMARY KEY, revision bigint NOT NULL DEFAULT 0,
 settings jsonb NOT NULL DEFAULT '{}', images jsonb NOT NULL DEFAULT '{}'
);`

var workspaceID = regexp.MustCompile("^[0-9a-f]{32}$")

func validSettings(fields map[string]json.RawMessage) bool {
	validName := func(s string) bool {
		return s != "" && strings.TrimSpace(s) == s && utf8.RuneCountInString(s) <= 80 && strings.IndexFunc(s, unicode.IsControl) < 0
	}
	for key, data := range fields {
		if key == "profile" {
			var name string
			if json.Unmarshal(data, &name) != nil || !validName(name) {
				return false
			}
			continue
		}
		var list []string
		if json.Unmarshal(data, &list) != nil || list == nil {
			return false
		}
		seen := map[string]bool{}
		visible := false
		for _, s := range list {
			switch key {
			case "folders":
				if !validName(s) {
					return false
				}
			case "chatPins", "chatOrder":
				if !workspaceID.MatchString(s) {
					return false
				}
			case "record.tabs.v1":
				visible = visible || !strings.HasPrefix(s, "!")
				s = strings.TrimPrefix(s, "!")
				if len(s) != 1 || s < "0" || s > "3" {
					return false
				}
			}
			if seen[s] {
				return false
			}
			seen[s] = true
		}
		switch key {
		case "folders", "chatPins", "chatOrder":
		case "record.tabs.v1":
			if len(list) != 4 || !visible {
				return false
			}
		default:
			return false
		}
	}
	return len(fields) > 0
}

func (l *library) workspace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == "POST" {
		var in struct {
			Revision *int64                     `json:"revision"`
			Settings map[string]json.RawMessage `json:"settings"`
		}
		if !decodeStudy(r, &in) || in.Revision == nil || *in.Revision < 0 || !validSettings(in.Settings) {
			http.Error(w, "invalid workspace", 400)
			return
		}
		// A legacy client can submit its feed label when saving just a photo.
		// Never let that overwrite a real name, even in a mixed settings patch.
		if raw, ok := in.Settings["profile"]; ok {
			var name string
			if json.Unmarshal(raw, &name) == nil && name == "Вы" {
				delete(in.Settings, "profile")
			}
		}
		var rev int64
		err := l.pool.QueryRow(ctx, `UPDATE library_workspace SET settings=settings || $3::jsonb,revision=revision+1
   WHERE owner_hash=$1 AND revision=$2 RETURNING revision`, l.owner, *in.Revision, in.Settings).Scan(&rev)
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "workspace changed", 409)
			return
		}
		if err != nil {
			unavailable(w)
			return
		}
		respond(w, map[string]int64{"revision": rev})
		return
	}
	var rev int64
	var fields, images json.RawMessage
	since := r.URL.Query().Get("since")
	err := l.pool.QueryRow(ctx, `SELECT revision,CASE WHEN revision::text<>$2 THEN settings END,
 CASE WHEN revision::text<>$2 THEN images END FROM library_workspace WHERE owner_hash=$1`, l.owner, since).Scan(&rev, &fields, &images)
	if err != nil {
		unavailable(w)
		return
	}
	if since == strconv.FormatInt(rev, 10) {
		respond(w, map[string]int64{"revision": rev})
		return
	}
	respond(w, map[string]any{"revision": rev, "settings": fields, "images": images, "account": l.currentAccount(r)})
}

// Each image has a fixed owner-scoped key. Only the confirmed S3 version
// may be read, even if a different device has an unfinished PUT.
func (l *library) workspaceImage(w http.ResponseWriter, r *http.Request) {
	ctx, slot := r.Context(), r.PathValue("slot")
	kind, id, _ := strings.Cut(slot, "-")
	query := "SELECT COALESCE(images->>$2,'') FROM library_workspace WHERE owner_hash=$1"
	suffix, content := ".png", "image/png"
	switch {
	case slot == "profile":
	case kind == "chat" && workspaceID.MatchString(id):
		query += ` AND EXISTS(SELECT FROM library_chats WHERE owner_hash=$1 AND id=substr($2,6))`
	case kind == "cover" && workspaceID.MatchString(id):
		suffix, content = ".jpg", "image/jpeg"
		query += ` AND EXISTS(SELECT FROM library_videos WHERE owner_hash=$1 AND id=substr($2,7)
   AND format='mp4' AND ready_at IS NOT NULL AND removed_at IS NULL)`
	default:
		http.NotFound(w, r)
		return
	}
	var current string
	err := l.pool.QueryRow(ctx, query, l.owner, slot).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	path := "videos/workspace/" + l.owner + "/" + slot + suffix
	if r.Method != "POST" {
		if current == "" || current == "removed" {
			http.NotFound(w, r)
			return
		}
		link, err := l.signPath(ctx, "GET", path, 0, content, url.Values{"versionId": {current}})
		if err != nil {
			unavailable(w)
			return
		}
		respond(w, map[string]string{"url": link, "version": current})
		return
	}
	var in struct {
		Previous string `json:"previous"`
		Version  string `json:"version"`
		Bytes    int64  `json:"bytes"`
	}
	if !decodeStudy(r, &in) || in.Bytes < 0 || in.Bytes > 1<<20 || len(in.Version) > 1024 || in.Version == "null" ||
		(in.Version == "removed" && slot != "profile") || (in.Bytes == 0) != (in.Version == "removed") {
		http.Error(w, "invalid image", 400)
		return
	}
	if in.Previous != current || (kind == "cover" && current != "") {
		http.Error(w, "image changed", 409)
		return
	}
	if in.Version == "" {
		link, err := l.signPath(ctx, "PUT", path, in.Bytes, content, url.Values{})
		if err != nil {
			unavailable(w)
			return
		}
		respond(w, map[string]string{"url": link})
		return
	}
	if in.Version != "removed" {
		link, err := l.signPath(ctx, "HEAD", path, 0, content, url.Values{"versionId": {in.Version}})
		if err != nil {
			unavailable(w)
			return
		}
		req, err := http.NewRequestWithContext(ctx, "HEAD", link, nil)
		if err != nil {
			unavailable(w)
			return
		}
		client := http.Client{Timeout: 7 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err != nil {
			unavailable(w)
			return
		}
		defer res.Body.Close()
		if res.StatusCode != 200 || res.ContentLength != in.Bytes || res.Header.Get("Content-Type") != content || res.Header.Get("X-Amz-Version-Id") != in.Version {
			http.Error(w, "upload not confirmed", 409)
			return
		}
	}
	result, err := l.pool.Exec(ctx, `UPDATE library_workspace SET images=images || jsonb_build_object($2::text,$3::text),revision=revision+1
 WHERE owner_hash=$1 AND COALESCE(images->>$2,'')=$4`, l.owner, slot, in.Version, current)
	if err != nil {
		unavailable(w)
		return
	}
	if result.RowsAffected() == 0 {
		http.Error(w, "image changed", 409)
		return
	}
	respond(w, map[string]string{"version": in.Version})
}
