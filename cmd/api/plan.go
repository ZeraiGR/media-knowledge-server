package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// The revision also covers changes to the fragment catalog and removals.
// The plan stores references only. Renaming a clip keeps its progress.
const planSchema = `ALTER TABLE library_workspace
 ADD COLUMN IF NOT EXISTS plan_revision bigint NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS plan jsonb NOT NULL DEFAULT '{"queue":[],"history":{}}';`

type lessonProgress struct {
	Completed int64 `json:"completed"`
	Reviewed  int64 `json:"reviewed,omitempty"`
}
type clipCollection struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Clips  []string `json:"clips"`
	Resume *string  `json:"resume,omitempty"`
}

// Review dates are absolute milliseconds. Interval 0 means a short relearning
// step. Ease is stored in hundredths to avoid rounding across platforms.
type scheduledReview struct {
	Answered int64 `json:"answered"`
	Due      int64 `json:"due"`
	Days     int   `json:"days"`
	Ease     int   `json:"ease"`
	Grade    int   `json:"grade"`
}

type learningPlan struct {
	Reviews     map[string]scheduledReview `json:"reviews"`
	Collections []clipCollection           `json:"collections"`
	Queue       []string                   `json:"queue"`
	History     map[string]lessonProgress  `json:"history"`
}

func validPlan(p learningPlan) bool {
	validID := func(s string) bool {
		parent, clip, fragment := strings.Cut(s, ":")
		return studyID.MatchString(parent) && (!fragment || studyID.MatchString(clip))
	}
	if p.Queue == nil || p.History == nil {
		return false
	}
	seen := map[string]bool{}
	for _, id := range p.Queue {
		if !validID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	collections := map[string]bool{}
	for _, c := range p.Collections {
		if !studyID.MatchString(c.ID) || collections[c.ID] || c.Clips == nil || strings.TrimSpace(c.Name) == "" || strings.ContainsRune(c.Name, 0) || len([]rune(c.Name)) > 120 {
			return false
		}
		collections[c.ID] = true
		items := map[string]bool{}
		for _, id := range c.Clips {
			if !strings.Contains(id, ":") || !validID(id) || items[id] {
				return false
			}
			items[id] = true
		}
		if c.Resume != nil && *c.Resume != "" && !items[*c.Resume] {
			return false
		}
	}
	const maxDate = 253402300799999
	for id, review := range p.Reviews {
		if !validID(id) || review.Answered <= 0 || review.Due <= review.Answered || review.Due > maxDate ||
			review.Days < 0 || review.Days > 3650 || review.Ease < 130 || review.Ease > 300 ||
			review.Grade < 0 || review.Grade > 5 {
			return false
		}
		if _, ok := p.History[id]; !ok {
			return false
		}
	}
	for id, h := range p.History {
		if !validID(id) || h.Completed <= 0 || h.Completed > maxDate || h.Reviewed > maxDate ||
			h.Reviewed != 0 && h.Reviewed < h.Completed {
			return false
		}
	}
	return true
}

func (l *library) plan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in struct {
		Revision *int64 `json:"revision"`
		learningPlan
	}
	writing := r.Method == http.MethodPost
	if writing && (!decodeStudy(r, &in) || in.Revision == nil || *in.Revision < 0 || !validPlan(in.learningPlan)) {
		http.Error(w, "invalid plan", 400)
		return
	}
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback(ctx)
	lock := " FOR SHARE"
	if writing {
		lock = " FOR UPDATE"
	}
	var revision int64
	var current learningPlan
	err = tx.QueryRow(ctx, `SELECT plan_revision,plan FROM library_workspace WHERE owner_hash=$1`+lock, l.owner).Scan(&revision, &current)
	if err != nil {
		unavailable(w)
		return
	}
	if !writing && r.URL.Query().Get("since") == strconv.FormatInt(revision, 10) {
		respond(w, map[string]int64{"revision": revision})
		return
	}
	// No note text, post bodies or private links in the catalog.
	rows, err := tx.Query(ctx, `SELECT id, jsonb_path_query_array(annotations,'$[*] ? (@.tab == 2)')
 FROM library_videos WHERE owner_hash=$1 AND ready_at IS NOT NULL AND removed_at IS NULL
 UNION ALL SELECT id,'[]'::jsonb FROM library_posts WHERE owner_hash=$1`, l.owner)
	if err != nil {
		unavailable(w)
		return
	}
	available := map[string]bool{}
	clips := map[string]annotation{}
	for rows.Next() {
		var id string
		var items []annotation
		if err := rows.Scan(&id, &items); err != nil {
			rows.Close()
			unavailable(w)
			return
		}
		available[id] = true
		for _, item := range items {
			key := id + ":" + item.ID
			available[key] = true
			clips[key] = item
		}
	}
	if rows.Err() != nil {
		unavailable(w)
		return
	}
	conflict := writing && *in.Revision != revision
	if writing && !conflict {
		// Pre-0.1.25 clients only send queue and history. Omission preserves collections.
		if in.Collections == nil {
			in.Collections = current.Collections
		}
		// 0.1.25–27 can reorder the list without knowing its current step.
		steps := map[string]*string{}
		for _, c := range current.Collections {
			steps[c.ID] = c.Resume
		}
		for i, c := range in.Collections {
			if prior := steps[c.ID]; c.Resume == nil && prior != nil && slices.Contains(c.Clips, *prior) {
				in.Collections[i].Resume = prior
			}
		}
		// Legacy clients omit reviews. A new client sends {} to opt out of all.
		if in.Reviews == nil {
			in.Reviews = current.Reviews
		}
		current = in.learningPlan
	}
	if current.Reviews == nil {
		current.Reviews = map[string]scheduledReview{}
	}
	if current.Collections == nil {
		current.Collections = []clipCollection{}
	}
	// Keep unavailable references so an owner can remove them explicitly.
	// Only the owner-filtered clips map supplies playable data.
	// Old clients may reconnect after a material or its fragment disappeared.
	queue := current.Queue[:0]
	for _, id := range current.Queue {
		if available[id] {
			queue = append(queue, id)
		}
	}
	current.Queue = queue
	for id := range current.History {
		if !available[id] {
			delete(current.History, id)
		}
	}
	for id := range current.Reviews {
		if _, ok := current.History[id]; !ok {
			delete(current.Reviews, id)
		}
	}
	if writing && !conflict {
		err = tx.QueryRow(ctx, `UPDATE library_workspace SET plan=$2,plan_revision=plan_revision+1
    WHERE owner_hash=$1 RETURNING plan_revision`, l.owner, current).Scan(&revision)
		if err != nil {
			unavailable(w)
			return
		}
	}
	if tx.Commit(ctx) != nil {
		unavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if conflict {
		w.WriteHeader(http.StatusConflict)
	}
	json.NewEncoder(w).Encode(map[string]any{"revision": revision, "queue": current.Queue, "history": current.History, "clips": clips, "collections": current.Collections, "reviews": current.Reviews})
}
