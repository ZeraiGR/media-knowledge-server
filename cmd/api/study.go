package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

const studySchema = `ALTER TABLE library_videos
 ADD COLUMN IF NOT EXISTS position_version bigint NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS position_ms bigint NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS position_op text NOT NULL DEFAULT '',
 ADD COLUMN IF NOT EXISTS annotations_version bigint NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS annotations jsonb NOT NULL DEFAULT '[]';`

const maxAnnotationBytes = 1 << 20
const maxTimeMS = 1<<53 - 1
const ownedVideo = " WHERE owner_hash=$1 AND id=$2 AND ready_at IS NOT NULL AND removed_at IS NULL"

var studyID = regexp.MustCompile("^[0-9a-f]{32}$")

type annotation struct {
	ID   string `json:"id"`
	Tab  *int   `json:"tab"`
	MS   *int64 `json:"ms"`
	End  *int64 `json:"end,omitempty"`
	Name string `json:"name"`
}

func validAnnotations(items []annotation) bool {
	if items == nil {
		return false
	}
	seen := make(map[string]bool, len(items))
	for _, a := range items {
		if !studyID.MatchString(a.ID) || seen[a.ID] || a.Tab == nil || *a.Tab < 0 || *a.Tab > 2 ||
			a.MS == nil || *a.MS < 0 || *a.MS > maxTimeMS || strings.TrimSpace(a.Name) == "" || strings.ContainsRune(a.Name, 0) {
			return false
		}
		if (*a.Tab == 2) != (a.End != nil) || a.End != nil && (*a.End <= *a.MS || *a.End > maxTimeMS) {
			return false
		}
		seen[a.ID] = true
	}
	return true
}

func decodeStudy(r *http.Request, dst any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}

// A failed compare-and-swap returns the latest snapshot. Never advance the
// revision of an unrelated field or accept a stale write on retry.
func (l *library) position(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version *int64 `json:"version"`
		MS      *int64 `json:"ms"`
		Op      string `json:"op"`
	}
	id := r.PathValue("id")
	ctx := r.Context()
	var ms, version int64
	var op string
	if r.Method == http.MethodPost {
		if !decodeStudy(r, &in) || in.Version == nil || *in.Version < 0 || in.MS == nil || *in.MS < 0 || *in.MS > maxTimeMS || !studyID.MatchString(in.Op) {
			http.Error(w, "invalid position", 400)
			return
		}
		err := l.pool.QueryRow(ctx, `UPDATE library_videos SET position_ms=$4,position_op=$5,position_version=position_version+1`+ownedVideo+
			" AND position_version=$3 RETURNING position_version", l.owner, id, *in.Version, *in.MS, in.Op).Scan(&version)
		if err == nil {
			respond(w, map[string]any{"version": version, "ms": *in.MS, "op": in.Op})
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			unavailable(w)
			return
		}
	}
	err := l.pool.QueryRow(ctx, "SELECT position_version,position_ms,position_op FROM library_videos"+ownedVideo, l.owner, id).Scan(&version, &ms, &op)
	if !studyResponse(w, r, err) {
		return
	}
	respond(w, map[string]any{"version": version, "ms": ms, "op": op})
}

func (l *library) annotations(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version *int64       `json:"version"`
		Items   []annotation `json:"items"`
	}
	id := r.PathValue("id")
	ctx := r.Context()
	var version int64
	var items json.RawMessage
	if r.Method == http.MethodPost {
		if !decodeStudy(r, &in) || in.Version == nil || *in.Version < 0 || !validAnnotations(in.Items) {
			http.Error(w, "invalid annotations", 400)
			return
		}
		err := l.pool.QueryRow(ctx, `WITH changed AS (UPDATE library_videos SET annotations=$4,annotations_version=annotations_version+1`+ownedVideo+
			` AND annotations_version=$3 RETURNING annotations_version),
 refreshed AS (UPDATE library_workspace SET plan_revision=plan_revision+1 WHERE owner_hash=$1 AND EXISTS(SELECT FROM changed))
 SELECT annotations_version FROM changed`, l.owner, id, *in.Version, in.Items).Scan(&version)
		if err == nil {
			respond(w, map[string]any{"version": version, "items": in.Items})
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			unavailable(w)
			return
		}
	}
	since := ""
	if r.Method == http.MethodGet {
		since = r.URL.Query().Get("since")
	}
	err := l.pool.QueryRow(ctx, `SELECT annotations_version,
      CASE WHEN annotations_version::text <> $3 THEN annotations END FROM library_videos`+ownedVideo, l.owner, id, since).Scan(&version, &items)
	if !studyResponse(w, r, err) {
		return
	}
	if items == nil {
		respond(w, map[string]any{"version": version})
		return
	}
	respond(w, map[string]any{"version": version, "items": items})
}

func studyResponse(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return false
	}
	if err != nil {
		unavailable(w)
		return false
	}
	if r.Method == http.MethodPost {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
	}
	return true
}
