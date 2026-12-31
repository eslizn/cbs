// Package s3 implements backend.Backend on top of AWS S3 (or any
// S3-compatible service: MinIO, Cloudflare R2, Wasabi, ...).
//
//   - Auth: explicit static credentials from Config; the backend does not
//     read environment variables, shared config, or IMDS credentials.
//   - If-Match: PutIfMatch sets the IfMatch / IfNoneMatch SDK option;
//     412 maps to backend.ErrPreconditionFailed.
//   - Retries / timeouts: caller-side via ctx; SDK retry policy is the
//     SDK default.
//   - Multipart upload: not implemented. Blocks are ≤ 4 MiB so single Put
//     is sufficient; manifests are small.
//   - KeyPrefix: optional, all operations transparently prepend it so
//     multi-tenant single-bucket layouts work without caller changes.
package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awsS3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/eslizn/cbs/cloud/backend"
)

// Config carries the parameters needed to construct an S3 Backend.
type Config struct {
	Region          string // required, e.g. "us-east-1"
	Bucket          string // required
	Endpoint        string // optional: MinIO / R2 / custom
	UsePathStyle    bool   // MinIO / many on-prem deployments
	DisableSSL      bool   // local testing only
	AWSAccessKeyID  string // required; credentials are never read from the environment
	AWSSecretKey    string // required
	AWSSessionToken string
	KeyPrefix       string        // multi-tenant prefix; "" == bucket root
	HTTPTimeout     time.Duration // optional per-request HTTP client timeout
}

// Backend is the S3-backed implementation of backend.Backend.
type Backend struct {
	cfg    Config
	client *awsS3.Client
	prefix string // normalised KeyPrefix (always ends with "/" if non-empty)
}

func normalizeS3Endpoint(endpoint string, disableSSL bool) string {
	if endpoint == "" || !disableSSL {
		return endpoint
	}
	if strings.HasPrefix(endpoint, "https://") {
		return "http://" + strings.TrimPrefix(endpoint, "https://")
	}
	if !strings.Contains(endpoint, "://") {
		return "http://" + endpoint
	}
	return endpoint
}

// New constructs a Backend. Credentials must be supplied explicitly; it does
// not read environment variables, shared config, or instance metadata.
func New(ctx context.Context, cfg Config) (*Backend, error) {
	if cfg.Region == "" {
		return nil, errors.New("s3 backend: Region is required")
	}
	if cfg.Bucket == "" {
		return nil, errors.New("s3 backend: Bucket is required")
	}
	if cfg.AWSAccessKeyID == "" || cfg.AWSSecretKey == "" {
		return nil, errors.New("s3 backend: AWSAccessKeyID and AWSSecretKey are required; pass credentials explicitly")
	}

	loadOpts := []func(*awsConfig.LoadOptions) error{
		awsConfig.WithRegion(cfg.Region),
		awsConfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				cfg.AWSAccessKeyID, cfg.AWSSecretKey, cfg.AWSSessionToken,
			),
		),
	}
	if cfg.HTTPTimeout > 0 {
		loadOpts = append(loadOpts, awsConfig.WithHTTPClient(awshttp.NewBuildableClient().WithTimeout(cfg.HTTPTimeout)))
	}

	awsCfg, err := awsConfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("s3 backend: load aws config: %w", err)
	}

	endpoint := normalizeS3Endpoint(cfg.Endpoint, cfg.DisableSSL)
	client := awsS3.NewFromConfig(awsCfg, func(o *awsS3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = cfg.UsePathStyle
	})

	prefix := strings.Trim(cfg.KeyPrefix, "/")
	if prefix != "" {
		prefix += "/"
	}

	return &Backend{
		cfg:    cfg,
		client: client,
		prefix: prefix,
	}, nil
}

// Compile-time: Backend satisfies backend.Backend and backend.BatchDeleter.
var (
	_ backend.Backend      = (*Backend)(nil)
	_ backend.BatchDeleter = (*Backend)(nil)
)

