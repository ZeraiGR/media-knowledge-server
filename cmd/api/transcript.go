package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

const transcriptSchema = `ALTER TABLE library_videos
 ADD COLUMN IF NOT EXISTS transcript_version bigint NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS transcript jsonb NOT NULL DEFAULT '[]';`

const maxTranscriptBytes = 1 << 20

type transcriptCue struct {
	MS   *int64 `json:"ms"`
	Name string `json:"name"`
}

func validTranscript(items []transcriptCue) bool {
	for _, cue := range items {
		if cue.MS == nil || *cue.MS < 0 || *cue.MS > maxTimeMS || strings.TrimSpace(cue.Name) == "" || strings.ContainsRune(cue.Name, 0) {
			return false
		}
	}
	return len(items) > 0
}

// Unlike legacy playback routes, a transcript always requires a bound owner.
// A stale writer receives the current snapshot and cannot silently replace it.
func (l *library) transcript(w http.ResponseWriter, r *http.Request) {
	if l.accountID == "" || r.Header.Get("X-Media-Knowledge-Account") != l.accountID {
		http.Error(w, "account required", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	var version int64
	if r.Method == http.MethodPost {
		var in struct {
			Version *int64          `json:"version"`
			Items   []transcriptCue `json:"items"`
		}
		if !decodeStudy(r, &in) || in.Version == nil || *in.Version < 0 || !validTranscript(in.Items) {
			http.Error(w, "invalid transcript", http.StatusBadRequest)
			return
		}
		err := l.pool.QueryRow(ctx, `UPDATE library_videos SET transcript=$4, transcript_version=transcript_version+1`+ownedVideo+
			` AND transcript_version=$3 RETURNING transcript_version`, l.owner, id, *in.Version, in.Items).Scan(&version)
		if err == nil {
			respond(w, map[string]int64{"version": version})
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			unavailable(w)
			return
		}
	}
	var items json.RawMessage
	err := l.pool.QueryRow(ctx, `SELECT transcript_version,transcript FROM library_videos`+ownedVideo, l.owner, id).Scan(&version, &items)
	if studyResponse(w, r, err) {
		respond(w, map[string]any{"version": version, "items": items})
	}
}
