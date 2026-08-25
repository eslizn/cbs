// Package gcs implements backend.Backend on top of Google Cloud Storage
// using the JSON API over net/http.
//
// No external SDK dependency -- pure net/http.
//
// Reference: https://cloud.google.com/storage/docs/json_api/
package gcs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
)

const (
	gcsStorageURL  = "https://storage.googleapis.com/storage/v1"
	gcsUploadURL   = "https://storage.googleapis.com/upload/storage/v1"
	gcsDownloadURL = "https://storage.googleapis.com/download/storage/v1"
)

// Config carries the parameters needed to construct a GCS Backend.
type Config struct {
	Bucket     string // required
	KeyPrefix  string // multi-tenant prefix; "" == bucket root
	AuthMethod AuthMethod
}

// AuthMethod describes how the GCS backend authenticates requests.
type AuthMethod interface {
	// SetAuth sets the Authorization header on the request.
	SetAuth(req *http.Request) error
}

// AccessTokenAuth uses a static OAuth2 access token.
type AccessTokenAuth struct {
	Token string
}

// SetAuth sets a Bearer Authorization header.
func (a AccessTokenAuth) SetAuth(req *http.Request) error {
	req.Header.Set("Authorization", "Bearer "+a.Token)
	return nil
}

// Backend is the GCS-backed implementation of backend.Backend.
type Backend struct {
	config Config
	client *http.Client
	prefix string // normalised KeyPrefix (always ends with "/" if non-empty)
}

// New constructs a Backend. It does not make any network call.
func New(cfg Config) (*Backend, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("gcs backend: Bucket is required")
	}
	if cfg.AuthMethod == nil {
		return nil, errors.New("gcs backend: AuthMethod is required")
	}

	prefix := cfg.KeyPrefix
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	return &Backend{
		config: cfg,
		client: &http.Client{Timeout: 30 * time.Second},
		prefix: prefix,
	}, nil
}

// Compile-time: Backend satisfies backend.Backend.
var _ backend.Backend = (*Backend)(nil)

// keyOf prepends the configured prefix.
func (b *Backend) keyOf(key string) string {
	if b.prefix == "" {
		return key
	}
	return b.prefix + key
}

// validateKey enforces the cross-backend key constraints. Mirrors the s3
// backend so the contract test passes uniformly.
func validateKey(key string) error {
	if key == "" {
		return backend.ErrInvalidKey
	}
	if strings.ContainsAny(key, "/\\") {
		return backend.ErrInvalidKey
	}
	if key == "." || key == ".." || strings.HasPrefix(key, ".") {
		return backend.ErrInvalidKey
	}
	return nil
}

// Capabilities advertises CBS-relevant features.
func (b *Backend) Capabilities() backend.Capabilities {
	return backend.Capabilities{
		ConditionalPut:    true,
		ConditionalDelete: true,
		BatchDelete:       false,
	}
}

// newRequest creates an authenticated HTTP request to the GCS API.
func (b *Backend) newRequest(ctx context.Context, method, urlStr string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, urlStr, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	return req, b.config.AuthMethod.SetAuth(req)
}

// urlEncode encodes an object name for GCS URL paths.
func urlEncode(s string) string {
	return url.PathEscape(s)
}