// keyOf prepends the configured prefix.
func (b *Backend) keyOf(key string) string {
	if b.prefix == "" {
		return key
	}
	return b.prefix + key
}

// validateKey enforces the cross-backend key constraints. Mirrors the fs
// backend so the contract test passes uniformly: no slashes, no leading
// dot, no traversal, no empty.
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

// Capabilities advertises CBS-relevant features. PutIfMatch / DeleteIfMatch
// rely on backend support; users facing older MinIO / OSS variants must
// run a probe (caller responsibility) and surface a fatal error.
func (b *Backend) Capabilities() backend.Capabilities {
	return backend.Capabilities{
		ConditionalPut:    true,
		ConditionalDelete: true,
		BatchDelete:       true,
	}
}

func (b *Backend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	var dateHeader, lastModifiedHeader string
	out, err := b.client.GetObject(ctx, &awsS3.GetObjectInput{
		Bucket: aws.String(b.cfg.Bucket),
		Key:    aws.String(b.keyOf(key)),
	}, captureHTTPMetadata(&dateHeader, &lastModifiedHeader))
	if err != nil {
		return nil, mapErr(err)
	}
	modified := derefTime(out.LastModified)
	dateTime := modified
	if parsed, parseErr := http.ParseTime(dateHeader); parseErr == nil {
		dateTime = parsed
	}
	if dateHeader == "" {
		dateHeader = formatHTTPTime(modified)
	}
	if lastModifiedHeader == "" {
		lastModifiedHeader = formatHTTPTime(modified)
	}
	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{
			Key:              key,
			Size:             deref(out.ContentLength),
			ETag:             backend.ETag(strings.Trim(deref(out.ETag), `"`)),
			Date:             dateTime,
			LastModified:     modified,
			HTTPDate:         dateHeader,
			HTTPLastModified: lastModifiedHeader,
		},
		Body: out.Body,
	}, nil
}

func (b *Backend) GetIfNoneMatch(ctx context.Context, key string, ifNoneMatch backend.ETag) (*backend.Object, error) {
	if ifNoneMatch == backend.ETagAny {
		return b.Get(ctx, key)
	}
	if err := validateKey(key); err != nil {
		return nil, err
	}
	var dateHeader, lastModifiedHeader string
	out, err := b.client.GetObject(ctx, &awsS3.GetObjectInput{
		Bucket:      aws.String(b.cfg.Bucket),
		Key:         aws.String(b.keyOf(key)),
		IfNoneMatch: aws.String(quoteETag(string(ifNoneMatch))),
	}, captureHTTPMetadata(&dateHeader, &lastModifiedHeader))
	if err != nil {
		// 304 maps to ErrNotModified.
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) {
			if apiErr.ErrorCode() == "NotModified" || isHTTPStatus(err, http.StatusNotModified) {
				return nil, backend.ErrNotModified
			}
		}
		return nil, mapErr(err)
	}
	modified := derefTime(out.LastModified)
	dateTime := modified
	if parsed, parseErr := http.ParseTime(dateHeader); parseErr == nil {
		dateTime = parsed
	}
	if dateHeader == "" {
		dateHeader = formatHTTPTime(modified)
	}
	if lastModifiedHeader == "" {
		lastModifiedHeader = formatHTTPTime(modified)
	}
	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{
			Key:              key,
			Size:             deref(out.ContentLength),
			ETag:             backend.ETag(strings.Trim(deref(out.ETag), `"`)),
			Date:             dateTime,
			LastModified:     modified,
			HTTPDate:         dateHeader,
			HTTPLastModified: lastModifiedHeader,
		},
		Body: out.Body,
	}, nil
}

