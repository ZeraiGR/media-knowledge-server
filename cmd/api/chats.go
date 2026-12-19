package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

type chat struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Folder string `json:"folder"`
}

func (l *library) chats(w http.ResponseWriter, r *http.Request) {
	rows, err := l.pool.Query(r.Context(), "SELECT id,title,folder FROM library_chats WHERE owner_hash=$1 ORDER BY created_at,id", l.owner)
	if err != nil {
		unavailable(w)
		return
	}
	chats, err := pgx.CollectRows(rows, pgx.RowToStructByPos[chat])
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, chats)
}

func (l *library) saveChat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title  string `json:"title"`
		Folder string `json:"folder"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "expected chat metadata", 400)
		return
	}
	c := chat{r.PathValue("id"), strings.TrimSpace(in.Title), strings.TrimSpace(in.Folder)}
	for _, value := range []string{c.Title, c.Folder} {
		if value == "" || utf8.RuneCountInString(value) > 80 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			http.Error(w, "invalid chat metadata", 400)
			return
		}
	}
	if c.ID == "" {
		var random [16]byte
		rand.Read(random[:])
		c.ID = hex.EncodeToString(random[:])
		if _, err := l.pool.Exec(r.Context(), "INSERT INTO library_chats(owner_hash,id,title,folder) VALUES($1,$2,$3,$4)", l.owner, c.ID, c.Title, c.Folder); err != nil {
			unavailable(w)
			return
		}
	} else {
		res, err := l.pool.Exec(r.Context(), "UPDATE library_chats SET title=$3,folder=$4 WHERE owner_hash=$1 AND id=$2", l.owner, c.ID, c.Title, c.Folder)
		if err != nil {
			unavailable(w)
			return
		}
		if res.RowsAffected() == 0 {
			http.NotFound(w, r)
			return
		}
	}
	respond(w, c)
}

// Folder names live on chats. Move all of them or none if the count changed
// while the owner was confirming the transfer on another device.
func (l *library) moveFolder(w http.ResponseWriter, r *http.Request) {
	var in struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Count int64  `json:"count"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF ||
		in.Count <= 0 || in.From == in.To {
		http.Error(w, "expected folder transfer", 400)
		return
	}
	for _, name := range []string{in.From, in.To} {
		if name == "" || name != strings.TrimSpace(name) || utf8.RuneCountInString(name) > 80 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			http.Error(w, "invalid folder", 400)
			return
		}
	}
	ctx := r.Context()
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback(ctx)
	res, err := tx.Exec(ctx, "UPDATE library_chats SET folder=$3 WHERE owner_hash=$1 AND folder=$2", l.owner, in.From, in.To)
	if err != nil {
		unavailable(w)
		return
	}
	if res.RowsAffected() != in.Count {
		http.Error(w, "folder changed", http.StatusConflict)
		return
	}
	if err = tx.Commit(ctx); err != nil {
		unavailable(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Removing a chat preserves confirmed and in-flight videos in the original library.
func (l *library) removeChat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "library" {
		http.Error(w, "default chat", 409)
		return
	}
	ctx := r.Context()
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback(ctx)
	res, err := tx.Exec(ctx, "DELETE FROM library_chats WHERE owner_hash=$1 AND id=$2", l.owner, id)
	if err != nil {
		unavailable(w)
		return
	}
	if res.RowsAffected() == 0 {
		http.NotFound(w, r)
		return
	}
	if _, err = tx.Exec(ctx, "UPDATE library_posts SET chat_id='library' WHERE owner_hash=$1 AND chat_id=$2", l.owner, id); err != nil {
		unavailable(w)
		return
	}
	if _, err = tx.Exec(ctx, "UPDATE library_videos SET chat_id='library' WHERE owner_hash=$1 AND chat_id=$2 AND removed_at IS NULL", l.owner, id); err != nil || tx.Commit(ctx) != nil {
		unavailable(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
