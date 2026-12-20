package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A grant authorizes a request, but personal progress belongs to the reader.
// Re-inviting the same login restores its history without reviving old requests.
const readerStudySchema = `CREATE TABLE IF NOT EXISTS library_reader_study (
 owner_hash text NOT NULL,
 reader_hash bytea NOT NULL,
 video_id text NOT NULL REFERENCES library_videos(id) ON DELETE CASCADE,
 position_ms bigint NOT NULL DEFAULT 0,
 position_version bigint NOT NULL DEFAULT 0,
 position_op text NOT NULL DEFAULT '',
 annotations jsonb NOT NULL DEFAULT '[]',
 annotations_version bigint NOT NULL DEFAULT 0,
 PRIMARY KEY(owner_hash,reader_hash,video_id)
);`

func (l *library) readerStudy(w http.ResponseWriter, r *http.Request) {
	notes := strings.HasSuffix(r.URL.Path, "/annotations")
	var pos struct {
		Version *int64 `json:"version"`
		MS      *int64 `json:"ms"`
		Op      string `json:"op"`
	}
	var edits struct {
		Version *int64       `json:"version"`
		Items   []annotation `json:"items"`
	}
	write := r.Method == http.MethodPost
	if write {
		valid := false
		if notes {
			valid = decodeStudy(r, &edits) && edits.Version != nil && *edits.Version >= 0 && validAnnotations(edits.Items)
		} else {
			valid = decodeStudy(r, &pos) && pos.Version != nil && *pos.Version >= 0 && pos.MS != nil && *pos.MS >= 0 && *pos.MS <= maxTimeMS && studyID.MatchString(pos.Op)
		}
		if !valid {
			http.Error(w, "invalid progress", 400)
			return
		}
	}

	ctx := r.Context()
	login := r.Header.Get("Tailscale-User-Login")
	reader := sha256.Sum256([]byte(login))
	id := r.PathValue("id")
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback(ctx)

	// Serialize with revocation and moves. A stale player cannot write after
	// changing Tailscale accounts even if both accounts can see this video.
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM library_invitations i JOIN library_videos v
 ON v.owner_hash=i.owner_hash AND v.chat_id=i.chat_id
 WHERE i.owner_hash=$1 AND i.recipient=$2 AND i.id::text=$3 AND i.accepted_at IS NOT NULL
 AND v.id=$4 AND v.ready_at IS NOT NULL AND v.removed_at IS NULL FOR SHARE OF i,v`,
		l.owner, login, r.PathValue("grant"), id).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}

	const scope = " WHERE owner_hash=$1 AND reader_hash=$2 AND video_id=$3"
	conflict := false
	if write {
		_, err = tx.Exec(ctx, `INSERT INTO library_reader_study(owner_hash,reader_hash,video_id)
 VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, l.owner, reader[:], id)
		if err != nil {
			unavailable(w)
			return
		}
		var revision int64
		if notes {
			err = tx.QueryRow(ctx, `UPDATE library_reader_study SET annotations=$4,annotations_version=annotations_version+1`+scope+
				" AND annotations_version=$5 RETURNING annotations_version", l.owner, reader[:], id, edits.Items, *edits.Version).Scan(&revision)
		} else {
			err = tx.QueryRow(ctx, `UPDATE library_reader_study SET position_ms=$4,position_op=$5,position_version=position_version+1`+scope+
				" AND position_version=$6 RETURNING position_version", l.owner, reader[:], id, *pos.MS, pos.Op, *pos.Version).Scan(&revision)
		}
		conflict = errors.Is(err, pgx.ErrNoRows)
		if err != nil && !conflict {
			unavailable(w)
			return
		}
	}

	var result map[string]any
	var version int64
	if notes {
		var rows json.RawMessage
		err = tx.QueryRow(ctx, "SELECT annotations_version,annotations FROM library_reader_study"+scope, l.owner, reader[:], id).Scan(&version, &rows)
		if errors.Is(err, pgx.ErrNoRows) {
			rows = json.RawMessage("[]")
			err = nil
		}
		result = map[string]any{"version": version}
		if write || r.URL.Query().Get("since") != strconv.FormatInt(version, 10) {
			result["items"] = rows
		}
	} else {
		var ms int64
		var op string
		err = tx.QueryRow(ctx, "SELECT position_version,position_ms,position_op FROM library_reader_study"+scope, l.owner, reader[:], id).Scan(&version, &ms, &op)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
		result = map[string]any{"version": version, "ms": ms, "op": op}
	}
	if err != nil || tx.Commit(ctx) != nil {
		unavailable(w)
		return
	}
	if conflict {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
	}
	respond(w, result)
}
