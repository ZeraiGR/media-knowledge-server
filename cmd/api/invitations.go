package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A pending invitation becomes the grant. Deleting the chat cancels both.
const invitationSchema = `CREATE TABLE IF NOT EXISTS library_invitations (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 owner_hash text NOT NULL,
 chat_id text NOT NULL CHECK (chat_id <> 'library'),
 recipient text NOT NULL,
 token_hash bytea UNIQUE,
 expires_at timestamptz NOT NULL DEFAULT now() + interval '24 hours',
 accepted_at timestamptz,
 CHECK ((accepted_at IS NULL) = (token_hash IS NOT NULL)),
 UNIQUE (owner_hash,recipient,chat_id),
 FOREIGN KEY (owner_hash,chat_id) REFERENCES library_chats(owner_hash,id) ON DELETE CASCADE
);`

func (l *library) registerInvitations() {
	l.mux.HandleFunc("GET /v1/invitations", l.listInvitations)
	l.mux.HandleFunc("POST /v1/invitations", l.invite)
	l.mux.HandleFunc("POST /v1/invitations/{id}/revoke", l.revoke)
	l.reader = http.NewServeMux()
	l.reader.HandleFunc("POST /v1/reader/preview", l.redeem)
	l.reader.HandleFunc("POST /v1/reader/accept", l.redeem)
	l.reader.HandleFunc("GET /v1/reader/chats", l.sharedChats)
	l.reader.HandleFunc("GET /v1/reader/chats/{chat}", l.sharedMaterials)
	l.reader.HandleFunc("GET /v1/reader/chats/{chat}/videos/{id}/play", l.sharedPlay)
	for _, method := range []string{"GET", "POST"} {
		l.reader.HandleFunc(method+" /v1/reader/grants/{grant}/videos/{id}/position", l.readerStudy)
		l.reader.HandleFunc(method+" /v1/reader/grants/{grant}/videos/{id}/annotations", l.readerStudy)
	}
}

func validRecipient(login string) bool {
	a, err := mail.ParseAddress(login)
	return err == nil && a.Address == login && len(login) <= 254 && !strings.ContainsAny(login, ",; <>\t\r\n")
}

// Only Serve's single, verified login can select a reader. Never dispatch
// reader requests through the owner's mux, including on escaped URL paths.
func (l *library) serveReader(w http.ResponseWriter, r *http.Request) {
	login := r.Header.Values("Tailscale-User-Login")
	if len(login) != 1 || !validRecipient(login[0]) || r.Header.Get("X-Media-Knowledge") != "1" ||
		len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("X-Media-Knowledge-Account")) != 0 {
		http.Error(w, "forbidden", 403)
		return
	}
	limit := int64(2048)
	if strings.HasPrefix(r.URL.Path, "/v1/reader/grants/") && strings.HasSuffix(r.URL.Path, "/annotations") {
		limit = maxAnnotationBytes
	}
	if r.ContentLength < 0 || r.ContentLength > limit || r.Method != http.MethodPost && r.ContentLength != 0 {
		http.Error(w, "metadata only", 413)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	l.reader.ServeHTTP(w, r.WithContext(ctx))
}

func invitationBody(r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil && dec.Decode(new(any)) == io.EOF
}

func (l *library) invite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChatID string `json:"chatId"`
		Login  string `json:"login"`
	}
	if !invitationBody(r, &req) || !validRecipient(req.Login) || strings.EqualFold(req.Login, r.Header.Get("Tailscale-User-Login")) || req.ChatID == "library" || req.ChatID == "" {
		http.Error(w, "invalid invitation", 400)
		return
	}
	var secret [32]byte
	rand.Read(secret[:])
	digest := sha256.Sum256(secret[:])
	var id string
	var expires time.Time
	// Only an expired unaccepted invitation can be replaced. Rotate its ID
	// so that a stale revoke command cannot affect the replacement.
	err := l.pool.QueryRow(r.Context(), `INSERT INTO library_invitations(owner_hash,chat_id,recipient,token_hash)
 SELECT owner_hash,id,$3,$4 FROM library_chats WHERE owner_hash=$1 AND id=$2
 ON CONFLICT(owner_hash,recipient,chat_id) DO UPDATE SET
 id=excluded.id,token_hash=excluded.token_hash,expires_at=excluded.expires_at
 WHERE library_invitations.accepted_at IS NULL AND library_invitations.expires_at<=now()
 RETURNING id::text,expires_at`, l.owner, req.ChatID, req.Login, digest[:]).Scan(&id, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "invitation unavailable", 409)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, map[string]any{"id": id, "token": hex.EncodeToString(secret[:]), "expiresAt": expires})
}