func toReadSeeker(body io.Reader) (io.ReadSeeker, error) {
	if body == nil {
		return bytes.NewReader(nil), nil
	}
	if rs, ok := body.(io.ReadSeeker); ok {
		return rs, nil
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(data), nil
}

func (b *Backend) Put(ctx context.Context, key string, body io.Reader, opts backend.PutOptions) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	rs, err := toReadSeeker(body)
	if err != nil {
		return "", err
	}
	out, err := b.client.PutObject(ctx, &awsS3.PutObjectInput{
		Bucket:      aws.String(b.cfg.Bucket),
		Key:         aws.String(b.keyOf(key)),
		Body:        rs,
		ContentType: ptrIfNotEmpty(opts.ContentType),
	})
	if err != nil {
		return "", mapErr(err)
	}
	return backend.ETag(strings.Trim(deref(out.ETag), `"`)), nil
}

func (b *Backend) PutIfMatch(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	rs, err := toReadSeeker(body)
	if err != nil {
		return "", err
	}
	in := &awsS3.PutObjectInput{
		Bucket:      aws.String(b.cfg.Bucket),
		Key:         aws.String(b.keyOf(key)),
		Body:        rs,
		ContentType: ptrIfNotEmpty(opts.ContentType),
	}
	if ifMatch == backend.ETagAny {
		// "only create if absent"
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(quoteETag(string(ifMatch)))
	}
	out, err := b.client.PutObject(ctx, in)
	if err != nil {
		return "", mapErr(err)
	}
	return backend.ETag(strings.Trim(deref(out.ETag), `"`)), nil
}

func (b *Backend) Delete(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	_, err := b.client.DeleteObject(ctx, &awsS3.DeleteObjectInput{
		Bucket: aws.String(b.cfg.Bucket),
		Key:    aws.String(b.keyOf(key)),
	})
	if err != nil {
		// S3 DeleteObject returns 204 even when missing; only real errors
		// reach here. Map them through.
		return mapErr(err)
	}
	return nil
}

const maxDeleteBatchSize = 1000

// DeleteBatch removes multiple objects using S3 DeleteObjects in chunks of at
// most 1000 keys. Missing objects (NoSuchKey) are treated as success.
func (b *Backend) DeleteBatch(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	objs := make([]types.ObjectIdentifier, len(keys))
	for i, k := range keys {
		if err := validateKey(k); err != nil {
			return err
		}
		objs[i] = types.ObjectIdentifier{Key: aws.String(b.keyOf(k))}
	}
	var errs []error
	for start := 0; start < len(objs); start += maxDeleteBatchSize {
		end := start + maxDeleteBatchSize
		if end > len(objs) {
			end = len(objs)
		}
		out, err := b.client.DeleteObjects(ctx, &awsS3.DeleteObjectsInput{
			Bucket: aws.String(b.cfg.Bucket),
			Delete: &types.Delete{
				Objects: objs[start:end],
				Quiet:   aws.Bool(true),
			},
		})
		if err != nil {
			return mapErr(err)
		}
		for _, itemErr := range out.Errors {
			code := deref(itemErr.Code)
			if code == "NoSuchKey" {
				continue
			}
			key := deref(itemErr.Key)
			if b.prefix != "" {
				key = strings.TrimPrefix(key, b.prefix)
			}
			errs = append(errs, fmt.Errorf("s3 delete %s: %s: %s", key, code, deref(itemErr.Message)))
		}
	}
	return errors.Join(errs...)
}

func (b *Backend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	if err := validateKey(key); err != nil {
		return err
	}
	// MinIO (and possibly other S3-compatible servers) do not validate the
	// DeleteObject IfMatch header server-side. Implement the precondition
	// client-side via HeadObject so the contract holds across backends.
	head, err := b.client.HeadObject(ctx, &awsS3.HeadObjectInput{
		Bucket: aws.String(b.cfg.Bucket),
		Key:    aws.String(b.keyOf(key)),
	})
	if err != nil {
		if mappedErr := mapErr(err); errors.Is(mappedErr, backend.ErrNotFound) {
			return backend.ErrPreconditionFailed
		}
		return mapErr(err)
	}
	currentETag := strings.Trim(deref(head.ETag), `"`)
	if currentETag != string(ifMatch) {
		return backend.ErrPreconditionFailed
	}
	_, err = b.client.DeleteObject(ctx, &awsS3.DeleteObjectInput{
		Bucket:  aws.String(b.cfg.Bucket),
		Key:     aws.String(b.keyOf(key)),
		IfMatch: aws.String(quoteETag(string(ifMatch))),
	})
	mapped := mapErr(err)
	if errors.Is(mapped, backend.ErrNotFound) {
		return backend.ErrPreconditionFailed
	}
	return mapped
}