// Get retrieves an object by key.
func (b *Backend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	fullKey := b.keyOf(key)
	u := fmt.Sprintf("%s/b/%s/o/%s?alt=media", gcsDownloadURL, b.config.Bucket, urlEncode(fullKey))
	req, err := b.newRequest(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if err := mapStatusErr(resp); err != nil {
		return nil, err
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	etag := resp.Header.Get("ETag")
	size, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	dateHeader := resp.Header.Get("Date")
	lastModifiedHeader := resp.Header.Get("Last-Modified")
	date, _ := http.ParseTime(dateHeader)
	lastMod, _ := http.ParseTime(lastModifiedHeader)

	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{
			Key:              key,
			Size:             size,
			ETag:             backend.ETag(strings.Trim(etag, `"`)),
			Date:             date,
			LastModified:     lastMod,
			HTTPDate:         dateHeader,
			HTTPLastModified: lastModifiedHeader,
		},
		Body: io.NopCloser(bytes.NewReader(body)),
	}, nil
}

// GetIfNoneMatch retrieves an object only if its ETag differs from ifNoneMatch.
func (b *Backend) GetIfNoneMatch(ctx context.Context, key string, ifNoneMatch backend.ETag) (*backend.Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	fullKey := b.keyOf(key)
	u := fmt.Sprintf("%s/b/%s/o/%s?alt=media", gcsDownloadURL, b.config.Bucket, urlEncode(fullKey))
	req, err := b.newRequest(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("If-None-Match", string(ifNoneMatch))
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, backend.ErrNotModified
	}
	if err := mapStatusErr(resp); err != nil {
		return nil, err
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	etag := resp.Header.Get("ETag")
	size, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	dateHeader := resp.Header.Get("Date")
	lastModifiedHeader := resp.Header.Get("Last-Modified")
	date, _ := http.ParseTime(dateHeader)
	lastMod, _ := http.ParseTime(lastModifiedHeader)

	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{
			Key:              key,
			Size:             size,
			ETag:             backend.ETag(strings.Trim(etag, `"`)),
			Date:             date,
			LastModified:     lastMod,
			HTTPDate:         dateHeader,
			HTTPLastModified: lastModifiedHeader,
		},
		Body: io.NopCloser(bytes.NewReader(body)),
	}, nil
}

// Put uploads an object using simple (non-resumable) upload.
func (b *Backend) Put(ctx context.Context, key string, body io.Reader, opts backend.PutOptions) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	fullKey := b.keyOf(key)
	u := fmt.Sprintf("%s/b/%s/o?uploadType=media&name=%s", gcsUploadURL, b.config.Bucket, urlEncode(fullKey))
	req, err := b.newRequest(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	if opts.ContentType != "" {
		req.Header.Set("Content-Type", opts.ContentType)
	}
	req.ContentLength = int64(len(data))
	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if err := mapStatusErr(resp); err != nil {
		return "", err
	}

	var obj gcsObject
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		return "", fmt.Errorf("gcs backend: decode put response: %w", err)
	}
	return backend.ETag(strings.Trim(obj.ETag, `"`)), nil
}

// PutIfMatch uploads conditionally. ETagAny means "only if absent".
func (b *Backend) PutIfMatch(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	fullKey := b.keyOf(key)

	if ifMatch == backend.ETagAny {
		// If-None-Match: * → fail if the object exists.
		u := fmt.Sprintf("%s/b/%s/o?uploadType=media&name=%s&ifGenerationMatch=0", gcsUploadURL, b.config.Bucket, urlEncode(fullKey))
		req, err := b.newRequest(ctx, http.MethodPost, u, bytes.NewReader(data))
		if err != nil {
			return "", err
		}
		if opts.ContentType != "" {
			req.Header.Set("Content-Type", opts.ContentType)
		}
		req.ContentLength = int64(len(data))
		resp, err := b.client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
			return "", backend.ErrPreconditionFailed
		}
		if err := mapStatusErr(resp); err != nil {
			return "", err
		}

		var obj gcsObject
		if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
			return "", fmt.Errorf("gcs backend: decode put response: %w", err)
		}
		return backend.ETag(strings.Trim(obj.ETag, `"`)), nil
	}

	// If-Match: GCS supports If-Match header directly.
	u := fmt.Sprintf("%s/b/%s/o?uploadType=media&name=%s", gcsUploadURL, b.config.Bucket, urlEncode(fullKey))
	req, err := b.newRequest(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	if opts.ContentType != "" {
		req.Header.Set("Content-Type", opts.ContentType)
	}
	req.Header.Set("If-Match", string(ifMatch))
	req.ContentLength = int64(len(data))
	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPreconditionFailed {
		return "", backend.ErrPreconditionFailed
	}
	if err := mapStatusErr(resp); err != nil {
		return "", err
	}

	var obj gcsObject
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		return "", fmt.Errorf("gcs backend: decode put response: %w", err)
	}
	return backend.ETag(strings.Trim(obj.ETag, `"`)), nil
}

