// Package azure implements backend.Backend on top of Azure Blob Storage
// using the native REST API with HMAC-SHA256 SharedKey authentication.
//
// No external SDK dependency -- pure net/http.
//
// Reference: https://learn.microsoft.com/en-us/rest/api/storageservices/
package azure

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
)

// Config carries the parameters needed to construct an Azure Blob Backend.
type Config struct {
	AccountName string // required, e.g. "myaccount"
	AccountKey  string // required, storage account access key
	Container   string // required
	KeyPrefix   string // multi-tenant prefix; "" == container root
}

// Backend is the Azure Blob Storage-backed implementation of backend.Backend.
type Backend struct {
	config  Config
	client  *http.Client
	prefix  string // normalised KeyPrefix (always ends with "/" if non-empty)
	baseURL string
}

// New constructs a Backend. It does not make any network call.
func New(cfg Config) (*Backend, error) {
	if cfg.AccountName == "" {
		return nil, errors.New("azure backend: AccountName is required")
	}
	if cfg.AccountKey == "" {
		return nil, errors.New("azure backend: AccountKey is required")
	}
	if cfg.Container == "" {
		return nil, errors.New("azure backend: Container is required")
	}

	prefix := cfg.KeyPrefix
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	return &Backend{
		config:  cfg,
		client:  &http.Client{Timeout: 30 * time.Second},
		prefix:  prefix,
		baseURL: fmt.Sprintf("https://%s.blob.core.windows.net", cfg.AccountName),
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

// buildRequest creates an HTTP request with the SharedKey authorization header.
func (b *Backend) buildRequest(ctx context.Context, method, blobPath string, body io.Reader, headers map[string]string, subresources ...string) (*http.Request, error) {
	u, err := url.Parse(b.baseURL + "/" + b.config.Container + "/" + blobPath)
	if err != nil {
		return nil, err
	}
	if len(subresources) > 0 {
		u.RawQuery = strings.Join(subresources, "&")
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}

	date := time.Now().UTC().Format(time.RFC1123)
	req.Header.Set("x-ms-date", date)
	req.Header.Set("x-ms-version", "2020-04-08")

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// Ensure Content-Length is set in headers for signature computation.
	// http.NewRequestWithContext sets req.ContentLength but does not set the
	// "Content-Length" header until Write(); the signature needs it now.
	if req.ContentLength > 0 {
		req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
	}

	// Build the SharedKey authorization signature.
	sig, err := b.signature(method, req.Header, blobPath, subresources)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", fmt.Sprintf("SharedKey %s:%s", b.config.AccountName, sig))

	return req, nil
}

// signature computes the HMAC-SHA256 SharedKey authorization string.
func (b *Backend) signature(method string, headers http.Header, blobPath string, subresources []string) (string, error) {
	// CanonicalizedHeaders: all x-ms-* headers, sorted, formatted as "key:value\n".
	msKeys := make([]string, 0)
	for k := range headers {
		if strings.HasPrefix(strings.ToLower(k), "x-ms-") {
			msKeys = append(msKeys, strings.ToLower(k))
		}
	}
	sort.Strings(msKeys)
	canonHeaders := ""
	for _, k := range msKeys {
		canonHeaders += k + ":" + strings.TrimSpace(headers.Get(k)) + "\n"
	}

	// CanonicalizedResource: /{account}/{container}/{blob}\n{subresources}
	canonResource := "/" + b.config.AccountName + "/" + b.config.Container + "/" + blobPath
	if len(subresources) > 0 {
		canonResource += "\n" + strings.Join(subresources, "\n")
	}

	// content-length is derived from the body when available; for signature
	// purposes we read it from the header (set by http.NewRequestWithContext
	// for sized bodies like bytes.Reader). If the header is absent, derive
	// from the known ContentLength field on the request.
	contentLength := headers.Get("Content-Length")

	stringToSign := strings.Join([]string{
		method,
		headers.Get("Content-Encoding"),
		headers.Get("Content-Language"),
		contentLength,
		headers.Get("Content-MD5"),
		headers.Get("Content-Type"),
		"", // Date -- we use x-ms-date so this is empty
		headers.Get("If-Modified-Since"),
		headers.Get("If-Match"),
		headers.Get("If-None-Match"),
		headers.Get("If-Unmodified-Since"),
		headers.Get("Range"),
		canonHeaders,
		canonResource,
	}, "\n")

	key, err := base64.StdEncoding.DecodeString(b.config.AccountKey)
	if err != nil {
		return "", fmt.Errorf("azure: invalid AccountKey: %w", err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// Get retrieves an object by key.
func (b *Backend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	req, err := b.buildRequest(ctx, http.MethodGet, b.keyOf(key), nil, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, backend.ErrNotFound
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("azure backend: GET returned %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	contentLen, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	dateHeader := resp.Header.Get("Date")
	lastModifiedHeader := resp.Header.Get("Last-Modified")
	date, _ := http.ParseTime(dateHeader)
	lastMod, _ := http.ParseTime(lastModifiedHeader)

	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{
			Key:              key,
			Size:             contentLen,
			ETag:             backend.ETag(etag),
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
	headers := map[string]string{
		"If-None-Match": quoteETag(string(ifNoneMatch)),
	}
	req, err := b.buildRequest(ctx, http.MethodGet, b.keyOf(key), nil, headers)
	if err != nil {
		return nil, err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, backend.ErrNotModified
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, backend.ErrNotFound
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("azure backend: GET (If-None-Match) returned %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	contentLen, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	dateHeader := resp.Header.Get("Date")
	lastModifiedHeader := resp.Header.Get("Last-Modified")
	date, _ := http.ParseTime(dateHeader)
	lastMod, _ := http.ParseTime(lastModifiedHeader)

	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{
			Key:              key,
			Size:             contentLen,
			ETag:             backend.ETag(etag),
			Date:             date,
			LastModified:     lastMod,
			HTTPDate:         dateHeader,
			HTTPLastModified: lastModifiedHeader,
		},
		Body: io.NopCloser(bytes.NewReader(body)),
	}, nil
}

// Put uploads an object.
func (b *Backend) Put(ctx context.Context, key string, body io.Reader, opts backend.PutOptions) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	headers := map[string]string{
		"x-ms-blob-type": "BlockBlob",
	}
	if opts.ContentType != "" {
		headers["Content-Type"] = opts.ContentType
	}
	req, err := b.buildRequest(ctx, http.MethodPut, b.keyOf(key), bytes.NewReader(data), headers)
	if err != nil {
		return "", err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("azure backend: PUT returned %d", resp.StatusCode)
	}
	return backend.ETag(strings.Trim(resp.Header.Get("ETag"), `"`)), nil
}

// PutIfMatch uploads an object conditionally. ETagAny means "only if absent".
func (b *Backend) PutIfMatch(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	headers := map[string]string{
		"x-ms-blob-type": "BlockBlob",
	}
	if opts.ContentType != "" {
		headers["Content-Type"] = opts.ContentType
	}
	if ifMatch == backend.ETagAny {
		headers["If-None-Match"] = "*"
	} else {
		headers["If-Match"] = quoteETag(string(ifMatch))
	}
	req, err := b.buildRequest(ctx, http.MethodPut, b.keyOf(key), bytes.NewReader(data), headers)
	if err != nil {
		return "", err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
		return "", backend.ErrPreconditionFailed
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("azure backend: PUT (If-Match) returned %d", resp.StatusCode)
	}
	return backend.ETag(strings.Trim(resp.Header.Get("ETag"), `"`)), nil
}

// Delete removes an object.
func (b *Backend) Delete(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	req, err := b.buildRequest(ctx, http.MethodDelete, b.keyOf(key), nil, nil)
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
	if resp.StatusCode >= 300 {
		return fmt.Errorf("azure backend: DELETE returned %d", resp.StatusCode)
	}
	return nil
}

// DeleteIfMatch removes an object only if its ETag matches.
func (b *Backend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	if err := validateKey(key); err != nil {
		return err
	}
	headers := map[string]string{
		"If-Match": quoteETag(string(ifMatch)),
	}
	req, err := b.buildRequest(ctx, http.MethodDelete, b.keyOf(key), nil, headers)
	if err != nil {
		return err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusNotFound {
		return backend.ErrPreconditionFailed
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("azure backend: DELETE (If-Match) returned %d", resp.StatusCode)
	}
	return nil
}

// List enumerates objects whose key starts with the supplied prefix.
func (b *Backend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	return func(yield func(backend.ObjectInfo, error) bool) {
		nextMarker := ""
		fullPrefix := b.keyOf(prefix)
		for {
			if err := ctx.Err(); err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}

			// Build query params for List Blobs.
			params := []string{"restype=container", "comp=list"}
			if fullPrefix != "" {
				params = append(params, "prefix="+url.QueryEscape(fullPrefix))
			}
			if nextMarker != "" {
				params = append(params, "marker="+url.QueryEscape(nextMarker))
			}

			req, err := b.buildRequest(ctx, http.MethodGet, "", nil, nil, params...)
			if err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			resp, err := b.client.Do(req)
			if err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode >= 300 {
				yield(backend.ObjectInfo{}, fmt.Errorf("azure backend: LIST returned %d: %s", resp.StatusCode, string(body)))
				return
			}

			var result listBlobsResponse
			if err := xml.Unmarshal(body, &result); err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}

			for _, blob := range result.Blobs.Blob {
				key := blob.Name
				if b.prefix != "" {
					key = strings.TrimPrefix(key, b.prefix)
				}
				size, _ := strconv.ParseInt(blob.Properties.ContentLength, 10, 64)
				lastMod, _ := time.Parse(time.RFC1123, blob.Properties.LastModified)
				info := backend.ObjectInfo{
					Key:          key,
					Size:         size,
					ETag:         backend.ETag(strings.Trim(blob.Properties.ETag, `"`)),
					LastModified: lastMod,
				}
				if !yield(info, nil) {
					return
				}
			}

			if result.NextMarker == "" {
				return
			}
			nextMarker = result.NextMarker
		}
	}
}

// listBlobsResponse is the XML structure for Azure List Blobs.
type listBlobsResponse struct {
	XMLName    xml.Name `xml:"EnumerationResults"`
	NextMarker string   `xml:"NextMarker"`
	Blobs      struct {
		Blob []listBlobEntry `xml:"Blob"`
	} `xml:"Blobs"`
}

type listBlobEntry struct {
	Name       string `xml:"Name"`
	Properties struct {
		ContentLength string `xml:"Content-Length"`
		ETag          string `xml:"Etag"`
		LastModified  string `xml:"Last-Modified"`
	} `xml:"Properties"`
}

// quoteETag wraps an ETag value in double quotes for If-Match headers.
func quoteETag(e string) string {
	if e == "" {
		return e
	}
	if strings.HasPrefix(e, `"`) {
		return e
	}
	return `"` + e + `"`
}