// List enumerates objects whose key (after the prefix is stripped) starts
// with the supplied prefix. Each yield is one object's metadata.
func (b *Backend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	return func(yield func(backend.ObjectInfo, error) bool) {
		var continuationToken *string
		fullPrefix := b.keyOf(prefix)
		for {
			if err := ctx.Err(); err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			out, err := b.client.ListObjectsV2(ctx, &awsS3.ListObjectsV2Input{
				Bucket:            aws.String(b.cfg.Bucket),
				Prefix:            aws.String(fullPrefix),
				ContinuationToken: continuationToken,
			})
			if err != nil {
				yield(backend.ObjectInfo{}, mapErr(err))
				return
			}
			for _, obj := range out.Contents {
				key := deref(obj.Key)
				if b.prefix != "" {
					key = strings.TrimPrefix(key, b.prefix)
				}
				info := backend.ObjectInfo{
					Key:          key,
					Size:         deref(obj.Size),
					ETag:         backend.ETag(strings.Trim(deref(obj.ETag), `"`)),
					LastModified: derefTime(obj.LastModified),
				}
				if !yield(info, nil) {
					return
				}
			}
			if out.IsTruncated == nil || !*out.IsTruncated || deref(out.NextContinuationToken) == "" {
				return
			}
			continuationToken = out.NextContinuationToken
		}
	}
}

// mapErr translates SDK errors into backend.Err* sentinels.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return backend.ErrNotFound
	}
	if isHTTPStatus(err, http.StatusNotFound) {
		return backend.ErrNotFound
	}
	if isHTTPStatus(err, http.StatusPreconditionFailed) || isHTTPStatus(err, http.StatusConflict) {
		return backend.ErrPreconditionFailed
	}
	if isHTTPStatus(err, http.StatusNotModified) {
		return backend.ErrNotModified
	}
	return err
}

// isHTTPStatus inspects the SDK error chain for a transport-level HTTP
// status. SDK wraps responses in *http.Response carriers for some errors.
func isHTTPStatus(err error, want int) bool {
	type httpStatusError interface{ HTTPStatusCode() int }
	var hse httpStatusError
	if errors.As(err, &hse) && hse.HTTPStatusCode() == want {
		return true
	}
	return false
}

// quoteETag canonicalises an ETag for the S3 If-Match / If-None-Match
// header. S3 expects the ETag wrapped in double quotes; our backend.ETag
// stores the unquoted form for ergonomic comparisons.
func quoteETag(e string) string {
	if e == "" {
		return e
	}
	if strings.HasPrefix(e, `"`) {
		return e
	}
	return `"` + e + `"`
}

func ptrIfNotEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

func deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

func derefTime(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return *p
}

func formatHTTPTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(http.TimeFormat)
}

func captureHTTPMetadata(date, lastModified *string) func(*awsS3.Options) {
	return func(options *awsS3.Options) {
		options.APIOptions = append(options.APIOptions, func(stack *middleware.Stack) error {
			return stack.Deserialize.Add(middleware.DeserializeMiddlewareFunc(
				"CBSCaptureHTTPMetadata",
				func(ctx context.Context, input middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
					output, metadata, err := next.HandleDeserialize(ctx, input)
					if response, ok := output.RawResponse.(*smithyhttp.Response); ok && response.Response != nil {
						*date = response.Header.Get("Date")
						*lastModified = response.Header.Get("Last-Modified")
					}
					return output, metadata, err
				},
			), middleware.After)
		})
	}
}