func (l *library) revoke(w http.ResponseWriter, r *http.Request) {
	result, err := l.pool.Exec(r.Context(), `DELETE FROM library_invitations WHERE owner_hash=$1 AND id::text=$2`, l.owner, r.PathValue("id"))
	if err != nil {
		unavailable(w)
		return
	}
	if result.RowsAffected() == 0 {
		http.NotFound(w, r)
		return
	}
	respond(w, map[string]bool{"revoked": true})
}

func (l *library) redeem(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !invitationBody(r, &req) {
		http.Error(w, "invalid invitation", 400)
		return
	}
	raw, err := hex.DecodeString(req.Token)
	if err != nil || len(raw) != 32 {
		http.NotFound(w, r)
		return
	}
	digest := sha256.Sum256(raw)
	const condition = `i.owner_hash=$1 AND i.recipient=$2 AND i.token_hash=$3 AND i.accepted_at IS NULL
 AND i.expires_at>now() AND c.owner_hash=i.owner_hash AND c.id=i.chat_id`
	query := `SELECT c.id,c.title FROM library_invitations i,library_chats c WHERE ` + condition
	if r.Pattern == "POST /v1/reader/accept" {
		query = `UPDATE library_invitations i SET accepted_at=now(),token_hash=NULL FROM library_chats c WHERE ` + condition + ` RETURNING c.id,c.title`
	}
	var id, title string
	err = l.pool.QueryRow(r.Context(), query, l.owner, r.Header.Get("Tailscale-User-Login"), digest[:]).Scan(&id, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, map[string]string{"chatId": id, "title": title, "role": "reader"})
}

func (l *library) listInvitations(w http.ResponseWriter, r *http.Request) {
	l.invitationJSON(w, r, `SELECT COALESCE(json_agg(json_build_object(
 'id',id,'chatId',chat_id,'login',recipient,'active',accepted_at IS NOT NULL,
 'expiresAt',expires_at) ORDER BY expires_at DESC),'[]') FROM library_invitations
 WHERE owner_hash=$1 AND (accepted_at IS NOT NULL OR expires_at>now())`, l.owner)
}

const activeReader = ` FROM library_invitations i JOIN library_chats c
 ON c.owner_hash=i.owner_hash AND c.id=i.chat_id
 WHERE i.owner_hash=$1 AND i.recipient=$2 AND i.accepted_at IS NOT NULL`

func (l *library) sharedChats(w http.ResponseWriter, r *http.Request) {
	l.invitationJSON(w, r, `SELECT COALESCE(json_agg(json_build_object(
 'chatId',c.id,'title',c.title,'grantId',i.id) ORDER BY c.title,c.id),'[]')`+activeReader, l.owner, r.Header.Get("Tailscale-User-Login"))
}

func (l *library) sharedMaterials(w http.ResponseWriter, r *http.Request) {
	// Read the grant and the public subset of this chat in one snapshot.
	l.invitationJSON(w, r, `SELECT json_build_object('title',c.title,'grantId',i.id,
 'posts',COALESCE((SELECT json_agg(json_build_object(
 'id',p.id,'title',p.title,'body',p.body,'createdAt',p.created_at) ORDER BY p.created_at DESC)
 FROM library_posts p WHERE p.owner_hash=c.owner_hash AND p.chat_id=c.id),'[]'),
 'videos',COALESCE((SELECT json_agg(json_build_object(
 'id',v.id,'title',v.title,'description',v.description,'format',v.format,'createdAt',v.created_at) ORDER BY v.created_at DESC)
 FROM library_videos v WHERE v.owner_hash=c.owner_hash AND v.chat_id=c.id
 AND v.ready_at IS NOT NULL AND v.removed_at IS NULL),'[]'))`+activeReader+` AND c.id=$3`,
		l.owner, r.Header.Get("Tailscale-User-Login"), r.PathValue("chat"))
}

func (l *library) invitationJSON(w http.ResponseWriter, r *http.Request, query string, args ...any) {
	var data json.RawMessage
	err := l.pool.QueryRow(r.Context(), query, args...).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, data)
}

func (l *library) sharedPlay(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var version, format string
	err := l.pool.QueryRow(r.Context(), `SELECT v.object_version,v.format FROM library_videos v
 WHERE v.owner_hash=$1 AND v.chat_id=$3 AND v.id=$4 AND v.ready_at IS NOT NULL AND v.removed_at IS NULL
 AND EXISTS (SELECT 1`+activeReader+` AND c.id=$3)`, l.owner, r.Header.Get("Tailscale-User-Login"), r.PathValue("chat"), id).Scan(&version, &format)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	link, err := l.sign(r.Context(), "GET", id, 0, version, format)
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, map[string]string{"url": link})
}
