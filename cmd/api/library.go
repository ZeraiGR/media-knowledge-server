package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const singleUploadBytes = 1 << 30
const maxVideoBytes int64 = 5 << 40 // Object Storage maximum
const schema = `CREATE TABLE IF NOT EXISTS library_videos (
 id text PRIMARY KEY, owner_hash text NOT NULL, title text NOT NULL,
 bytes bigint NOT NULL CONSTRAINT library_videos_positive_bytes CHECK (bytes > 0),
 created_at timestamptz NOT NULL DEFAULT now(),
 object_version text, ready_at timestamptz
);`

const chatSchema = `CREATE TABLE IF NOT EXISTS library_chats (
 owner_hash text NOT NULL, id text NOT NULL, title text NOT NULL, folder text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(owner_hash,id)
);
ALTER TABLE library_videos ADD COLUMN IF NOT EXISTS chat_id text NOT NULL DEFAULT 'library',
 ADD COLUMN IF NOT EXISTS description text NOT NULL DEFAULT '',
 ADD COLUMN IF NOT EXISTS format text NOT NULL DEFAULT 'mp4',
 ADD COLUMN IF NOT EXISTS removed_at timestamptz,
 ADD COLUMN IF NOT EXISTS multipart_id text;
DO $$ BEGIN
 IF EXISTS (SELECT FROM pg_constraint WHERE conrelid='library_videos'::regclass AND conname='library_videos_bytes_check') THEN
  ALTER TABLE library_videos DROP CONSTRAINT library_videos_bytes_check,
   ADD CONSTRAINT library_videos_positive_bytes CHECK (bytes > 0);
 END IF;
END $$;
CREATE TABLE IF NOT EXISTS library_posts (
 owner_hash text NOT NULL, id text PRIMARY KEY, chat_id text NOT NULL,
 title text NOT NULL, body text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);`

var mediaTypes = map[string]string{
	"mp4": "video/mp4", "mp3": "audio/mpeg", "m4a": "audio/mp4", "wav": "audio/wav",
}

type library struct {
	pool          *pgxpool.Pool
	owner, bucket string
	accountID     string
	creds         aws.Credentials
	mux           *http.ServeMux
	reader        *http.ServeMux
}

type video struct {
	ID                string `json:"id"`
	Title             string `json:"title"`
	Bytes             int64  `json:"bytes"`
	ChatID            string `json:"chatId"`
	Description       string `json:"description"`
	Format            string `json:"format"`
	TranscriptVersion int64  `json:"transcriptVersion,omitempty"`
}

