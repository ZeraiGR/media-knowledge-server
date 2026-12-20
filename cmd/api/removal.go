package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
)

const maxClearBytes = 1 << 20

// Keep the object version and metadata for recovery, but never issue another
// playback URL for a removed recording. A pending upload is not a feed item.
const removeVideoSQL = `UPDATE library_videos SET removed_at=now()
 WHERE owner_hash=$1 AND chat_id=$2 AND ready_at IS NOT NULL AND removed_at IS NULL`
const removePostSQL = `DELETE FROM library_posts WHERE owner_hash=$1 AND chat_id=$2`

func (l *library) removeMaterial(w http.ResponseWriter, r *http.Request) {
	var statement string
	switch r.PathValue("kind") {
	case "posts":
		statement = removePostSQL
	case "videos":
		statement = removeVideoSQL
	default:
		http.NotFound(w, r)
		return
	}
	result, err := l.pool.Exec(r.Context(), `WITH changed AS (`+statement+` AND id=$3 RETURNING id)
 UPDATE library_workspace SET plan_revision=plan_revision+1 WHERE owner_hash=$1 AND EXISTS(SELECT FROM changed)`, l.owner, r.PathValue("id"), r.PathValue("item"))
	if err != nil {
		unavailable(w)
		return
	}
	if result.RowsAffected() != 1 {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (l *library) clearChat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Posts  []string `json:"posts"`
		Videos []string `json:"videos"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClearBytes))
	dec.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || len(in.Posts)+len(in.Videos) == 0 {
		http.Error(w, "expected chat contents", http.StatusBadRequest)
		return
	}
	ctx, id := r.Context(), r.PathValue("id")
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback(ctx)
	// Serialize with chat removal and inserts, which take FOR KEY SHARE.
	err = tx.QueryRow(ctx, "SELECT id FROM library_chats WHERE owner_hash=$1 AND id=$2 FOR UPDATE", l.owner, id).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	for _, step := range []struct {
		sql      string
		expected []string
	}{{removePostSQL, in.Posts}, {removeVideoSQL, in.Videos}} {
		rows, err := tx.Query(ctx, step.sql+" RETURNING id", l.owner, id)
		if err != nil {
			unavailable(w)
			return
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			unavailable(w)
			return
		}
		slices.Sort(ids)
		slices.Sort(step.expected)
		if !slices.Equal(ids, step.expected) {
			http.Error(w, "chat contents changed", http.StatusConflict)
			return
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE library_workspace SET plan_revision=plan_revision+1 WHERE owner_hash=$1", l.owner); err != nil {
		unavailable(w)
		return
	}
	if tx.Commit(ctx) != nil {
		unavailable(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
