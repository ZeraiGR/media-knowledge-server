package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/jackc/pgx/v5"
)

const maxManifestBytes = 1 << 20

func partSize(size int64) int64 {
	// Stay within 10,000 parts even for objects at the provider's limit.
	return max(64<<20, (size+9999)/10000)
}

// Only the control requests pass through the API. The client sends each
// byte range to Object Storage using a short-lived URL bound to its size.
func (l *library) multipartRequest(ctx context.Context, method, id, format string, query url.Values, body []byte, result any) error {
	endpoint := "https://storage.yandexcloud.net/" + l.bucket + "/videos/" + id + "." + format + "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if method == "POST" {
		if len(body) == 0 {
			req.Header.Set("Content-Type", mediaTypes[format])
		} else {
			req.Header.Set("Content-Type", "application/xml")
		}
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(body))
	req.Header.Set("X-Amz-Content-Sha256", hash)
	if err = v4.NewSigner().SignHTTP(ctx, l.creds, req, hash, "s3", "ru-central1", time.Now()); err != nil {
		return err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("storage status %d", res.StatusCode)
	}
	if result == nil {
		return nil
	}
	return xml.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(result)
}

func (l *library) startUpload(w http.ResponseWriter, r *http.Request, id, format string, size int64) {
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	ctx := r.Context()
	err := l.multipartRequest(ctx, "POST", id, format, url.Values{"uploads": {""}}, nil, &init)
	if err != nil || init.UploadID == "" {
		unavailable(w)
		return
	}
	result, err := l.pool.Exec(ctx, "UPDATE library_videos SET multipart_id=$3 WHERE id=$1 AND owner_hash=$2 AND ready_at IS NULL", id, l.owner, init.UploadID)
	if err != nil || result.RowsAffected() != 1 {
		l.multipartRequest(ctx, "DELETE", id, format, url.Values{"uploadId": {init.UploadID}}, nil, nil)
		unavailable(w)
		return
	}
	respond(w, map[string]any{"id": id, "partSize": partSize(size)})
}

type pendingUpload struct {
	size             int64
	format, uploadID string
}

func (l *library) pendingMultipart(w http.ResponseWriter, r *http.Request) (pendingUpload, bool) {
	var p pendingUpload
	err := l.pool.QueryRow(r.Context(), `SELECT bytes,format,multipart_id FROM library_videos
 WHERE id=$1 AND owner_hash=$2 AND multipart_id IS NOT NULL AND ready_at IS NULL AND removed_at IS NULL`, r.PathValue("id"), l.owner).Scan(&p.size, &p.format, &p.uploadID)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
	} else if err != nil {
		unavailable(w)
	}
	return p, err == nil
}

func (l *library) signPart(w http.ResponseWriter, r *http.Request) {
	p, ok := l.pendingMultipart(w, r)
	if !ok {
		return
	}
	n, err := strconv.ParseInt(r.PathValue("number"), 10, 32)
	chunk := partSize(p.size)
	if err != nil || n < 1 || n > (p.size+chunk-1)/chunk {
		http.Error(w, "invalid part", 400)
		return
	}
	length := min(chunk, p.size-(n-1)*chunk)
	link, err := l.signObject(r.Context(), "PUT", r.PathValue("id"), length, p.format, url.Values{
		"uploadId": {p.uploadID}, "partNumber": {strconv.FormatInt(n, 10)},
	})
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, map[string]string{"url": link})
}

func (l *library) abortUpload(w http.ResponseWriter, r *http.Request) {
	p, ok := l.pendingMultipart(w, r)
	if !ok {
		return
	}
	ctx, id := r.Context(), r.PathValue("id")
	if err := l.multipartRequest(ctx, "DELETE", id, p.format, url.Values{"uploadId": {p.uploadID}}, nil, nil); err != nil {
		unavailable(w)
		return
	}
	if _, err := l.pool.Exec(ctx, "DELETE FROM library_videos WHERE owner_hash=$1 AND id=$2 AND multipart_id=$3 AND ready_at IS NULL", l.owner, id, p.uploadID); err != nil {
		unavailable(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type uploadPart struct {
	PartNumber int
	ETag       string
}
type completeMultipartUpload struct {
	XMLName xml.Name     `xml:"CompleteMultipartUpload"`
	Parts   []uploadPart `xml:"Part"`
}

func (l *library) finishUpload(w http.ResponseWriter, r *http.Request, id, format, uploadID string, size int64) bool {
	var in struct {
		ETags []string `json:"etags"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxManifestBytes))
	dec.DisallowUnknownFields()
	chunk := partSize(size)
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || int64(len(in.ETags)) != (size+chunk-1)/chunk {
		http.Error(w, "invalid part list", 400)
		return false
	}
	var manifest completeMultipartUpload
	for i, tag := range in.ETags {
		if tag == "" || len(tag) > 256 {
			http.Error(w, "invalid etag", 400)
			return false
		}
		manifest.Parts = append(manifest.Parts, uploadPart{i + 1, tag})
	}
	body, err := xml.Marshal(manifest)
	if err != nil {
		http.Error(w, "invalid manifest", 400)
		return false
	}
	var result struct {
		XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
	}
	// The previous completion may have succeeded despite a lost response.
	// In all cases the caller verifies the exact object via HEAD before publishing.
	if err = l.multipartRequest(r.Context(), "POST", id, format, url.Values{"uploadId": {uploadID}}, body, &result); err != nil && r.Context().Err() != nil {
		unavailable(w)
		return false
	}
	return true
}