func openLibrary(ctx context.Context, pool *pgxpool.Pool) (*library, error) {
	l := &library{pool: pool, owner: os.Getenv("MK_OWNER_SHA256"), bucket: os.Getenv("MK_BUCKET"),
		creds: aws.Credentials{AccessKeyID: os.Getenv("MK_ACCESS_KEY_ID"), SecretAccessKey: os.Getenv("MK_SECRET_ACCESS_KEY")}}
	if l.owner == "" && l.bucket == "" && !l.creds.HasKeys() {
		return nil, nil
	}
	if !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(l.owner) || !regexp.MustCompile("^[a-z0-9.-]{3,63}$").MatchString(l.bucket) || !l.creds.HasKeys() {
		return nil, errors.New("invalid library configuration")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, schema+chatSchema+studySchema+transcriptSchema+workspaceSchema+planSchema+accountSchema); err != nil {
		return nil, errors.New("cannot initialize video metadata")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO library_chats(owner_hash,id,title,folder)
 VALUES($1,'library','Медиатека','Обучение') ON CONFLICT DO NOTHING`, l.owner); err != nil {
		return nil, errors.New("cannot initialize library chat")
	}
	if _, err := pool.Exec(ctx, "INSERT INTO library_workspace(owner_hash) VALUES($1) ON CONFLICT DO NOTHING", l.owner); err != nil {
		return nil, errors.New("cannot initialize workspace")
	}
	if _, err := pool.Exec(ctx, "INSERT INTO library_accounts(owner_hash) VALUES($1) ON CONFLICT (owner_hash) DO NOTHING", l.owner); err != nil {
		return nil, errors.New("cannot initialize account")
	}
	if err := pool.QueryRow(ctx, "SELECT id::text FROM library_accounts WHERE owner_hash=$1", l.owner).Scan(&l.accountID); err != nil {
		return nil, errors.New("cannot read account")
	}
	l.mux = http.NewServeMux()
	if os.Getenv("MK_READER_ACCESS") == "1" {
		if _, err := pool.Exec(ctx, invitationSchema+readerStudySchema); err != nil {
			return nil, errors.New("cannot initialize invitations")
		}
		l.registerInvitations()
	}
	l.mux.HandleFunc("GET /v1/plan", l.plan)
	l.mux.HandleFunc("POST /v1/plan", l.plan)
	l.mux.HandleFunc("GET /v1/workspace", l.workspace)
	l.mux.HandleFunc("POST /v1/workspace", l.workspace)
	l.mux.HandleFunc("GET /v1/workspace/{slot}", l.workspaceImage)
	l.mux.HandleFunc("POST /v1/workspace/{slot}", l.workspaceImage)
	l.mux.HandleFunc("GET /v1/chats", l.chats)
	l.mux.HandleFunc("POST /v1/chats", l.saveChat)
	l.mux.HandleFunc("POST /v1/chats/{id}", l.saveChat)
	l.mux.HandleFunc("POST /v1/chats/move-folder", l.moveFolder)
	l.mux.HandleFunc("POST /v1/chats/{id}/remove", l.removeChat)
	l.mux.HandleFunc("POST /v1/chats/{id}/clear", l.clearChat)
	l.mux.HandleFunc("POST /v1/chats/{id}/materials/{kind}/{item}/remove", l.removeMaterial)
	l.mux.HandleFunc("POST /v1/posts", l.savePost)
	l.mux.HandleFunc("POST /v1/posts/{id}", l.savePost)
	l.mux.HandleFunc("GET /v1/posts/{id}", l.getPost)
	l.mux.HandleFunc("GET /v1/videos", l.list)
	l.mux.HandleFunc("POST /v1/videos", l.create)
	l.mux.HandleFunc("POST /v1/videos/{id}", l.editVideo)
	l.mux.HandleFunc("POST /v1/videos/{id}/parts/{number}", l.signPart)
	l.mux.HandleFunc("POST /v1/videos/{id}/abort", l.abortUpload)
	l.mux.HandleFunc("POST /v1/videos/{id}/complete", l.complete)
	l.mux.HandleFunc("GET /v1/videos/{id}/play", l.play)
	for _, method := range []string{"GET", "POST"} {
		l.mux.HandleFunc(method+" /v1/videos/{id}/position", l.position)
		l.mux.HandleFunc(method+" /v1/videos/{id}/annotations", l.annotations)
		l.mux.HandleFunc(method+" /v1/videos/{id}/transcript", l.transcript)
	}
	return l, nil
}

// Serve supplies the login on the private, loopback-only reverse proxy.
// Require a non-simple request from the app and reject browser origins.
func (l *library) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	login := r.Header.Values("Tailscale-User-Login")
	if len(login) != 1 || login[0] == "" || fmt.Sprintf("%x", sha256.Sum256([]byte(login[0]))) != l.owner || r.Header.Get("X-Media-Knowledge") != "1" || r.Header.Get("Origin") != "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if ids := r.Header.Values("X-Media-Knowledge-Account"); len(ids) > 0 && (len(ids) != 1 || ids[0] != l.accountID) {
		http.Error(w, "account changed", http.StatusForbidden)
		return
	}
	limit := int64(2048)
	if r.URL.Path == "/v1/workspace" || r.URL.Path == "/v1/plan" {
		limit = 1 << 20
	}
	if strings.HasPrefix(r.URL.Path, "/v1/videos/") && strings.HasSuffix(r.URL.Path, "/annotations") {
		limit = maxAnnotationBytes
	}
	if strings.HasPrefix(r.URL.Path, "/v1/videos/") && strings.HasSuffix(r.URL.Path, "/transcript") {
		limit = maxTranscriptBytes
	}
	if strings.HasPrefix(r.URL.Path, "/v1/chats/") && strings.HasSuffix(r.URL.Path, "/clear") {
		limit = maxClearBytes
	}
	if strings.HasPrefix(r.URL.Path, "/v1/videos/") && strings.HasSuffix(r.URL.Path, "/complete") {
		limit = maxManifestBytes
	}
	if r.URL.Path == "/v1/posts" || strings.HasPrefix(r.URL.Path, "/v1/posts/") {
		limit = maxPostBytes
	}
	if r.ContentLength < 0 || r.ContentLength > limit || r.Method != http.MethodPost && r.ContentLength != 0 {
		http.Error(w, "metadata only", http.StatusRequestEntityTooLarge)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	l.mux.ServeHTTP(w, r.WithContext(ctx))
}

func respond(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}
func unavailable(w http.ResponseWriter) {
	http.Error(w, "library unavailable", http.StatusServiceUnavailable)
}

func (l *library) list(w http.ResponseWriter, r *http.Request) {
	// Legacy clients only know how to play MP4. Return post excerpts in the
	// mixed feed and fetch full Markdown only when the user opens a post.
	query := `SELECT id,title,bytes,chat_id,description,format,transcript_version FROM library_videos
 WHERE owner_hash=$1 AND ready_at IS NOT NULL AND removed_at IS NULL AND format='mp4' ORDER BY ready_at DESC`
	if r.URL.Query().Get("materials") == "1" {
		query = `SELECT id,title,bytes,chat_id,description,format,transcript_version FROM (
 SELECT id,title,bytes,chat_id,description,format,transcript_version,ready_at FROM library_videos WHERE owner_hash=$1 AND ready_at IS NOT NULL AND removed_at IS NULL
 UNION ALL SELECT id,title,0,chat_id,left(body,360),'post',0,created_at FROM library_posts WHERE owner_hash=$1
 ) entries ORDER BY ready_at DESC,id`
	}
	rows, err := l.pool.Query(r.Context(), query, l.owner)
	if err != nil {
		unavailable(w)
		return
	}
	videos, err := pgx.CollectRows(rows, pgx.RowToStructByPos[video])
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, videos)
}

func (l *library) editVideo(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title       string  `json:"title"`
		Description *string `json:"description"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || in.Description == nil {
		http.Error(w, "expected title and description", http.StatusBadRequest)
		return
	}
	title, description := strings.TrimSpace(in.Title), strings.TrimSpace(*in.Description)
	if title == "" || utf8.RuneCountInString(title) > 180 || strings.IndexFunc(title, unicode.IsControl) >= 0 ||
		utf8.RuneCountInString(description) > 600 || strings.ContainsRune(description, 0) {
		http.Error(w, "invalid video metadata", http.StatusBadRequest)
		return
	}
	var v video
	err := l.pool.QueryRow(r.Context(), `UPDATE library_videos SET title=$3,description=$4
		WHERE owner_hash=$1 AND id=$2 AND ready_at IS NOT NULL AND removed_at IS NULL
		RETURNING id,title,bytes,chat_id,description,format`, l.owner, r.PathValue("id"), title, description).
		Scan(&v.ID, &v.Title, &v.Bytes, &v.ChatID, &v.Description, &v.Format)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
	} else if err != nil {
		unavailable(w)
	} else {
		respond(w, v)
	}
}

