package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

var testOwner = fmt.Sprintf("%x", sha256.Sum256([]byte("owner@example.org")))

func TestLibraryBoundary(t *testing.T) {
	l := &library{owner: testOwner, mux: http.NewServeMux()}
	l.mux.HandleFunc("POST /v1/videos", l.create)
	h := routes(nil, l)
	for _, tc := range []struct {
		login, app, origin, body string
		want                     int
	}{
		{"", "1", "", "", 403},
		{"other", "1", "", "", 403},
		{"owner@example.org", "", "", "", 403},
		{"owner@example.org", "1", "https://unrelated.example", "", 403},
		{"owner@example.org", "1", "", strings.Repeat("x", 2049), 413},
		{"owner@example.org", "1", "", `{"title":"Test","bytes":5497558138881}`, 400},
		{"owner@example.org", "1", "", `{"title":"Test","bytes":1,"id":"override"}`, 400},
		{"owner@example.org", "1", "", `{"title":" ","bytes":1}`, 400},
	} {
		r := httptest.NewRequest("POST", "/v1/videos", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Media-Knowledge", tc.app)
		r.Header.Set("Tailscale-User-Login", tc.login)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("status %d, want %d", w.Code, tc.want)
		}
	}
}
func TestPresign(t *testing.T) {
	l := library{bucket: "example", creds: aws.Credentials{AccessKeyID: "example", SecretAccessKey: "test-secret"}}
	for _, method := range []string{"GET", "PUT"} {
		version := ""
		if method == "GET" {
			version = "version+1"
		}
		raw, err := l.sign(t.Context(), method, "abc", 123, version, "mp4")
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host != "storage.yandexcloud.net" || u.Path != "/example/videos/abc.mp4" || u.Query().Get("versionId") != version || u.Query().Get("X-Amz-Expires") != "900" || strings.Contains(raw, "test-secret") {
			t.Fatal("unexpected signed URL")
		}
		if method == "PUT" && u.Query().Get("X-Amz-SignedHeaders") != "content-length;content-type;host" {
			t.Fatal("upload must bind length and type")
		}
	}
}

type headTransport struct {
	size      int64
	manifest  completeMultipartUpload
	aborted   bool
	completed bool
}

func (s *headTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "storage.yandexcloud.net" {
		return nil, fmt.Errorf("unexpected host")
	}
	if r.Method != "HEAD" {
		if r.Header.Get("Authorization") == "" {
			return nil, fmt.Errorf("missing signature")
		}
		q := r.URL.Query()
		reply := func(status int, xml string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(xml))}, nil
		}
		if r.Method == "POST" && q.Has("uploads") && r.Header.Get("Content-Type") == "video/mp4" {
			return reply(200, "<InitiateMultipartUploadResult><UploadId>upload+1</UploadId></InitiateMultipartUploadResult>")
		}
		if q.Get("uploadId") != "upload+1" {
			return nil, fmt.Errorf("wrong upload")
		}
		if r.Method == "DELETE" {
			s.aborted = true
			return reply(204, "")
		}
		if s.completed {
			return reply(404, "<Error/>")
		}
		if err := xml.NewDecoder(r.Body).Decode(&s.manifest); err != nil {
			return nil, err
		}
		s.completed = true
		return reply(200, "<CompleteMultipartUploadResult/>")
	}
	h := http.Header{}
	h.Set("Content-Type", mediaTypes[strings.Split(r.URL.Path, ".")[1]])
	if strings.HasSuffix(r.URL.Path, ".png") {
		h.Set("Content-Type", "image/png")
	}
	if strings.HasSuffix(r.URL.Path, ".jpg") {
		h.Set("Content-Type", "image/jpeg")
	}
	h.Set("X-Amz-Version-Id", "v1")
	return &http.Response{StatusCode: 200, ContentLength: s.size, Header: h, Body: http.NoBody}, nil
}

func TestLibraryPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	t.Setenv("MK_OWNER_SHA256", testOwner)
	t.Setenv("MK_READER_ACCESS", "")
	t.Setenv("MK_BUCKET", "example")
	t.Setenv("MK_ACCESS_KEY_ID", "key")
	t.Setenv("MK_SECRET_ACCESS_KEY", "secret")
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacySchema := strings.Replace(schema, "CONSTRAINT library_videos_positive_bytes CHECK (bytes > 0)", "CHECK (bytes > 0 AND bytes <= 1073741824)", 1)
	if _, err := db.Exec(ctx, "CREATE TEMP TABLE library_videos "+strings.SplitN(legacySchema, "library_videos ", 2)[1]+
		strings.Replace(chatSchema+workspaceSchema+accountSchema, "CREATE TABLE", "CREATE TEMP TABLE", -1)); err != nil {
		t.Fatal(err)
	}
	l, err := openLibrary(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	h := routes(db.Ping, l)
	t.Run("reader access", func(t *testing.T) { testReaderAccess(t, db, h) })
	head := &headTransport{size: 7}
	old := http.DefaultTransport
	http.DefaultTransport = head
	defer func() { http.DefaultTransport = old }()
	call := func(method, path, body string, want int) string {
		t.Helper()
		if !strings.HasPrefix(path, "/chats") && !strings.HasPrefix(path, "/posts") && !strings.HasPrefix(path, "/workspace") && path != "/plan" && !strings.HasPrefix(path, "/plan?") {
			path = "/videos" + path
		}
		r := httptest.NewRequest(method, "/v1"+path, strings.NewReader(body))
		r.Header.Set("X-Media-Knowledge", "1")
		r.Header.Set("Tailscale-User-Login", "owner@example.org")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d want %d", w.Code, want)
		}
		data, _ := io.ReadAll(w.Result().Body)
		return strings.TrimSpace(string(data))
	}
	var res map[string]string
	if err := json.Unmarshal([]byte(call("POST", "", "{\"title\":\"Тест\",\"bytes\":12}", 200)), &res); err != nil {
		t.Fatal(err)
	}
	path := "/" + res["id"]
	if call("GET", "", "", 200) != "[]" {
		t.Fatal("pending video visible")
	}
	call("GET", path+"/play", "", 404)
	call("POST", path, `{"title":"Урок","description":""}`, 404)
	call("GET", path+"/position", "", 404)
	call("GET", path+"/annotations", "", 404)
	call("POST", path+"/complete", "", 409)
	head.size = 12
	call("POST", path+"/complete", "", 204)
	testStudy(t, path, call)
	testWorkspace(t, path, call)
	testPlan(t, path, call)
	testAccount(t, db, l, path, call)
	call("POST", path+"/complete", "", 204)
	if !strings.Contains(call("GET", "", "", 200), "Тест") || !strings.Contains(call("GET", path+"/play", "", 200), "versionId=v1") {
		t.Fatal("missing video or playback version")
	}
	if !strings.Contains(call("GET", "", "", 200), `"chatId":"library"`) {
		t.Fatal("missing default chat")
	}
	call("POST", path, `{"title":" ","description":""}`, 400)
	call("POST", path, `{"title":"Новый","description":"","bytes":9}`, 400)
	call("POST", path, `{"title":"Новый"}`, 400)
	call("POST", path, `{"title":"Новый","description":"`+strings.Repeat("x", 601)+`"}`, 400)
	var edited video
	if err := json.Unmarshal([]byte(call("POST", path, `{"title":" Урок ","description":" Часть 1 "}`, 200)), &edited); err != nil ||
		edited.Title != "Урок" || edited.Description != "Часть 1" || edited.Bytes != 12 || edited.ChatID != "library" || edited.ID != res["id"] ||
		!strings.Contains(call("GET", "", "", 200), "Часть 1") || !strings.Contains(call("GET", path+"/play", "", 200), "versionId=v1") {
		t.Fatal("edit changed the recording or failed to persist metadata")
	}
	call("POST", "/chats", `{"title":" ","folder":"Обучение"}`, 400)
	call("POST", "/chats/library/remove", "", 409)
	call("POST", "", `{"title":"Test","bytes":12,"chatId":"unknown"}`, 404)
	var room chat
	if err := json.Unmarshal([]byte(call("POST", "/chats", `{"title":"Курс","folder":"Работа"}`, 200)), &room); err != nil || room.ID == "" {
		t.Fatal("missing new chat")
	}
	call("POST", "/chats/"+room.ID, `{"title":"Уроки","folder":"Работа"}`, 200)
	if !strings.Contains(call("GET", "/chats", "", 200), "Уроки") {
		t.Fatal("chat missing")
	}
	if err := json.Unmarshal([]byte(call("POST", "", fmt.Sprintf(`{"title":"Видео","bytes":12,"description":"Описание","chatId":%q}`, room.ID), 200)), &res); err != nil {
		t.Fatal(err)
	}
	call("POST", "/"+res["id"]+"/complete", "", 204)
	got := call("GET", "", "", 200)
	if !strings.Contains(got, room.ID) || !strings.Contains(got, "Описание") {
		t.Fatal("video chat missing")
	}
	call("POST", "", "{\"format\":\"ogg\",\"title\":\"bad\",\"bytes\":12}", 400)
	for _, format := range []string{"mp3", "m4a", "wav"} {
		if err := json.Unmarshal([]byte(call("POST", "", fmt.Sprintf(`{"title":"Sound","bytes":12,"format":%q,"chatId":%q}`, format, room.ID), 200)), &res); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res["url"], "."+format+"?") {
			t.Fatal("incorrect audio upload URL")
		}
		audioPath := "/" + res["id"]
		call("POST", audioPath+"/complete", "", 204)
		if !strings.Contains(call("GET", audioPath+"/play", "", 200), "."+format+"?") {
			t.Fatal("incorrect audio playback URL")
		}
	}
	call("POST", "/posts", `{"chatId":"library","title":"post","body":" "}`, 400)
	call("POST", "/posts", `{"chatId":"none","title":"post","body":"hi"}`, 404)
	var saved post
	body := strings.Repeat("Markdown ", 410)
	if err := json.Unmarshal([]byte(call("POST", "/posts", fmt.Sprintf(`{"chatId":%q,"title":"article","body":%q}`, room.ID, body), 200)), &saved); err != nil || saved.Body != body || saved.ChatID != room.ID {
		t.Fatal("post not saved")
	}
	if legacy := call("GET", "", "", 200); strings.Contains(legacy, "article") || strings.Contains(legacy, "Sound") {
		t.Fatal("unexpected media for old client")
	}
	if feed := call("GET", "?materials=1", "", 200); !strings.Contains(feed, "article") || strings.Contains(feed, body) || strings.Count(feed, "Sound") != 3 {
		t.Fatal("mixed feed")
	}
	call("POST", "/posts/"+saved.ID, `{"title":"renamed","body":"**new**"}`, 200)
	const move = "/chats/move-folder"
	call("POST", move, `{"from":"Работа","to":"Работа","count":1}`, 400)
	call("POST", move, `{"from":"Работа","to":" ","count":1}`, 400)
	call("POST", move, `{"from":"Работа","to":"Личное"}`, 400)
	before := call("GET", "/chats", "", 200)
	call("POST", move, `{"from":"Работа","to":"Личное","count":2}`, 409)
	if call("GET", "/chats", "", 200) != before {
		t.Fatal("stale transfer changed a chat")
	}
	call("POST", move, `{"from":"Работа","to":"Обучение","count":1}`, 204)
	call("POST", move, `{"from":"Обучение","to":"Личное","count":2}`, 204)
	if got := call("GET", "/chats", "", 200); strings.Count(got, `"folder":"Личное"`) != 2 || !strings.Contains(got, "Уроки") {
		t.Fatal("transfer did not preserve both chats")
	}
	if !strings.Contains(call("GET", "/posts/"+saved.ID, "", 200), room.ID) || !strings.Contains(call("GET", "", "", 200), room.ID) {
		t.Fatal("transfer changed material associations")
	}
	call("POST", "/chats/"+room.ID+"/remove", "", 204)
	if post := call("GET", "/posts/"+saved.ID, "", 200); !strings.Contains(post, `"chatId":"library"`) || !strings.Contains(post, "**new**") {
		t.Fatal("missing post after removing chat")
	}
	got = call("GET", "", "", 200)
	if strings.Contains(got, room.ID) || !strings.Contains(got, "Описание") {
		t.Fatal("video not preserved")
	}

	// Removing a single entry must match both chat and owner, including after a move.
	call("POST", "/chats/"+room.ID+"/materials/posts/"+saved.ID+"/remove", "", 404)
	call("POST", "/chats/library/materials/posts/"+saved.ID+"/remove", "", 204)
	call("GET", "/posts/"+saved.ID, "", 404)
	call("POST", "/chats/library/materials/videos"+path+"/remove", "", 204)
	call("POST", "/chats/library/materials/videos"+path+"/remove", "", 404)
	call("GET", path+"/position", "", 404)
	call("GET", path+"/annotations", "", 404)
	call("GET", path+"/play", "", 404)
	call("POST", path+"/complete", "", 404)
	call("POST", path, `{"title":"Урок","description":""}`, 404)
	if strings.Contains(call("GET", "", "", 200), path[1:]) {
		t.Fatal("removed video in legacy feed")
	}

	gotAfterSingle := call("GET", "", "", 200)
	if err := json.Unmarshal([]byte(call("POST", "/chats", `{"title":"Очистка","folder":"Работа"}`, 200)), &room); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO library_posts (owner_hash,id,chat_id,title,body) VALUES($1,'post',$2,'one','text'),('other','foreign',$2,'foreign','text')`, testOwner, room.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO library_videos(owner_hash,id,chat_id,title,bytes,format,ready_at,object_version)
	VALUES($1,'audio',$2,'audio',10,'wav',now(),'v2'),($1,'pending',$2,'pending',10,'mp4',NULL,NULL),('other','foreign',$2,'foreign',10,'mp4',now(),'v1')`, testOwner, room.ID); err != nil {
		t.Fatal(err)
	}
	base := "/chats/" + room.ID
	clear := base + "/clear"
	call("POST", base+"/materials/videos/pending/remove", "", 404)
	call("POST", base+"/materials/posts/foreign/remove", "", 404)
	call("POST", base+"/materials/videos/foreign/remove", "", 404)
	call("GET", "/foreign/position", "", 404)
	call("POST", "/foreign/annotations", `{"version":0,"items":[]}`, 404)
	call("POST", clear, `{}`, 400)
	call("POST", clear, `{"posts":["post"],"videos":["old"]}`, 409)
	call("POST", clear, `{"posts":["post"]}`, 409)
	call("GET", "/posts/post", "", 200)
	call("GET", "/audio/play", "", 200)
	call("POST", clear, `{"posts":["post"],"videos":["audio"]}`, 204)
	call("GET", "/posts/post", "", 404)
	call("GET", "/audio/play", "", 404)
	if !strings.Contains(call("GET", "/chats", "", 200), room.ID) || strings.Contains(call("GET", "?materials=1", "", 200), room.ID) || call("GET", "", "", 200) != gotAfterSingle {
		t.Fatal("clear affected chat or unrelated entries")
	}
	var intact bool
	if err := db.QueryRow(ctx, `SELECT
	  EXISTS(SELECT FROM library_videos WHERE id='pending' AND removed_at IS NULL)
	  AND EXISTS(SELECT FROM library_videos WHERE id='foreign' AND removed_at IS NULL)
	  AND EXISTS(SELECT FROM library_posts WHERE id='foreign')
	  AND EXISTS(SELECT FROM library_videos WHERE id='audio' AND removed_at IS NOT NULL AND object_version='v2')`).Scan(&intact); err != nil || !intact {
		t.Fatal("pending, foreign or version metadata lost", err)
	}

	// A database created by the previous release accepts a 6 GiB + 1 byte recording after migration.
	const big = 6<<30 + 1
	start := func() string {
		var upload struct {
			ID       string
			PartSize int64
		}
		data := call("POST", "", fmt.Sprintf(`{"title":"large","bytes":%d}`, big), 200)
		if json.Unmarshal([]byte(data), &upload) != nil || upload.ID == "" || upload.PartSize != 64<<20 {
			t.Fatal("bad multipart metadata")
		}
		return "/" + upload.ID
	}
	id := start()
	call("POST", id+"/parts/0", "", 400)
	call("POST", id+"/parts/98", "", 400)
	for _, n := range []string{"1", "97"} {
		var info map[string]string
		if json.Unmarshal([]byte(call("POST", id+"/parts/"+n, "", 200)), &info) != nil {
			t.Fatal("bad part response")
		}
		link, err := url.Parse(info["url"])
		if err != nil || link.Query().Get("partNumber") != n || link.Query().Get("uploadId") != "upload+1" || link.Query().Get("X-Amz-SignedHeaders") != "content-length;content-type;host" {
			t.Fatal("invalid part URL")
		}
	}
	call("POST", id+"/complete", `{"etags":["short"]}`, 400)
	tags := make([]string, 97)
	for i := range tags {
		tags[i] = fmt.Sprintf("\"tag-%d\"", i+1)
	}
	manifest, _ := json.Marshal(map[string]any{"etags": tags})
	head.size = big - 1
	call("POST", id+"/complete", string(manifest), 409)
	if len(head.manifest.Parts) != 97 || head.manifest.Parts[96].PartNumber != 97 || head.manifest.Parts[0].ETag != tags[0] {
		t.Fatal("manifest corrupted")
	}
	call("GET", id+"/play", "", 404)
	head.size = big
	call("POST", id+"/complete", string(manifest), 204)
	call("GET", id+"/play", "", 200)
	call("POST", id+"/parts/1", "", 404)
	call("POST", id+"/abort", "", 404)
	other := start()
	call("POST", other+"/abort", "", 204)
	if !head.aborted {
		t.Fatal("missing abort")
	}
	call("POST", other+"/parts/1", "", 404)
	if (maxVideoBytes+partSize(maxVideoBytes)-1)/partSize(maxVideoBytes) > 10000 {
		t.Fatal("too many parts")
	}
}
