// Package tcb implements backend.Backend against the CloudBase PG
// Storage HTTP API. It deliberately does not use the Tencent COS SDK:
// CloudBase-managed buckets are not ordinary COS buckets.
package tcb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
)

type Config struct {
	EnvID       string
	BucketID    string
	AccessToken string
	SecretID    string
	SecretKey   string
	Endpoint    string
	KeyPrefix   string
	HTTPClient  *http.Client
}

// Backend is a CloudBase PG Storage-backed implementation.
//
// PG Storage has no atomic If-Match upload/delete. PutIfMatch and
// DeleteIfMatch therefore use a HEAD-then-write best-effort sequence and are
// intentionally not advertised as capabilities. A multi-writer CBS setup
// needs a serializing proxy (see docs/tcb-backend.md).
type Backend struct {
	client    *http.Client
	baseURL   string
	bucket    string
	token     string
	secretID  string
	secretKey string
	tokenMu   sync.Mutex
	tokenExp  time.Time
	prefix    string
}

func New(cfg Config) (*Backend, error) {
	if cfg.EnvID == "" && cfg.Endpoint == "" {
		return nil, errors.New("cloudbase backend: EnvID is required when Endpoint is empty")
	}
	if cfg.BucketID == "" {
		return nil, errors.New("cloudbase backend: BucketID is required")
	}
	if cfg.AccessToken == "" && (cfg.SecretID == "" || cfg.SecretKey == "") {
		return nil, errors.New("tcb backend: AccessToken or SecretID/SecretKey is required")
	}
	base := strings.TrimRight(cfg.Endpoint, "/")
	if base == "" {
		base = "https://" + cfg.EnvID + ".api.tcloudbasegateway.com"
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("cloudbase backend: invalid Endpoint %q", base)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	prefix := strings.Trim(cfg.KeyPrefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	return &Backend{client: client, baseURL: base, bucket: cfg.BucketID, token: cfg.AccessToken, secretID: cfg.SecretID, secretKey: cfg.SecretKey, prefix: prefix}, nil
}

var _ backend.Backend = (*Backend)(nil)

func (b *Backend) Capabilities() backend.Capabilities {
	return backend.Capabilities{ConditionalPut: false, ConditionalDelete: false, BatchDelete: false}
}

func validateKey(key string) error {
	if key == "" || strings.ContainsAny(key, "/\\") || key == "." || key == ".." || strings.HasPrefix(key, ".") {
		return backend.ErrInvalidKey
	}
	return nil
}

func (b *Backend) keyOf(key string) string { return b.prefix + key }

func (b *Backend) objectURL(kind, key string) string {
	path := b.baseURL + "/v1/storages/object/"
	if kind != "" {
		path += escapeSegment(kind) + "/"
	}
	return path + escapeSegment(b.bucket) + "/" + escapeObjectName(b.keyOf(key))
}

func (b *Backend) listURL() string {
	return b.baseURL + "/v1/storages/object/list/" + escapeSegment(b.bucket)
}

func (b *Backend) do(ctx context.Context, method, target string, body io.Reader, contentType string, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	token, err := b.authToken(ctx)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	return b.client.Do(req)
}

func (b *Backend) authToken(ctx context.Context) (string, error) {
	if b.secretID == "" {
		// Static access token is immutable after construction; no lock
		// needed for the common path.
		return b.token, nil
	}
	b.tokenMu.Lock()
	defer b.tokenMu.Unlock()
	if b.token != "" && time.Now().Before(b.tokenExp) {
		return b.token, nil
	}
	payload := strings.NewReader(`{"grant_type":"client_credentials"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/auth/v1/token/clientCredential", payload)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(b.secretID+":"+b.secretKey)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", checkResponse(resp)
	}
	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.AccessToken == "" {
		return "", errors.New("tcb backend: token endpoint returned empty access_token")
	}
	b.token = result.AccessToken
	ttl := time.Duration(result.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	if ttl > time.Hour {
		ttl = time.Hour
	}
	margin := time.Minute
	if ttl <= margin {
		margin = ttl / 2
	}
	b.tokenExp = time.Now().Add(ttl - margin)
	return b.token, nil
}

func (b *Backend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	resp, err := b.do(ctx, http.MethodGet, b.objectURL("authenticated", key), nil, "", nil)
	if err != nil {
		return nil, err
	}
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	return objectFromHTTP(key, resp), nil
}

func (b *Backend) GetIfNoneMatch(ctx context.Context, key string, etag backend.ETag) (*backend.Object, error) {
	if etag == backend.ETagAny {
		return b.Get(ctx, key)
	}
	if err := validateKey(key); err != nil {
		return nil, err
	}
	headers := http.Header{}
	headers.Set("If-None-Match", quoteETag(string(etag)))
	resp, err := b.do(ctx, http.MethodGet, b.objectURL("authenticated", key), nil, "", headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotModified {
		_ = resp.Body.Close()
		return nil, backend.ErrNotModified
	}
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	return objectFromHTTP(key, resp), nil
}

func (b *Backend) Put(ctx context.Context, key string, body io.Reader, opts backend.PutOptions) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	// Put is an unconditional overwrite, so always send x-upsert. Only
	// PutIfMatch(ETagAny) keeps the create-only (no x-upsert) semantics.
	return b.upload(ctx, key, body, opts, true)
}

func (b *Backend) PutIfMatch(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, expected backend.ETag) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	if expected == backend.ETagAny {
		return b.upload(ctx, key, body, opts, false)
	}
	current, err := b.head(ctx, key)
	if err != nil {
		if errors.Is(err, backend.ErrNotFound) {
			return "", backend.ErrPreconditionFailed
		}
		return "", err
	}
	if current != expected {
		return "", backend.ErrPreconditionFailed
	}
	return b.upload(ctx, key, body, opts, true)
}

const maxUploadBytes = 100 * 1024 * 1024

func (b *Backend) upload(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, upsert bool) (backend.ETag, error) {
	var data []byte
	if body != nil {
		var err error
		data, err = io.ReadAll(io.LimitReader(body, maxUploadBytes+1))
		if err != nil {
			return "", err
		}
	}
	if len(data) > maxUploadBytes {
		return "", errors.New("cloudbase backend: object exceeds 100 MiB limit")
	}
	headers := http.Header{}
	if upsert {
		headers.Set("x-upsert", "true")
	}
	headers.Set("Content-Length", strconv.Itoa(len(data)))
	resp, err := b.do(ctx, http.MethodPost, b.objectURL("", key), bytes.NewReader(data), opts.ContentType, headers)
	if err != nil {
		return "", err
	}
	if err := checkResponse(resp); err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if etag := headerETag(resp.Header); etag != "" {
		return etag, nil
	}
	return b.head(ctx, key)
}

func (b *Backend) Delete(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	resp, err := b.do(ctx, http.MethodDelete, b.objectURL("", key), nil, "", nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil // Delete is idempotent for the Backend contract.
	}
	if err := checkResponse(resp); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil
}

func (b *Backend) DeleteIfMatch(ctx context.Context, key string, expected backend.ETag) error {
	if err := validateKey(key); err != nil {
		return err
	}
	current, err := b.head(ctx, key)
	if err != nil {
		if errors.Is(err, backend.ErrNotFound) {
			return backend.ErrPreconditionFailed
		}
		return err
	}
	if current != expected {
		return backend.ErrPreconditionFailed
	}
	return b.Delete(ctx, key)
}

func (b *Backend) head(ctx context.Context, key string) (backend.ETag, error) {
	resp, err := b.do(ctx, http.MethodHead, b.objectURL("info/authenticated", key), nil, "", nil)
	if err != nil {
		return "", err
	}
	if err := checkResponse(resp); err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	return headerETag(resp.Header), nil
}

func (b *Backend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	return func(yield func(backend.ObjectInfo, error) bool) {
		cursor := ""
		for {
			if err := ctx.Err(); err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			payload := map[string]any{"prefix": b.keyOf(prefix), "limit": 1000, "with_delimiter": false}
			if cursor != "" {
				payload["cursor"] = cursor
			}
			data, err := json.Marshal(payload)
			if err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			resp, err := b.do(ctx, http.MethodPost, b.listURL(), bytes.NewReader(data), "application/json", nil)
			if err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			if err := checkResponse(resp); err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			var result listResponse
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				_ = resp.Body.Close()
				yield(backend.ObjectInfo{}, err)
				return
			}
			_ = resp.Body.Close()
			for _, item := range result.Objects {
				if !yield(item.objectInfo(strings.TrimPrefix(item.Name, b.prefix)), nil) {
					return
				}
			}
			if !result.HasNext || result.NextCursor == "" {
				return
			}
			cursor = result.NextCursor
		}
	}
}

type listResponse struct {
	Objects    []listObject `json:"objects"`
	HasNext    bool         `json:"hasNext"`
	NextCursor string       `json:"nextCursor"`
}
type listObject struct {
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	ETag         string `json:"etag"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	LastModified string `json:"last_modified"`
}

func (o listObject) objectInfo(key string) backend.ObjectInfo {
	last := parseTime(o.LastModified)
	if last.IsZero() {
		last = parseTime(o.UpdatedAt)
	}
	if last.IsZero() {
		last = parseTime(o.CreatedAt)
	}
	return backend.ObjectInfo{Key: key, Size: o.Size, ETag: backend.ETag(strings.Trim(o.ETag, `"`)), LastModified: last}
}

func objectFromHTTP(key string, resp *http.Response) *backend.Object {
	dateHeader, lastHeader := resp.Header.Get("Date"), resp.Header.Get("Last-Modified")
	size, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	return &backend.Object{ObjectInfo: backend.ObjectInfo{Key: key, Size: size, ETag: headerETag(resp.Header), Date: parseTime(dateHeader), LastModified: parseTime(lastHeader), HTTPDate: dateHeader, HTTPLastModified: lastHeader}, Body: resp.Body}
}

func headerETag(headers http.Header) backend.ETag {
	return backend.ETag(strings.Trim(headers.Get("ETag"), `"`))
}
func parseTime(value string) time.Time {
	if t, err := http.ParseTime(value); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t
	}
	return time.Time{}
}

func checkResponse(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	defer resp.Body.Close()
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return mapStatusError(resp.StatusCode, payload.Code, payload.Message)
}

func mapStatusError(status int, code, message string) error {
	codeLower := strings.ToLower(code)
	switch status {
	case http.StatusNotFound:
		return backend.ErrNotFound
	case http.StatusNotModified:
		return backend.ErrNotModified
	case http.StatusConflict, http.StatusPreconditionFailed:
		return backend.ErrPreconditionFailed
	}
	if codeLower == "object_not_exist" {
		return backend.ErrNotFound
	}
	if codeLower == "object_already_exist" {
		return backend.ErrPreconditionFailed
	}
	return fmt.Errorf("cloudbase http %d: %s: %s", status, code, message)
}

func escapeSegment(value string) string { return url.PathEscape(value) }
func escapeObjectName(value string) string {
	parts := strings.Split(value, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
func quoteETag(value string) string {
	if value == "" || strings.HasPrefix(value, `"`) {
		return value
	}
	return `"` + value + `"`
}