func (l *library) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title       string `json:"title"`
		Bytes       int64  `json:"bytes"`
		ChatID      string `json:"chatId"`
		Description string `json:"description"`
		Format      string `json:"format"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "expected video metadata", 400)
		return
	}
	if in.Format == "" {
		in.Format = "mp4"
	}
	if _, ok := mediaTypes[in.Format]; !ok {
		http.Error(w, "invalid media format", 400)
		return
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.ChatID == "" {
		in.ChatID = "library"
	}
	in.Description = strings.TrimSpace(in.Description)
	if strings.ContainsRune(in.Description, 0) || utf8.RuneCountInString(in.Description) > 600 {
		http.Error(w, "invalid description", 400)
		return
	}
	if in.Title == "" || utf8.RuneCountInString(in.Title) > 180 || strings.IndexFunc(in.Title, unicode.IsControl) >= 0 || in.Bytes < 1 || in.Bytes > maxVideoBytes {
		http.Error(w, "invalid title or size", 400)
		return
	}
	var random [16]byte
	rand.Read(random[:])
	id := hex.EncodeToString(random[:])
	result, err := l.pool.Exec(r.Context(), `INSERT INTO library_videos(id,owner_hash,title,bytes,chat_id,description,format)
	SELECT $1,owner_hash,$3,$4,id,$6,$7 FROM library_chats WHERE owner_hash=$2 AND id=$5 FOR KEY SHARE`, id, l.owner, in.Title, in.Bytes, in.ChatID, in.Description, in.Format)
	if err != nil {
		unavailable(w)
		return
	}
	if result.RowsAffected() == 0 {
		http.NotFound(w, r)
		return
	}
	if in.Bytes > singleUploadBytes {
		l.startUpload(w, r, id, in.Format, in.Bytes)
		return
	}
	link, err := l.sign(r.Context(), "PUT", id, in.Bytes, "", in.Format)
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, map[string]string{"id": id, "url": link})
}

func (l *library) complete(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	var size int64
	var ready bool
	var format, uploadID string
	err := l.pool.QueryRow(ctx, "SELECT bytes,ready_at IS NOT NULL,format,COALESCE(multipart_id,'') FROM library_videos WHERE id=$1 AND owner_hash=$2 AND removed_at IS NULL", id, l.owner).Scan(&size, &ready, &format, &uploadID)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	if ready {
		w.WriteHeader(204)
		return
	}
	if size > singleUploadBytes {
		if uploadID == "" {
			http.Error(w, "upload not active", 409)
			return
		}
		if !l.finishUpload(w, r, id, format, uploadID, size) {
			return
		}
	}
	link, err := l.sign(ctx, "HEAD", id, 0, "", format)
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
	version := res.Header.Get("X-Amz-Version-Id")
	if res.StatusCode != 200 || res.ContentLength != size || res.Header.Get("Content-Type") != mediaTypes[format] || version == "" || version == "null" {
		http.Error(w, "upload not confirmed", 409)
		return
	}
	_, err = l.pool.Exec(ctx, "UPDATE library_videos SET ready_at=now(),object_version=$3,multipart_id=NULL WHERE id=$1 AND owner_hash=$2 AND ready_at IS NULL", id, l.owner, version)
	if err != nil {
		unavailable(w)
		return
	}
	w.WriteHeader(204)
}

func (l *library) play(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var version, format string
	err := l.pool.QueryRow(r.Context(), "SELECT object_version,format FROM library_videos WHERE id=$1 AND owner_hash=$2 AND ready_at IS NOT NULL AND removed_at IS NULL", id, l.owner).Scan(&version, &format)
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

func (l *library) sign(ctx context.Context, method, id string, size int64, version, format string) (string, error) {
	query := url.Values{}
	if version != "" {
		query.Set("versionId", version)
	}
	return l.signObject(ctx, method, id, size, format, query)
}

func (l *library) signObject(ctx context.Context, method, id string, size int64, format string, query url.Values) (string, error) {
	contentType, ok := mediaTypes[format]
	if !ok {
		return "", errors.New("invalid media format")
	}
	return l.signPath(ctx, method, "videos/"+id+"."+format, size, contentType, query)
}

func (l *library) signPath(ctx context.Context, method, path string, size int64, contentType string, query url.Values) (string, error) {
	ttl := 900
	if method == "HEAD" {
		ttl = 60
	}
	query.Set("X-Amz-Expires", strconv.Itoa(ttl))
	req, err := http.NewRequestWithContext(ctx, method, "https://storage.yandexcloud.net/"+l.bucket+"/"+path+"?"+query.Encode(), nil)
	if err != nil {
		return "", err
	}
	if method == "PUT" {
		req.ContentLength = size
		req.Header.Set("Content-Type", contentType)
	}
	signed, _, err := v4.NewSigner().PresignHTTP(ctx, l.creds, req, "UNSIGNED-PAYLOAD", "s3", "ru-central1", time.Now())
	return signed, err
}