// Delete removes an object.
func (b *Backend) Delete(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	fullKey := b.keyOf(key)
	u := fmt.Sprintf("%s/b/%s/o/%s", gcsStorageURL, b.config.Bucket, urlEncode(fullKey))
	req, err := b.newRequest(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil // idempotent
	}
	if err := mapStatusErr(resp); err != nil {
		return err
	}
	return nil
}

// DeleteIfMatch removes an object only if its ETag matches.
func (b *Backend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	if err := validateKey(key); err != nil {
		return err
	}
	fullKey := b.keyOf(key)
	u := fmt.Sprintf("%s/b/%s/o/%s", gcsStorageURL, b.config.Bucket, urlEncode(fullKey))
	req, err := b.newRequest(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("If-Match", string(ifMatch))
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusNotFound {
		return backend.ErrPreconditionFailed
	}
	if err := mapStatusErr(resp); err != nil {
		return err
	}
	return nil
}

// List enumerates objects whose key starts with the supplied prefix.
func (b *Backend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	return func(yield func(backend.ObjectInfo, error) bool) {
		pageToken := ""
		fullPrefix := b.keyOf(prefix)
		for {
			if err := ctx.Err(); err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}

			u := fmt.Sprintf("%s/b/%s/o?prefix=%s", gcsStorageURL, b.config.Bucket, url.QueryEscape(fullPrefix))
			if pageToken != "" {
				u += "&pageToken=" + url.QueryEscape(pageToken)
			}

			req, err := b.newRequest(ctx, http.MethodGet, u, nil)
			if err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			resp, err := b.client.Do(req)
			if err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			if err := mapStatusErr(resp); err != nil {
				resp.Body.Close()
				yield(backend.ObjectInfo{}, err)
				return
			}

			var result gcsListResponse
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				resp.Body.Close()
				yield(backend.ObjectInfo{}, err)
				return
			}
			resp.Body.Close()

			for _, item := range result.Items {
				key := item.Name
				if b.prefix != "" {
					key = strings.TrimPrefix(key, b.prefix)
				}
				size, _ := strconv.ParseInt(item.Size, 10, 64)
				lastMod, _ := time.Parse(time.RFC3339, item.Updated)
				info := backend.ObjectInfo{
					Key:          key,
					Size:         size,
					ETag:         backend.ETag(strings.Trim(item.ETag, `"`)),
					LastModified: lastMod,
				}
				if !yield(info, nil) {
					return
				}
			}

			if result.NextPageToken == "" {
				return
			}
			pageToken = result.NextPageToken
		}
	}
}

// mapStatusErr translates HTTP status codes into backend.Err* sentinels.
func mapStatusErr(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%w: %s", backend.ErrNotFound, string(body))
	}
	var bodyBytes []byte
	if resp.Body != nil {
		bodyBytes, _ = io.ReadAll(resp.Body)
	}
	return fmt.Errorf("gcs backend: %s returned %d: %s", resp.Request.Method, resp.StatusCode, string(bodyBytes))
}

// gcsObject is the JSON structure returned by GCS for object operations.
type gcsObject struct {
	Name    string `json:"name"`
	ETag    string `json:"etag"`
	Size    string `json:"size,omitempty"`
	Updated string `json:"updated,omitempty"`
}

// gcsListResponse is the JSON structure for GCS List Objects.
type gcsListResponse struct {
	Kind          string      `json:"kind"`
	Items         []gcsObject `json:"items,omitempty"`
	NextPageToken string      `json:"nextPageToken,omitempty"`
}
