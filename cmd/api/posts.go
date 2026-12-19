package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const maxPostBytes = 64 << 10

type post struct {
	ID     string `json:"id"`
	ChatID string `json:"chatId"`
	Title  string `json:"title"`
	Body   string `json:"body"`
}

func (l *library) writePost(w http.ResponseWriter, row pgx.Row) {
	var p post
	err := row.Scan(&p.ID, &p.ChatID, &p.Title, &p.Body)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "not found", 404)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, p)
}

func (l *library) getPost(w http.ResponseWriter, r *http.Request) {
	l.writePost(w, l.pool.QueryRow(r.Context(), `SELECT id,chat_id,title,body FROM library_posts WHERE owner_hash=$1 AND id=$2`, l.owner, r.PathValue("id")))
}

func (l *library) savePost(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ChatID string `json:"chatId"`
		Title  string `json:"title"`
		Body   string `json:"body"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPostBytes))
	dec.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "expected post", 400)
		return
	}
	title := strings.TrimSpace(in.Title)
	if title == "" || utf8.RuneCountInString(title) > 180 || strings.IndexFunc(title, unicode.IsControl) >= 0 || strings.TrimSpace(in.Body) == "" || strings.ContainsRune(in.Body, 0) {
		http.Error(w, "invalid post", 400)
		return
	}
	if id := r.PathValue("id"); id != "" {
		l.writePost(w, l.pool.QueryRow(r.Context(), `UPDATE library_posts SET title=$3,body=$4
 WHERE owner_hash=$1 AND id=$2 RETURNING id,chat_id,title,body`, l.owner, id, title, in.Body))
		return
	}
	var random [16]byte
	rand.Read(random[:])
	l.writePost(w, l.pool.QueryRow(r.Context(), `INSERT INTO library_posts (owner_hash,id,chat_id,title,body)
 SELECT owner_hash,$2,id,$4,$5 FROM library_chats WHERE owner_hash=$1 AND id=$3 FOR KEY SHARE
 RETURNING id,chat_id,title,body`, l.owner, hex.EncodeToString(random[:]), in.ChatID, title, in.Body))
}
